package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIFirstOutputConvertedPreamble(t *testing.T) {
	for _, tc := range []struct {
		messages bool
		body     string
		want     string
	}{
		{true, `{"type":"message_start","message":{"usage":{"output_tokens":1},"content":[]}}`, ""},
		{true, `{"type":"ping"}`, ""},
		{true, `{"type":"content_block_delta","delta":{"type":"text_delta","text":" "}}`, ""},
		{true, `{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"step"}}`, "thinking"},
		{true, `{"type":"content_block_delta","delta":{"type":"signature_delta","signature":"signed"}}`, "signature"},
		{true, `{"type":"content_block_start","content_block":{"type":"tool_use","id":"call"}}`, "tool"},
		{true, `{"type":"new_event"}`, "opaque"},
		{false, `{"choices":[{"delta":{"role":"assistant","content":""}}]}`, ""},
		{false, `{"choices":[],"usage":{"prompt_tokens":3}}`, "opaque"},
		{false, `{"choices":[{"delta":{"reasoning_content":"think"}}]}`, "content"},
		{false, `{"choices":[{"delta":{"tool_calls":[{"id":"call"}]}}]}`, "tool"},
	} {
		require.Equal(t, tc.want, convertedProgress(tc.body, tc.messages), tc.body)
	}
}

func TestOpenAIFirstOutputConvertedTimeoutAndDrain(t *testing.T) {
	for _, messages := range []bool{true, false} {
		svc := newNativeAnthropicHangTestService(5)
		svc.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 1
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		account := &Account{ID: 42, Platform: PlatformOpenAI}
		ctx, cancel := context.WithCancel(context.Background())
		watch := svc.convertedFirstOutput(ctx, true, time.Now().Add(-850*time.Millisecond), account, "model", nil)
		resp, _, writer := newHangingUpstreamResponse()
		prefix := ": heartbeat\n\ndata: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n"
		if messages {
			prefix = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"content\":[]}}\n\n: ping\n\n"
		}
		go func() { _, _ = io.WriteString(writer, prefix) }()
		err := watch.preflight(c, resp, messages)
		var fail *UpstreamFailoverError
		require.ErrorAs(t, err, &fail)
		require.Equal(t, FirstOutputTimeoutReason, fail.Reason)
		require.False(t, c.Writer.Written())
		require.Error(t, watch.ctx.Err())
		watch.close()
		cancel()
		_ = writer.Close()

		client, disconnect := context.WithCancel(context.Background())
		active := svc.convertedFirstOutput(client, true, time.Now(), account, "model", nil)
		wire := prefix + "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"
		if messages {
			wire = prefix + miniAnthropicSSEStream()
		}
		upstream, release := httputil.NewUpstreamAttemptContext(active.ctx, 100*time.Millisecond)
		response := &http.Response{Body: io.NopCloser(strings.NewReader(wire))}
		require.NoError(t, active.preflight(c, response, messages))
		disconnect()
		require.NoError(t, upstream.Err())
		data, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, wire, string(data))
		select {
		case <-upstream.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("missing bounded drain")
		}
		require.NoError(t, response.Body.Close())
		active.close()
		release()
	}
}

func TestOpenAIFirstOutputManagedPassthrough(t *testing.T) {
	svc := newNativeAnthropicHangTestService(5)
	svc.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 1
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	account := &Account{ID: 42, Platform: PlatformOpenAI}
	ctx := WithRouterFirstOutput(context.Background())
	require.True(t, routerFirstOutputOwned(ctx))
	for _, data := range []string{
		`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"c","arguments":""}}`,
		`{"type":"response.in_progress","response":{"usage":{"output_tokens":1}}}`,
		`{"type":"response.output_item.added","item":{"type":"reasoning","encrypted_content":"cipher"}}`,
	} {
		require.True(t, openAIStreamDataStartsClientOutput(data, gjson.Get(data, "type").String()))
		watch := svc.convertedFirstOutput(ctx, true, time.Now(), account, "model", nil)
		wire := ": ping\n\ndata: " + data + "\n\n"
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(wire))}
		require.NoError(t, watch.preflightKind(c, resp, "responses"))
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, wire, string(raw))
		require.NoError(t, resp.Body.Close())
		watch.close()
	}
}

func TestRouterTerminalProofAndProgress(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		empty  bool
	}{
		{`{"type":"router.heartbeat"}`, true},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","encrypted_content":"hidden"}}`, true},
		{`{"type":"response.output_text.delta","delta":"  "}`, true},
		{`{"type":"response.output_text.done","text":"  "}`, true},
		{`{"type":"response.content_part.done","part":{"type":"output_text","text":"  "}}`, true},
		{`{"type":"response.output_text.delta"}`, false},
		{`{"type":"response.refusal.delta","delta":"no"}`, false},
		{`{"type":"response.reasoning_text.delta","delta":"step"}`, false},
		{`{"type":"response.output_item.added","item":{"type":"custom_tool_call","call_id":"call"}}`, false},
		{`{"type":"unknown"}`, false},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		var w RouterFirstOutput
		ObserveRouterResponses(c, &w)
		observeRouterEvent(c, []byte(tc.prefix), gjson.Get(tc.prefix, "type").String())
		require.False(t, w.ConfirmedEmpty())
		observeRouterEvent(c, []byte(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"output_tokens":40}}}`), "response.completed")
		require.True(t, w.Observed())
		require.Equal(t, tc.empty, w.ConfirmedEmpty(), tc.prefix)
		observeRouterEvent(c, []byte(`{"type":"response.output_text.delta","delta":"late"}`), "response.output_text.delta")
		require.False(t, w.ConfirmedEmpty())
	}
}

func TestGeminiRouterEmptyMetadataAndMissingFinish(t *testing.T) {
	for _, tc := range []struct {
		data  string
		token bool
	}{
		{`{"usageMetadata":{"promptTokenCount":3}}`, false},
		{`{"candidates":[{"content":{"parts":[{"text":"  "}]}}]}`, false},
		{`{"candidates":[{"content":{"parts":[{"text":"thought","thought":true}]}}]}`, true},
		{`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read","args":{}}}]}}]}`, true},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		resp := &http.Response{Body: io.NopCloser(strings.NewReader("data: " + tc.data + "\n\n"))}
		svc := newGemini5MDTestService(nil, nil)
		result, err := svc.handleOpenAIStreamingResponseFromGemini(WithRouterFirstOutput(c.Request.Context()), c, resp, time.Now(), "gemini-2.5-pro", false, geminiOpenAIForwardOptions{protocol: geminiOpenAIProtocolResponses, releaseBeforeOutput: func() bool { return true }})
		require.ErrorContains(t, err, "finish reason")
		require.NotNil(t, result)
		require.Equal(t, tc.token, result.firstTokenMs != nil)
	}
}

func TestOpenAIFirstOutputRouterWindow(t *testing.T) {
	svc := newKeepaliveForwardService(30)
	start := time.Now()
	for _, tc := range []struct {
		name        string
		end         time.Time
		limit       time.Duration
		coordinated bool
	}{
		{"legacy", time.Time{}, 30 * time.Second, false},
		{"cannot_extend", start.Add(40 * time.Second), 30 * time.Second, false},
		{"delayed_admission", start.Add(27 * time.Second), 26850 * time.Millisecond, true},
		{"late", start.Add(-time.Second), time.Nanosecond, true},
	} {
		var proof RouterFirstOutput
		proof.SetDeadline(tc.end)
		actual, boundary := svc.firstOutputWindow(proof.Bind(context.Background()), start, "high")
		require.Equal(t, tc.limit, actual, tc.name)
		require.Equal(t, tc.coordinated, !boundary.IsZero(), tc.name)
		if tc.coordinated {
			require.False(t, boundary.After(tc.end), tc.name)
		}
	}
	svc.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 0
	var proof RouterFirstOutput
	proof.SetDeadline(start.Add(5 * time.Second))
	actual, boundary := svc.firstOutputWindow(proof.Bind(context.Background()), start, "")
	require.Zero(t, actual)
	require.True(t, boundary.IsZero())
}

func TestOpenAIFirstOutputRouterBlankAndEvidence(t *testing.T) {
	for _, tc := range []struct {
		data   string
		starts bool
	}{
		{`{"type":"response.output_text.delta","delta":"  "}`, false},
		{`{"type":"response.reasoning_summary_text.done","text":"\n","summary_index":0}`, false},
		{`{"type":"response.output_text.delta","delta":" ","usage":{"output_tokens":2}}`, true},
		{`{"type":"response.output_text.delta","delta":"","extra":"unknown"}`, true},
		{`{"type":"response.output_text.delta","delta":" ","delta":"answer"}`, true},
		{`{"type":"response.reasoning_text.delta","delta":"thinking"}`, true},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"step"}]}}`, true},
		{`{"type":"response.in_progress","response":{"usage":{"output_tokens":1}}}`, true},
		{`{"type":"response.in_progress","response":{"reasoning":{"encrypted_content":"opaque"}}}`, true},
		{`{"type":"response.function_call_arguments.delta","delta":" "}`, true},
		{`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"c"}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[]}}`, false},
		{`{"type":"response.created","response":{"output":[],"usage":null}}`, false},
		{`{"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[]}}`, false},
		{`{"type":"response.output_item.started","item":{"type":"reasoning","summary":[]}}`, false},
		{`{"type":"response.output_item.done","item":{"type":"reasoning","summary":[],"encrypted_content":"secret"}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"message","content":[],"extra":true}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"function_call","arguments":""}}`, true},
		{`{"type":"response.content_part.added","part":{"type":"output_text","text":" ","annotations":[]}}`, false},
		{`{"type":"response.reasoning_summary_part.done","part":{"type":"summary_text","text":" "},"summary_index":0}`, false},
		{`{"type":"response.reasoning_summary_part.done","part":{"type":"summary_text","text":" ","text":"secret"}}`, true},
		{`{"type":"response.content_part.added","part":{"type":"output_text","text":" ","usage":{}}}`, true},
		{`{"type":"response.created","response":{"store":true,"output":[]}}`, true},
		{`{"type":"response.in_progress","response":{"conversation":"other"}}`, true},
		{`{"type":"response.function_call_arguments.delta","delta":""}`, true},
		{`{"type":"response.output_text.delta","delta":" ","usage":null}`, true},
		{`{"type":"response.reasoning_summary_text.done","text":"","summary_index":-1}`, true},
		{`{"type":"response.future"}`, true},
	} {
		kind := gjson.Get(tc.data, "type").String()
		direct := openAIStreamDataStartsClientOutput(tc.data, kind)
		require.Equal(t, tc.starts, routerStartsOutput(tc.data, kind, direct), tc.data)
	}
	require.True(t, openAIStreamDataStartsClientOutput(`{"type":"response.output_text.delta","delta":" "}`, "response.output_text.delta"))
}

func TestOpenAIFirstOutputRouterCompletesInFlightEvent(t *testing.T) {
	svc := newKeepaliveForwardService(5)
	c, rec := newKeepaliveForwardContext()
	resp, _, writer := newHangingUpstreamResponse()
	defer func() { _ = writer.Close(); _ = resp.Body.Close() }()
	var proof RouterFirstOutput
	ObserveRouterResponses(c, &proof)
	start := time.Now().Add(-time.Second)
	end := start.Add(1500 * time.Millisecond)
	proof.SetDeadline(end)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = writer.Close() }()
		_, _ = io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"  \"}\n\ndata: {\"type\":\"response.reasoning_encrypted_content.delta\",\"delta\":\"opaque\"}\n")
		time.Sleep(time.Until(end.Add(-100 * time.Millisecond)))
		_, _ = io.WriteString(writer, "\n")
		time.Sleep(180 * time.Millisecond)
		_, _ = io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"answer\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[],\"usage\":{\"output_tokens\":3}}}\n\n")
	}()
	result, err := svc.handleStreamingResponse(proof.Bind(c.Request.Context()), resp, c, &Account{ID: 1, Platform: PlatformOpenAI}, start, "model", "model")
	require.NoError(t, err)
	<-done
	require.True(t, proof.Observed())
	require.False(t, proof.Incomplete())
	require.Equal(t, "encrypted", proof.Evidence())
	// The terminal snapshot is rebuilt from the deltas. Count wire events
	// separately so the same text in the snapshot cannot mask a duplicate.
	var kinds, deltas []string
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		payload, ok := extractOpenAISSEDataLine(line)
		if !ok {
			continue
		}
		require.True(t, gjson.Valid(payload))
		event := gjson.Parse(payload)
		kind := event.Get("type").String()
		kinds = append(kinds, kind)
		if kind == "response.completed" {
			require.Equal(t, "completed", event.Get("response.status").String())
			require.Equal(t, "  answer", event.Get("response.output.0.content.0.text").String())
			continue
		}
		deltas = append(deltas, event.Get("delta").String())
	}
	require.Equal(t, []string{"response.output_text.delta", "response.reasoning_encrypted_content.delta", "response.output_text.delta", "response.completed"}, kinds)
	require.Equal(t, []string{"  ", "opaque", "answer"}, deltas)
	require.EqualValues(t, 3, result.usage.OutputTokens)
}

func TestOpenAIFirstOutputRouterConvertedPartialVeto(t *testing.T) {
	for _, protocol := range []string{"responses", "messages", "chat"} {
		svc := newKeepaliveForwardService(5)
		c, _ := newKeepaliveForwardContext()
		var proof RouterFirstOutput
		proof.SetDeadline(time.Now().Add(250 * time.Millisecond))
		ctx := proof.Bind(c.Request.Context())
		watch := svc.convertedFirstOutput(ctx, true, time.Now(), &Account{ID: 1, Platform: PlatformOpenAI}, "model", nil)
		resp, _, writer := newHangingUpstreamResponse()
		go func() { _, _ = io.WriteString(writer, "data: {\"type\":\"partial") }()
		err := watch.preflightKind(c, resp, protocol)
		watch.close()
		_ = writer.Close()
		var fail *UpstreamFailoverError
		require.Error(t, err, protocol)
		require.NotErrorAs(t, err, &fail)
		require.True(t, proof.Observed())
		require.True(t, proof.Incomplete())
		require.True(t, proof.Damaged())
		require.False(t, c.Writer.Written())
	}
}

func TestOpenAIFirstOutputRouterQueuedPreamble(t *testing.T) {
	for _, line := range []string{
		"event: keepalive", ": ping", "data:", "event: response.created",
		`data: {"type":"response.created","response":{"output":[],"usage":null}}`,
		`data: {"type":"response.in_progress","sequence_number":2}`,
		`data: {"type":"keepalive"}`,
	} {
		require.False(t, routerPendingLine(line), line)
	}
	for _, line := range []string{
		"event: response.output_item.added", "data: {",
		`data: {"type":"response.in_progress","response":{"usage":{"output_tokens":3}}}`,
		`data: {"type":"keepalive","extension":"unknown"}`,
		`data: {"type":"response.reasoning_encrypted_content.delta","delta":"cipher"}`,
	} {
		require.True(t, routerPendingLine(line), line)
	}
}

func TestOpenAIFirstOutputRouterOversizedPartialVeto(t *testing.T) {
	for _, protocol := range []string{"native", "responses", "messages", "chat"} {
		svc := newKeepaliveForwardService(5)
		svc.cfg.Gateway.SSEEventMaxBytes = 128
		c, _ := newKeepaliveForwardContext()
		var proof RouterFirstOutput
		proof.SetDeadline(time.Now().Add(time.Second))
		ctx := proof.Bind(c.Request.Context())
		wire := `data: {"type":"response.output_text.delta","delta":"` + strings.Repeat("x", 150)
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(wire))}
		account := &Account{ID: 1, Platform: PlatformOpenAI}
		var err error
		if protocol == "native" {
			_, err = svc.handleStreamingResponse(ctx, resp, c, account, time.Now(), "model", "model")
		} else {
			watch := svc.convertedFirstOutput(ctx, true, time.Now(), account, "model", nil)
			err = watch.preflightKind(c, resp, protocol)
			watch.close()
		}
		_ = resp.Body.Close()
		var fail *UpstreamFailoverError
		require.ErrorIs(t, err, errSSETransportLimit, protocol)
		require.NotErrorAs(t, err, &fail)
		require.True(t, proof.Incomplete(), protocol)
		require.True(t, proof.Observed(), protocol)
		require.False(t, c.Writer.Written(), protocol)
	}
}

func TestOpenAIFirstOutputRouterPendingEvent(t *testing.T) {
	const delta = `data: {"type":"response.output_text.delta","delta":"answer"}`
	const end = "\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[],\"usage\":{\"output_tokens\":3}}}\n\n"
	for _, tc := range []struct{ name, prefix, tail, state string }{
		{"line", delta[:21], delta[21:] + end, "partial_line"},
		{"separator", delta + "\n", end[1:], "separator"},
		{"typed", "event: response.output_text.delta\n", delta + end, "event_type"},
		{"truncated", delta[:21], "", "partial_line"},
		{"cancel", delta[:21], "", "partial_line"},
		{"drip", delta[:21], "", "partial_line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newKeepaliveForwardService(5)
			c, rec := newKeepaliveForwardContext()
			ctx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			resp, _, writer := newHangingUpstreamResponse()
			defer func() { _ = resp.Body.Close() }()
			var proof RouterFirstOutput
			ObserveRouterResponses(c, &proof)
			start := time.Now()
			deadline := start.Add(350 * time.Millisecond)
			proof.SetDeadline(deadline)
			proof.SetEventDeadline(deadline.Add(500 * time.Millisecond))
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = writer.Close() }()
				_, _ = io.WriteString(writer, tc.prefix)
				time.Sleep(time.Until(deadline.Add(80 * time.Millisecond)))
				switch tc.name {
				case "cancel":
					cancel()
					<-ctx.Done()
				case "drip":
					for i := 0; i < 20; i++ {
						if _, err := io.WriteString(writer, "x"); err != nil {
							return
						}
						time.Sleep(50 * time.Millisecond)
					}
				default:
					_, _ = io.WriteString(writer, tc.tail)
				}
			}()
			result, err := svc.handleStreamingResponse(proof.Bind(ctx), resp, c, &Account{ID: 1, Platform: PlatformOpenAI}, start, "model", "model")
			elapsed := time.Since(start)
			_ = resp.Body.Close()
			<-done
			require.True(t, proof.EventPending())
			require.Equal(t, tc.state, rec.Result().Header.Get("X-Sub2-Event-Pending"))
			require.True(t, proof.Observed())
			if tc.tail == "" {
				require.Error(t, err)
				require.True(t, proof.Incomplete())
				require.Empty(t, rec.Body.String())
				if tc.name == "drip" {
					require.GreaterOrEqual(t, elapsed, 800*time.Millisecond)
					require.Less(t, elapsed, 1250*time.Millisecond)
				}
				return
			}
			require.NoError(t, err)
			require.False(t, proof.Incomplete())
			require.EqualValues(t, 3, result.usage.OutputTokens)
			require.Equal(t, 1, strings.Count(rec.Body.String(), `"delta":"answer"`))
			require.Equal(t, 1, strings.Count(rec.Body.String(), "response.completed"))
		})
	}
}

func TestRouterTransportObservationIsPassive(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	plain, end := routerWatch(req.Context()).traceRequest(req)
	require.Same(t, req, plain)
	require.Nil(t, end)
	var w RouterFirstOutput
	require.Empty(t, w.TransportFields())
	chained := false
	ctx, cancel := context.WithCancel(w.Bind(req.Context()))
	defer cancel()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: func() { chained = true }})
	first, finish := w.traceRequest(req.WithContext(ctx))
	hooks := httptrace.ContextClientTrace(first.Context())
	hooks.GetConn("ignored")
	hooks.GotConn(httptrace.GotConnInfo{Reused: true})
	hooks.WroteRequest(httptrace.WroteRequestInfo{})
	finish(nil)
	values := func() map[string]int64 {
		out := map[string]int64{}
		for _, f := range w.TransportFields() {
			require.Empty(t, f.String)
			require.Nil(t, f.Interface)
			out[f.Key] = f.Integer
		}
		return out
	}
	fields := values()
	require.EqualValues(t, 1, fields["http_reused"])
	require.GreaterOrEqual(t, fields["http_sent_ms"], int64(0))
	require.EqualValues(t, -1, fields["http_first_byte_ms"])
	second, done := w.traceRequest(req.WithContext(ctx))
	hooks.GotFirstResponseByte()
	require.True(t, chained)
	require.EqualValues(t, -1, values()["http_first_byte_ms"])
	next := httptrace.ContextClientTrace(second.Context())
	next.GetConn("ignored")
	next.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrClosedPipe})
	require.EqualValues(t, 1, values()["http_write_failed"])
	next.GetConn("ignored")
	next.GotFirstResponseByte()
	done(&http.Response{StatusCode: http.StatusTooManyRequests})
	fields = values()
	require.EqualValues(t, 2, fields["http_attempts"])
	require.EqualValues(t, 2, fields["http_gets"])
	require.EqualValues(t, 1, fields["http_writes"])
	require.EqualValues(t, 1, fields["http_saw_byte"])
	require.EqualValues(t, 0, fields["http_write_failed"])
	require.EqualValues(t, -1, fields["http_sent_ms"])
	require.EqualValues(t, 429, fields["http_status"])
	require.False(t, w.Observed())
	cancel()
	require.ErrorIs(t, second.Context().Err(), context.Canceled)
}
