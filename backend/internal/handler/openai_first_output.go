package handler

import (
	"context"
	"encoding/hex"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// A loopback caller can opt out of nested timeout retries. This is never
// permission to replay. Neither account IDs nor upstream URLs cross the wire.
const firstOutputHeader = "X-Router-First-Output"
const firstDeadlineHeader = "X-Router-First-Output-Deadline-Ms"
const eventGraceHeader = "X-Router-Event-Grace-Ms"
const admissionReceiptHeader = "X-Router-Admission-Receipt"
const admissionCutoffKey = "router_admission_cutoff"
const admissionForwardedKey = "router_admission_forwarded"

type firstOutputRoute struct {
	trace   [16]byte
	key     int64
	body    string
	stage   byte
	grace   time.Duration
	receipt bool
}
type firstOutputHint struct {
	account     service.OpenAIAccountPreference
	expires     time.Time
	done        chan struct{}
	progress    service.RouterFirstOutput
	completed   bool
	success     bool
	started     time.Time
	clientEnded atomic.Int64
	stopWatch   func() bool
	claimed     bool
	stage       byte
}
type firstOutputHints struct {
	mu       sync.Mutex
	entries  map[firstOutputRoute]*firstOutputHint
	failures map[firstOutputRoute]recentFailure
}

func takeFirstOutputRoute(r *http.Request, key int64) (firstOutputRoute, bool, time.Time) {
	receipt := r.Header.Values(admissionReceiptHeader)
	r.Header.Del(admissionReceiptHeader)
	grace := r.Header.Values(eventGraceHeader)
	r.Header.Del(eventGraceHeader)
	deadlines := r.Header.Values(firstDeadlineHeader)
	r.Header.Del(firstDeadlineHeader)
	values := r.Header.Values(firstOutputHeader)
	r.Header.Del(firstOutputHeader)
	var route firstOutputRoute
	if len(values) != 1 || len(values[0]) != 34 || values[0][32] != '.' || !strings.Contains("123e", values[0][33:]) {
		return route, false, time.Time{}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() || len(r.Header.Values("Forwarded")) > 0 || len(r.Header.Values("X-Forwarded-For")) > 0 || len(r.Header.Values("X-Real-IP")) > 0 {
		return route, false, time.Time{}
	}
	if _, err = hex.Decode(route.trace[:], []byte(values[0][:32])); err != nil {
		return firstOutputRoute{}, false, time.Time{}
	}
	route.key = key
	route.stage = values[0][33]
	// The per-dispatch time is deliberately excluded from the replay key.
	var deadline time.Time
	if len(deadlines) == 1 && len(deadlines[0]) == 13 {
		now := time.Now()
		ms, err := strconv.ParseInt(deadlines[0], 10, 64)
		remaining := time.UnixMilli(ms).Sub(now)
		if err == nil && remaining > 0 && remaining <= 30*time.Second {
			deadline = now.Add(remaining)
			route.receipt = len(receipt) == 1 && receipt[0] == "1" && (route.stage == '1' || route.stage == '2')
			if len(grace) == 1 && len(grace[0]) <= 4 {
				if ms, err := strconv.ParseUint(grace[0], 10, 16); err == nil && ms <= 3000 {
					route.grace = time.Duration(ms) * time.Millisecond
				}
			}
		}
	}
	return route, route.stage != '1', deadline
}

// Keep the original deadline for forward-time attribution. Only admission
// reserves time to return a local receipt before the loopback caller leaves.
func (route firstOutputRoute) startAdmission(c *gin.Context, end time.Time, retry bool) {
	c.Request = c.Request.WithContext(service.WithRouterSlotDeadline(c.Request.Context(), end, retry))
	if route.receipt {
		reserve := min(150*time.Millisecond, max(0, time.Until(end)/5))
		c.Set(admissionCutoffKey, end.Add(-reserve))
	}
}

func routerAdmissionEnd(c *gin.Context) time.Time {
	if cutoff := c.GetTime(admissionCutoffKey); !cutoff.IsZero() && !c.GetBool(admissionForwardedKey) {
		return cutoff
	}
	return service.RouterSlotDeadline(c.Request.Context())
}

func (hint *firstOutputHint) expired(now time.Time) bool {
	if hint.expires.After(now) {
		return false
	}
	select {
	case <-hint.done:
		return true
	default:
		// A long running response or billing drain still owns this slot.
		return false
	}
}

func (h *firstOutputHints) remember(route firstOutputRoute, account *service.Account) *firstOutputHint {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = make(map[firstOutputRoute]*firstOutputHint)
	}
	now := time.Now()
	route.grace = 0 // Timing options never participate in the replay key.
	route.receipt = false
	key := route
	key.stage = 0
	if len(h.entries) >= 2048 && h.entries[key] == nil {
		for k, v := range h.entries {
			if v.expired(now) {
				delete(h.entries, k)
			}
		}
		if len(h.entries) >= 2048 {
			return nil
		}
	}
	hint := &firstOutputHint{account: service.OpenAIAccountHint(account), expires: now.Add(90 * time.Second), done: make(chan struct{})}
	hint.stage = route.stage
	route.stage = 0
	if prev := h.entries[route]; prev != nil && prev.claimed {
		hint.account = hint.account.After(prev.account)
		// take has waited for done and consumed the same trace, API key and
		// canonical body. This hint cannot admit another upstream request.
		if prev.stage == '1' && hint.stage == '2' {
			hint.progress.InheritPromptTimeout(&prev.progress)
		}
	}
	h.entries[route] = hint
	return hint
}

// Wait only for local cancellation cleanup. Never overlap an active billing
// drain, or mistake a timed out wait for proof that a provider did no work.
func (h *firstOutputHints) take(ctx context.Context, route firstOutputRoute) (service.OpenAIAccountPreference, string) {
	h.mu.Lock()
	stage := route.stage
	route.grace = 0
	route.receipt = false
	route.stage = 0
	hint := h.entries[route]
	h.mu.Unlock()
	var empty service.OpenAIAccountPreference
	if hint == nil || hint.expired(time.Now()) {
		if stage == '2' || stage == 0 {
			return empty, ""
		}
		return empty, "missing_proof"
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return empty, "client_canceled"
	case <-timer.C:
		select {
		case <-hint.done:
		default:
			return empty, "active"
		}
	case <-hint.done:
	}
	if stage == 'e' {
		if hint.stage != '1' || !hint.success || !hint.progress.ConfirmedEmpty() {
			return empty, "unconfirmed_empty"
		}
	} else if stage == '3' && hint.stage != '2' || stage == '2' && hint.stage != '1' {
		return empty, "stage_mismatch"
	} else if hint.completed {
		return empty, "completed_or_generated"
	} else if hint.progress.Incomplete() {
		return empty, "incomplete_event"
	} else if hint.progress.Observed() {
		return empty, hint.progress.Evidence()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries[route] != hint {
		return empty, "superseded"
	}
	if hint.claimed {
		return empty, "claimed"
	}
	hint.claimed = true
	return hint.account, ""
}

// This cache can only rank candidates on a later independent request. A
// matching digest never authorizes a POST or bypasses a session binding.
type recentFailure struct {
	account service.OpenAIAccountPreference
	expires time.Time
}

func (h *firstOutputHints) recent(route firstOutputRoute) service.OpenAIAccountPreference {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.failures[firstOutputRoute{key: route.key, body: route.body}]
	if time.Now().Before(f.expires) {
		return f.account
	}
	return service.OpenAIAccountPreference{}
}

func (h *firstOutputHints) end(route firstOutputRoute, first *firstOutputHint, success, generated, disconnected, written bool, log *zap.Logger) {
	if first == nil {
		return
	}
	first.completed = success || generated
	first.success = success && !disconnected
	elapsed := time.Since(first.started)
	first.stopWatch()
	client := elapsed
	if at := first.clientEnded.Load(); at > 0 && time.Duration(at) < elapsed {
		client = time.Duration(at)
		disconnected = true
		first.success = false
	}
	unhealthy := first.progress.Damaged() || disconnected || !success && (generated || first.progress.Observed())
	if first.completed || disconnected || written || unhealthy {
		first.progress.ClearPromptTimeout()
	}
	if unhealthy {
		h.mu.Lock()
		if h.failures == nil {
			h.failures = make(map[firstOutputRoute]recentFailure)
		}
		now := time.Now()
		if len(h.failures) >= 1024 {
			for k, v := range h.failures {
				if !v.expires.After(now) {
					delete(h.failures, k)
				}
			}
		}
		if len(h.failures) < 1024 {
			h.failures[firstOutputRoute{key: route.key, body: route.body}] = recentFailure{account: first.account, expires: now.Add(90 * time.Second)}
		}
		h.mu.Unlock()
	}
	close(first.done)
	log.With(first.progress.TransportFields()...).Info("responses.forward_finished",
		zap.Bool("event_handoff", first.progress.EventPending()), zap.String("first_evidence", first.progress.Evidence()), zap.Bool("upstream_stream", first.progress.StreamOpened()), zap.Bool("incomplete_event", first.progress.Incomplete()),
		zap.Bool("wrote_response", written), zap.Bool("observed", first.progress.Observed()), zap.Bool("shared_deadline", first.progress.SharedDeadline()),
		zap.Duration("forward_duration", elapsed), zap.Int64("client_forward_ms", client.Milliseconds()), zap.Int64("after_disconnect_ms", (elapsed-client).Milliseconds()), zap.String("stage", string(route.stage)), zap.Bool("generated", generated), zap.Bool("empty_terminal", first.progress.ConfirmedEmpty()), zap.Bool("disconnected", disconnected), zap.Bool("forward_ok", success))
}

func (h *firstOutputHints) bind(c *gin.Context, ctx context.Context, route firstOutputRoute, account *service.Account, deadline time.Time) (*firstOutputHint, context.Context) {
	if route.receipt {
		c.Set(admissionForwardedKey, true)
	}
	first := h.remember(route, account)
	if first == nil {
		return nil, service.WithRouterFirstOutput(ctx)
	}
	if !c.Writer.Written() && !service.IsResponseCommitted(c) {
		first.progress.SetDeadline(deadline)
		if !deadline.IsZero() && route.grace > 0 {
			first.progress.SetEventDeadline(deadline.Add(route.grace))
		}
	}
	first.started = time.Now()
	first.stopWatch = context.AfterFunc(c.Request.Context(), func() {
		first.clientEnded.Store(int64(time.Since(first.started)))
	})
	service.ObserveRouterResponses(c, &first.progress)
	return first, first.progress.Bind(ctx)
}

// A stalled half-frame may already contain a product. Stop here, before
// Router cancels the transport and spends its second dispatch on a veto.
func stopIncompleteRouterEvent(c *gin.Context, first *firstOutputHint, err error) bool {
	if first == nil || err == nil || !first.progress.Incomplete() {
		return false
	}
	// Only headers have been flushed for this handoff. Router owns the
	// preflight error. Do not append JSON or dispatch another upstream.
	if first.progress.EventPending() {
		return true
	}
	if c.Writer.Written() || service.IsResponseCommitted(c) || c.Request.Context().Err() != nil {
		return false
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("X-Sub2-Retry-Safe", "false")
	c.Header("X-Should-Retry", "false")
	c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "server_error", "code": "incomplete_upstream_event", "message": "Upstream stopped during an event. The result is unknown and was not replayed."}})
	return true
}

// routerSlotExpired stops local admission. Never certify a replay or report
// an account failure here. Only the Router owns the next dispatch.
func routerSlotExpired(c *gin.Context, log *zap.Logger) bool {
	if c == nil || c.Request == nil {
		return false
	}
	ctx := c.Request.Context()
	end := routerAdmissionEnd(c)
	if end.IsZero() {
		return false
	}
	if failoverClientGone(c) {
		return true
	}
	if time.Now().Before(end) {
		return false
	}
	log.Info("responses.admission_deadline")
	receipt := !c.GetTime(admissionCutoffKey).IsZero() && !c.GetBool(admissionForwardedKey)
	// Without a negotiated receipt, let Router's own timeout win despite
	// rounding the loopback Unix-ms deadline down.
	if remaining := time.Until(end.Add(10 * time.Millisecond)); !receipt && remaining > 0 {
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	if !failoverClientGone(c) && !c.Writer.Written() && !service.IsResponseCommitted(c) {
		if receipt {
			c.Header("X-Sub2-Failure-Scope", string(service.GatewayFailureScopeRequest))
			c.Header("X-Sub2-Semantic-Started", "false")
			c.Header("X-Sub2-Error-Code", "admission_timeout")
		}
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": gin.H{"type": "server_error", "code": "admission_timeout", "message": "Request deadline reached during admission"}})
	}
	return true
}

// Both Responses handlers use the same evidence for Router's 504 recovery.
// A sent response, missing observation or empty completion cannot certify a timeout.
func (first *firstOutputHint) markRouterTimeout(c *gin.Context, failure *service.UpstreamFailoverError, movable, streamStarted bool) {
	if !movable || first == nil || first.completed || first.progress.Observed() || first.progress.Damaged() ||
		first.progress.ConfirmedEmpty() || streamStarted || c.Writer.Written() || service.IsResponseCommitted(c) ||
		c.Request.Context().Err() != nil || !failure.ShouldRetryNextAccount() || failure.Reason != service.FirstOutputTimeoutReason {
		return
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("X-Sub2-Retry-Safe", "true")
	c.Header("X-Sub2-Semantic-Started", "false")
	c.Header("X-Sub2-Error-Code", string(service.FirstOutputTimeoutReason))
	scope := service.GatewayFailureScopeAccount
	if failure.Scope == service.GatewayFailureScopeRequest && !c.GetTime(admissionCutoffKey).IsZero() {
		scope = service.GatewayFailureScopeRequest
	}
	c.Header("X-Sub2-Failure-Scope", string(scope))
}

// Evaluate the original request on timeout, before authorizing a direct
// client's account switch. Client tools run outside the gateway.
func firstOutputCanMove(r *http.Request, body []byte) bool {
	if len(r.Header.Values("X-Codex-Turn-State")) != 0 || !gjson.ValidBytes(body) {
		return false
	}
	safe := true
	seen := make(map[string]bool)
	gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body))).ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "store", "background":
			safe = v.Type == gjson.False
		case "previous_response_id", "conversation", "context_management":
			safe = v.Type == gjson.Null
		case "tools":
			safe = localOutputTools(v, 0)
		case "input":
			if v.IsArray() {
				v.ForEach(func(_, item gjson.Result) bool {
					switch item.Get("type").String() {
					case "item_reference", "compaction_trigger":
						safe = false
					case "additional_tools":
						safe = localOutputTools(item.Get("tools"), 0)
					}
					return safe
				})
			}
		default:
			return true
		}
		if seen[k.Str] {
			safe = false
		}
		seen[k.Str] = true
		return safe
	})
	return safe && seen["store"]
}

func localOutputTools(tools gjson.Result, depth int) bool {
	if !tools.IsArray() || depth > 8 {
		return false
	}
	safe := true
	tools.ForEach(func(_, tool gjson.Result) bool {
		switch tool.Get("type").String() {
		case "function", "custom":
			safe = tool.Get("name").String() != "" && !tool.Get("tools").Exists()
		case "namespace":
			safe = localOutputTools(tool.Get("tools"), depth+1)
		default:
			safe = false
		}
		return safe
	})
	return safe
}
