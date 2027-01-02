package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/resinrecovery"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

type routerFirstOutputKey struct{}

// This bit only vetoes a concurrent or late Router replay. It is independent
// of the client's TTFT and stays set until the first forward has returned.
type RouterFirstOutput struct {
	prompt        agentPromptAttempt
	transport     atomic.Pointer[routerTransport]
	observed      atomic.Bool
	terminal      atomic.Bool
	empty         atomic.Bool
	product       atomic.Bool
	damaged       atomic.Bool
	opened        atomic.Bool
	partial       atomic.Bool
	evidence      atomic.Uint32
	deadline      time.Time
	eventDeadline time.Time
	eventPending  atomic.Bool
}

// Only the most recent HTTP attempt is retained. Hooks may run after Do
// returns. Never keep a request, connection, header, error or remote address.
type routerTransport struct {
	mu                                    sync.Mutex
	tries, connections                    int
	get, tls, conn, sent, first, returned int64
	reused, writeFailed                   bool
	writes                                int
	sawByte                               bool
	status                                int
}

func (w *RouterFirstOutput) traceRequest(req *http.Request) (*http.Request, func(*http.Response)) {
	if w == nil {
		return req, nil
	}
	started := time.Now()
	t := &routerTransport{tries: 1, get: -1, tls: -1, conn: -1, sent: -1, first: -1, returned: -1}
	if prev := w.transport.Load(); prev != nil {
		t.tries = prev.tries + 1
	}
	w.transport.Store(t)
	ms := func() int64 { return time.Since(started).Milliseconds() }
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.connections++
			t.get, t.tls, t.conn, t.sent, t.first = ms(), -1, -1, -1, -1
			t.reused, t.writeFailed = false, false
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				t.mu.Lock()
				t.tls = ms()
				t.mu.Unlock()
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			t.conn, t.reused = ms(), info.Reused
			t.mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.writes++
			t.writeFailed = info.Err != nil
			if !t.writeFailed {
				t.sent = ms()
			}
		},
		GotFirstResponseByte: func() {
			t.mu.Lock()
			t.sawByte = true
			t.first = ms()
			t.mu.Unlock()
		},
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace)), func(resp *http.Response) {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.returned = ms()
		if resp != nil {
			t.status = resp.StatusCode
		}
	}
}

// TransportFields reports milestones relative to the last Do call. A missing
// hook (-1) never authorizes a replay or an account switch.
func (w *RouterFirstOutput) TransportFields() []zap.Field {
	t := w.transport.Load()
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	fields := []zap.Field{
		zap.Int("http_attempts", t.tries), zap.Int("http_gets", t.connections),
		zap.Int("http_writes", t.writes), zap.Bool("http_saw_byte", t.sawByte),
		zap.Int64("http_get_ms", t.get), zap.Int64("http_tls_ms", t.tls),
		zap.Int64("http_conn_ms", t.conn), zap.Bool("http_reused", t.reused),
		zap.Int64("http_sent_ms", t.sent), zap.Bool("http_write_failed", t.writeFailed),
		zap.Int64("http_first_byte_ms", t.first), zap.Int64("http_return_ms", t.returned),
		zap.Int("http_status", t.status),
	}
	if w.prompt.action != "" {
		fields = append(fields, zap.String("prompt_cache_action", w.prompt.action),
			zap.Int("prompt_cache_read_tokens", w.prompt.readTokens))
	}
	return fields
}

const (
	routerEvidenceText uint32 = iota + 1
	routerEvidenceReasoning
	routerEvidenceEncrypted
	routerEvidenceTool
	routerEvidenceUsage
	routerEvidenceTerminal
	routerEvidenceOpaque
)

// Fixed classifications only. No provider payload, tool name or ID in logs.
func (w *RouterFirstOutput) Evidence() string {
	switch w.evidence.Load() {
	case routerEvidenceText:
		return "text"
	case routerEvidenceReasoning:
		return "reasoning"
	case routerEvidenceEncrypted:
		return "encrypted"
	case routerEvidenceTool:
		return "tool"
	case routerEvidenceUsage:
		return "usage"
	case routerEvidenceTerminal:
		return "terminal"
	case routerEvidenceOpaque:
		return "opaque"
	}
	if w.Incomplete() {
		return "incomplete_event"
	}
	if w.Observed() {
		return "other_progress"
	}
	return "none"
}
func (w *RouterFirstOutput) SetEventDeadline(end time.Time) { w.eventDeadline = end }
func (w *RouterFirstOutput) EventPending() bool             { return w.eventPending.Load() }
func (w *RouterFirstOutput) SharedDeadline() bool           { return !w.deadline.IsZero() }
func (w *RouterFirstOutput) StreamOpened() bool             { return w.opened.Load() }
func (w *RouterFirstOutput) Incomplete() bool               { return w.partial.Load() }
func (w *RouterFirstOutput) SetDeadline(deadline time.Time) { w.deadline = deadline }
func routerWatch(ctx context.Context) *RouterFirstOutput {
	w, _ := ctx.Value(routerFirstOutputKey{}).(*RouterFirstOutput)
	return w
}
func (w *RouterFirstOutput) markIncomplete() {
	if w != nil {
		w.partial.Store(true)
		w.observed.Store(true)
		w.damaged.Store(true)
	}
}

// Only shorten an enabled timer on an explicitly movable loopback request.
// Reserve time for a local receipt. Without a negotiated handoff the
// native event must also finish inside this reserve.
func (s *OpenAIGatewayService) firstOutputWindow(ctx context.Context, start time.Time, effort string) (time.Duration, time.Time) {
	limit := s.openAIFirstOutputTimeout(effort)
	w := routerWatch(ctx)
	if limit <= 0 || w == nil || w.deadline.IsZero() {
		return limit, time.Time{}
	}
	remaining := w.deadline.Sub(start)
	if remaining > limit {
		return limit, time.Time{}
	}
	if remaining <= 0 {
		return time.Nanosecond, w.deadline
	}
	reserve := min(150*time.Millisecond, remaining/5)
	return remaining - reserve, w.deadline.Add(-reserve / 4)
}

func (w *RouterFirstOutput) classify(data []byte, kind string) {
	if w == nil || w.evidence.Load() != 0 {
		return
	}
	evidence := routerEvidenceOpaque
	switch {
	case openAIStreamEventTypeIsTerminal(kind):
		evidence = routerEvidenceTerminal
	case strings.Contains(kind, "encrypted") || gjson.GetBytes(data, "item.encrypted_content").String() != "" || gjson.GetBytes(data, "response.output.#(encrypted_content)").Exists():
		evidence = routerEvidenceEncrypted
	case gjson.GetBytes(data, "usage").Type != gjson.Null || gjson.GetBytes(data, "response.usage").Type != gjson.Null:
		evidence = routerEvidenceUsage
	case strings.Contains(kind, "reasoning") || gjson.GetBytes(data, "item.type").String() == "reasoning":
		evidence = routerEvidenceReasoning
	case strings.Contains(kind, "call") || strings.Contains(gjson.GetBytes(data, "item.type").String(), "call"):
		evidence = routerEvidenceTool
	case strings.HasPrefix(kind, "response.output_text.") || strings.HasPrefix(kind, "response.content_part.") || gjson.GetBytes(data, "item.type").String() == "message":
		evidence = routerEvidenceText
	}
	w.evidence.CompareAndSwap(0, evidence)
}

// Only withhold known blank Responses content before the first product.
// Never treat a tool, duplicate field or unknown content extension as empty.
func routerStartsOutput(data, kind string, starts bool) bool {
	if openAIStreamEventTypeIsTerminal(kind) || strings.TrimSpace(data) == "" {
		return starts
	}
	if !gjson.Valid(data) {
		return true
	}
	root := gjson.Parse(data)
	if root.Get("type").String() != kind {
		return true
	}
	switch kind {
	case "response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done",
		"response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		field := "delta"
		if strings.HasSuffix(kind, ".done") {
			field = "text"
		}
		value := root.Get(field)
		return value.Type != gjson.String || strings.TrimSpace(value.String()) != "" ||
			!routerSummaryIndex(root, kind) || !routerOnlyFields(root, "type", field, "item_id", "sequence_number", "output_index", "content_index", "summary_index", "logprobs", "obfuscation")
	case "response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		part := root.Get("part")
		text := part.Get("text")
		want := "output_text"
		if strings.HasPrefix(kind, "response.reasoning_summary_part.") {
			want = "summary_text"
		}
		return part.Get("type").String() != want || text.Type != gjson.String || strings.TrimSpace(text.String()) != "" ||
			!routerSummaryIndex(root, kind) || !routerOnlyFields(root, "type", "item_id", "sequence_number", "output_index", "content_index", "summary_index", "part") ||
			!routerOnlyFields(part, "type", "text", "annotations", "logprobs") || !routerAbsentOrEmpty(part.Get("annotations")) || !routerAbsentOrEmpty(part.Get("logprobs"))
	case "response.output_item.added", "response.output_item.done", "response.output_item.started":
		item := root.Get("item")
		if !routerOnlyFields(root, "type", "sequence_number", "output_index", "item") ||
			!routerOnlyFields(item, "type", "id", "status", "role", "phase", "content", "summary") ||
			!routerAbsentOrEmpty(item.Get("content")) || !routerAbsentOrEmpty(item.Get("summary")) {
			return true
		}
		switch item.Get("type").String() {
		case "message":
			return item.Get("role").Exists() && item.Get("role").String() != "assistant" || !item.Get("content").IsArray()
		case "reasoning":
			return !item.Get("summary").IsArray() && !item.Get("content").IsArray()
		}
		return true
	case "response.created", "response.queued", "response.in_progress":
		if starts || !routerOnlyFields(root, "type", "sequence_number", "response") {
			return true
		}
		response := root.Get("response")
		if response.Type == gjson.Null {
			return false
		}
		if !response.IsObject() {
			return true
		}
		for _, key := range []string{"usage", "encrypted_content", "reasoning.encrypted_content", "error", "tool_calls", "previous_response_id", "conversation", "incomplete_details"} {
			if response.Get(key).Type != gjson.Null {
				return true
			}
		}
		for _, key := range []string{"store", "background"} {
			if value := response.Get(key); value.Type != gjson.Null && value.Type != gjson.False {
				return true
			}
		}
		return false
	case "keepalive", "ping", "router.heartbeat":
		return !routerOnlyFields(root, "type", "sequence_number")
	case "response.metadata", "codex.response.metadata":
		return !routerOnlyFields(root, "type", "sequence_number", "response_id", "metadata")
	case "codex.rate_limits":
		return !routerOnlyFields(root, "type", "sequence_number", "rate_limits")
	default:
		return true
	}
}

// A known heartbeat or queue notification waiting for the consumer is
// not a partial product. Bound lookahead and leave other lines protected.
func routerPendingLine(line string) bool {
	if line == "" || line[0] == ':' {
		return false
	}
	if event, ok := extractOpenAISSEEventLine(line); ok {
		return !openAIStreamEventIsMetadata(event)
	}
	data, ok := extractOpenAISSEDataLine(line)
	if !ok {
		return line != "data" && !strings.HasPrefix(line, "id:") && !strings.HasPrefix(line, "retry:")
	}
	if len(data) > 8192 {
		return true
	}
	if strings.TrimSpace(data) == "" {
		return false
	}
	kind := gjson.Get(data, "type").String()
	return !openAIStreamEventIsMetadata(kind) || routerStartsOutput(data, kind, openAIStreamDataStartsClientOutput(data, kind))
}

func routerSummaryIndex(root gjson.Result, kind string) bool {
	index := root.Get("summary_index")
	return !index.Exists() || strings.HasPrefix(kind, "response.reasoning_summary_") &&
		index.Type == gjson.Number && index.Int() >= 0 && index.Float() == float64(index.Int())
}

func routerAbsentOrEmpty(value gjson.Result) bool {
	return !value.Exists() || value.IsArray() && value.Get("#").Int() == 0
}

func routerOnlyFields(value gjson.Result, allowed ...string) bool {
	if !value.IsObject() {
		return false
	}
	seen := make(map[string]bool, len(allowed))
	valid := true
	value.ForEach(func(k, _ gjson.Result) bool {
		valid = !seen[k.Str] && slices.Contains(allowed, k.Str)
		if valid {
			seen[k.Str] = true
		}
		return valid
	})
	return valid
}

const routerResponsesObserver = "service.router-responses-observer"

func ObserveRouterResponses(c *gin.Context, w *RouterFirstOutput) { c.Set(routerResponsesObserver, w) }
func (w *RouterFirstOutput) ConfirmedEmpty() bool {
	return w.empty.Load() && !w.product.Load() && !w.damaged.Load()
}
func (w *RouterFirstOutput) Damaged() bool { return w.damaged.Load() }

// Inspect the actual Responses product, after conversion and tool restoration.
// Usage and encrypted reasoning can veto a timeout replay without being a
// deliverable answer. A complete terminal is required for the empty exception.
func observeRouterEvent(c *gin.Context, data []byte, kind string) {
	if c == nil {
		return
	}
	raw, _ := c.Get(routerResponsesObserver)
	w, ok := raw.(*RouterFirstOutput)
	if !ok {
		return
	}
	if w.terminal.Load() {
		if strings.TrimSpace(openAIWSPayloadStringView(data)) != "[DONE]" {
			w.damaged.Store(true)
		}
		return
	}
	switch kind {
	case "response.completed", "response.done":
		w.terminal.Store(true)
		root := gjson.ParseBytes(data)
		response := root.Get("response")
		output := response.Get("output")
		valid := gjson.ValidBytes(data) && response.Get("status").String() == "completed" && output.IsArray() && !openAIResponsesCompletedHasError(data) && response.Get("incomplete_details").Type == gjson.Null
		w.prompt.completed = valid
		if !valid || strings.TrimSpace(response.Get("output_text").String()) != "" || openAIResponsesOutputHasVisibleProduct(output) {
			w.product.Store(true)
		} else {
			for _, item := range output.Array() {
				if item.Get("type").String() == "reasoning" && openAIStreamItemHasVisibleOutput(item) {
					w.product.Store(true)
				}
			}
			w.empty.Store(true)
		}
	case "response.failed", "error", "response.incomplete", "response.cancelled":
		w.terminal.Store(true)
		w.damaged.Store(true)
	case "response.output_item.added", "response.output_item.done", "response.output_item.started":
		item := gjson.GetBytes(data, "item")
		switch item.Get("type").String() {
		case "reasoning", "message":
			if openAIStreamItemHasVisibleOutput(item) || item.Get("type").String() == "message" && openAIResponsesMessageItemHasVisibleText(item) {
				w.product.Store(true)
			}
		default:
			w.product.Store(true)
			name := item.Get("name").String()
			if strings.IndexFunc(name, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
				w.damaged.Store(true)
			}
		}
	// A direct client may already have received whitespace. Keep its
	// commitment rule intact. Only the Router can withhold and discard it.
	case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta",
		"response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done":
		field := "delta"
		if strings.HasSuffix(kind, ".done") {
			field = "text"
		}
		value := gjson.GetBytes(data, field)
		if value.Type != gjson.String || strings.TrimSpace(value.String()) != "" {
			w.product.Store(true)
		}
	case "response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		part := gjson.GetBytes(data, "part")
		typ := part.Get("type").String()
		if (typ != "output_text" && typ != "summary_text") || part.Get("text").Type != gjson.String || strings.TrimSpace(part.Get("text").String()) != "" {
			w.product.Store(true)
		}
	case "response.reasoning_encrypted_content.delta", "response.reasoning_encrypted_content.done":
		w.observed.Store(true)
	default:
		if !openAIStreamEventIsMetadata(kind) && openAIStreamDataStartsClientOutput(openAIWSPayloadStringView(data), kind) {
			w.product.Store(true)
		}
	}
	if w.product.Load() || w.terminal.Load() {
		w.observed.Store(true)
	}
	if w.evidence.Load() == 0 && w.Observed() {
		w.classify(data, kind)
	}
}

func observeRouterSSE(c *gin.Context, sse, kind string) {
	if c == nil {
		return
	}
	if _, ok := c.Get(routerResponsesObserver); !ok {
		return
	}
	if _, payload, ok := strings.Cut(sse, "\ndata: "); ok {
		observeRouterEvent(c, []byte(strings.TrimSpace(payload)), kind)
	}
}

func (w *RouterFirstOutput) Observed() bool { return w.observed.Load() }
func (w *RouterFirstOutput) Bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, routerFirstOutputKey{}, w)
}
func noteRouterOutput(ctx context.Context) {
	if w, ok := ctx.Value(routerFirstOutputKey{}).(*RouterFirstOutput); ok {
		w.observed.Store(true)
	}
}

func WithRouterFirstOutput(ctx context.Context) context.Context {
	return new(RouterFirstOutput).Bind(ctx)
}
func routerFirstOutputOwned(ctx context.Context) bool {
	return ctx.Value(routerFirstOutputKey{}) != nil
}

// The same absolute clock covers headers and the converted stream's preamble.
// Keep the original drain policy in the transport context after disarming it.
type convertedFirstOutput struct {
	ctx           context.Context
	client        context.Context
	guard         *openAIFirstOutputHeaderGuard
	start         time.Time
	limit         time.Duration
	model, effort string
	account       *Account
	service       *OpenAIGatewayService
}

func (s *OpenAIGatewayService) convertedFirstOutput(ctx context.Context, stream bool, start time.Time, account *Account, model string, effort *string) *convertedFirstOutput {
	if !stream {
		return nil
	}
	limit, _ := s.firstOutputWindow(ctx, start, optionalStringValue(effort))
	if limit <= 0 {
		return nil
	}
	guarded, guard := newOpenAIFirstOutputHeaderGuard(ctx, func() {}, start.Add(limit))
	return &convertedFirstOutput{ctx: guarded, client: ctx, guard: guard, start: start, limit: limit, model: model, effort: optionalStringValue(effort), account: account, service: s}
}

func (w *convertedFirstOutput) close() {
	if w != nil {
		w.guard.close()
	}
}

func (w *convertedFirstOutput) finish(c *gin.Context, phase string, headers http.Header) error {
	if w == nil {
		return nil
	}
	expired := w.guard.stopHeaderWait()
	if err := w.client.Err(); err != nil {
		return err
	}
	if !expired && time.Now().Before(w.start.Add(w.limit)) {
		return nil
	}
	return w.service.newOpenAIFirstOutputTimeoutError(w.client, c, w.account, opsUpstreamProxyID(w.account), opsUpstreamProxyName(w.account), w.start, w.model, w.effort, w.limit, phase, headers)
}

// Only known empty events can be discarded. Unknown, malformed, encrypted or
// terminal data belongs to the existing converter, never to timeout failover.
func convertedProgress(payload string, messages bool) string {
	if payload == "[DONE]" {
		return "terminal"
	}
	if !gjson.Valid(payload) {
		return "opaque"
	}
	value := gjson.Parse(payload)
	if !value.IsObject() {
		return "opaque"
	}
	if !messages {
		if value.Get("error").Exists() || value.Get("usage").Type != gjson.Null {
			return "opaque"
		}
		choices := value.Get("choices")
		if !choices.IsArray() {
			return "opaque"
		}
		kind := ""
		choices.ForEach(func(_, choice gjson.Result) bool {
			if choice.Get("finish_reason").String() != "" {
				kind = "terminal"
				return false
			}
			delta := choice.Get("delta")
			if !delta.IsObject() {
				kind = "opaque"
				return false
			}
			delta.ForEach(func(key, field gjson.Result) bool {
				switch key.Str {
				case "role":
				case "content", "refusal", "reasoning", "reasoning_content", "thinking":
					if strings.TrimSpace(field.String()) != "" {
						kind = "content"
					}
				case "tool_calls", "annotations":
					if field.IsArray() && field.Get("#").Int() > 0 {
						kind = "tool"
					} else if !field.IsArray() && field.Type != gjson.Null {
						kind = "opaque"
					}
				default:
					kind = "opaque"
				}
				return kind == ""
			})
			return kind == ""
		})
		return kind
	}
	switch value.Get("type").String() {
	case "ping", "content_block_stop":
		return ""
	case "message_start":
		content := value.Get("message.content")
		if !content.Exists() || content.IsArray() && content.Get("#").Int() == 0 {
			return ""
		}
	case "message_delta":
		if value.Get("usage").Type != gjson.Null {
			return "usage"
		}
		if value.Get("delta.stop_reason").String() != "" {
			return "terminal"
		}
		delta := value.Get("delta")
		if !delta.Exists() {
			return ""
		}
		if delta.IsObject() {
			empty := true
			delta.ForEach(func(k, v gjson.Result) bool {
				empty = (k.Str == "stop_reason" || k.Str == "stop_sequence") && v.String() == ""
				return empty
			})
			if empty {
				return ""
			}
		}
	case "message_stop", "error":
		return "terminal"
	case "content_block_start", "content_block_delta":
		block := value.Get("content_block")
		if value.Get("type").String() == "content_block_delta" {
			block = value.Get("delta")
		}
		switch block.Get("type").String() {
		case "tool_use", "server_tool_use":
			return "tool"
		case "text", "text_delta", "thinking", "thinking_delta", "input_json_delta", "signature_delta", "redacted_thinking":
			for _, field := range []string{"text", "thinking", "partial_json", "signature", "data"} {
				if strings.TrimSpace(block.Get(field).String()) != "" {
					return field
				}
			}
			return ""
		}
	}
	return "opaque"
}

// Inspect only the bounded prefix. Hand every byte (including buffered read
// ahead) back to the normal parser once. No response headers or converted
// lifecycle events have been committed when this returns a timeout.
func (w *convertedFirstOutput) preflight(c *gin.Context, resp *http.Response, messages bool) error {
	if messages {
		return w.preflightKind(c, resp, "messages")
	}
	return w.preflightKind(c, resp, "chat")
}

func (w *convertedFirstOutput) preflightKind(c *gin.Context, resp *http.Response, protocol string) error {
	if w == nil {
		return nil
	}
	observer := routerWatch(w.client)
	if observer != nil {
		observer.opened.Store(true)
	}
	source := &openAIRequestContextReadCloser{ReadCloser: resp.Body, cleanup: func() {}}
	resp.Body = resinrecovery.PreserveBodyObservation(source, resp.Body)
	stopRead := context.AfterFunc(w.ctx, func() { _ = source.Close() })
	defer stopRead()
	lines := newBoundedSSELineReader(source, w.service.cfg)
	lines.maxLineSize = min(lines.maxLineSize, openAIFirstOutputStageMaxBytes)
	stage := newDefaultOpenAIFirstOutputStage()
	committed := false
	defer func() {
		if !committed {
			_ = stage.Close()
		}
	}()
	firstEvent := int64(-1)
	kind := ""
	for kind == "" {
		if w.ctx.Err() != nil && (observer == nil || lines.reader.Buffered() == 0) {
			return w.finish(c, "semantic_output", resp.Header)
		}
		line, err := lines.ReadLine()
		if observer != nil && err != nil && (errors.Is(err, errSSETransportLimit) ||
			!errors.Is(err, io.EOF) && len(line) > 0 && line[0] != ':' && line[len(line)-1] != '\n') {
			observer.markIncomplete()
			w.guard.stopHeaderWait()
			return err
		}
		if len(line) > 0 {
			if _, writeErr := stage.Write(line); writeErr != nil {
				observer.markIncomplete()
				return writeErr
			}
			raw := strings.TrimSpace(openAIWSPayloadStringView(line))
			if payload, ok := extractOpenAISSEDataLine(raw); ok && strings.TrimSpace(payload) != "" {
				if firstEvent < 0 {
					firstEvent = time.Since(w.start).Milliseconds()
				}
				if protocol == "responses" {
					eventType := gjson.Get(payload, "type").String()
					if openAIStreamEventTypeIsTerminal(eventType) {
						if !openAIResponsesCompletedEventIsEmpty([]byte(payload), nil) {
							noteRouterOutput(w.client)
						}
						kind = "terminal"
					} else if starts := openAIStreamDataStartsClientOutput(payload, eventType); observer == nil && starts || observer != nil && routerStartsOutput(payload, eventType, starts) {
						observer.classify([]byte(payload), eventType)
						kind = "responses"
					}
				} else {
					kind = convertedProgress(strings.TrimSpace(payload), protocol == "messages")
				}
			} else if raw != "" && !strings.HasPrefix(raw, ":") && !strings.HasPrefix(raw, "event:") {
				kind = "opaque"
			}
		}
		if err != nil {
			if kind != "" && !errors.Is(err, io.EOF) {
				noteRouterOutput(w.client)
				w.guard.stopHeaderWait()
				return err
			}
			if !errors.Is(err, io.EOF) {
				if stopErr := w.finish(c, "semantic_output", resp.Header); stopErr != nil {
					return stopErr
				}
				return err
			}
			if kind == "" {
				kind = "eof"
			}
		}
	}
	// A timer racing a real or opaque event must never authorize another send.
	if kind == "eof" {
		if err := w.finish(c, "semantic_output", resp.Header); err != nil {
			return err
		}
	} else {
		if kind != "terminal" {
			if observer != nil && protocol != "responses" {
				switch kind {
				case "thinking", "reasoning", "reasoning_content":
					observer.evidence.CompareAndSwap(0, routerEvidenceReasoning)
				case "signature", "data":
					observer.evidence.CompareAndSwap(0, routerEvidenceEncrypted)
				case "tool", "partial_json":
					observer.evidence.CompareAndSwap(0, routerEvidenceTool)
				case "text", "content":
					observer.evidence.CompareAndSwap(0, routerEvidenceText)
				case "usage":
					observer.evidence.CompareAndSwap(0, routerEvidenceUsage)
				}
			}
			noteRouterOutput(w.client)
		}
		if w.guard.stopHeaderWait() || w.ctx.Err() != nil {
			noteRouterOutput(w.client)
			return errors.New("converted stream interrupted after upstream progress")
		}
	}
	var prefix io.Reader = bytes.NewReader(stage.memory.Bytes())
	if stage.tempFile != nil {
		if _, err := stage.tempFile.Seek(0, io.SeekStart); err != nil {
			return err
		}
		prefix = io.LimitReader(stage.tempFile, stage.Buffered())
	}
	resp.Body = resinrecovery.PreserveBodyObservation(&openAIRequestContextReadCloser{
		ReadCloser: struct {
			io.Reader
			io.Closer
		}{io.MultiReader(prefix, lines.reader), source},
		cleanup: func() { _ = stage.Close() },
	}, resp.Body)
	committed = true
	logger.FromContext(w.client).Info("openai.converted_first_output", zap.Int64("account_id", w.account.ID), zap.String("protocol", protocol), zap.Int64("upstream_first_event_ms", firstEvent), zap.Int64("preflight_ms", time.Since(w.start).Milliseconds()), zap.String("kind", kind))
	return nil
}

func convertedToken(payload string) bool {
	switch convertedProgress(payload, true) {
	case "text", "thinking", "partial_json", "tool":
		return true
	default:
		return false
	}
}
