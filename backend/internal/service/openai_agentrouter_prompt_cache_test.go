package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/resinrecovery"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const promptTestThread = "018f98b2-3210-7abc-8def-0123456789ab"

func promptTestBody() string {
	return strings.ReplaceAll(`{"input":[{"role":"user","content":"THREAD"}],"model":"gpt-6.3-astra","stream":true,"store":false,"client_metadata":{"thread_id":"THREAD","session_id":"THREAD"},"prompt_cache_key":"THREAD"}`, "THREAD", promptTestThread)
}

func TestOpenAIFirstOutputPromptScope(t *testing.T) {
	body := promptTestBody()
	for _, bad := range []string{
		strings.Replace(body, "astra", "other", 1),
		strings.Replace(body, "false", "true", 1),
		strings.Replace(body, "true", "false", 1),
		strings.Replace(body, "session_id", "missing", 1),
		strings.Replace(body, "thread_id", "missing", 1),
		strings.Replace(body, `"thread_id":`, `"thread_id":"other","thread_id":`, 1),
		strings.Replace(body, "prompt_cache_key", "missing", 1),
		strings.ReplaceAll(body, promptTestThread, "custom"),
		strings.Replace(body, `"prompt_cache_key":`, `"prompt_cache_key":null,"prompt_cache_key":`, 1),
		strings.Replace(body, `"prompt_cache_key":`, `"previous_response_id":"resp_1","prompt_cache_key":`, 1),
		strings.Replace(body, `"prompt_cache_key":`, `"conversation":"remote","prompt_cache_key":`, 1),
		strings.Replace(body, `"prompt_cache_key":`, `"background":true,"prompt_cache_key":`, 1),
	} {
		_, ok := agentPromptField([]byte(bad))
		require.False(t, ok, bad)
	}
	var cache agentPromptCache
	defer cache.entries.Close()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	apply := func(id, group int64, stage byte, prior agentPromptVersion) (agentPromptAttempt, string) {
		c.Set("api_key", &APIKey{ID: id, GroupID: &group, Group: &Group{Platform: PlatformComposite}})
		w := new(RouterFirstOutput)
		w.SetDeadline(time.Now().Add(time.Second))
		w.SetPromptStage(stage)
		w.prompt.prior = prior
		src := []byte(body)
		out := cache.wireBody(w, c, account, src)
		require.Equal(t, body, string(src))
		return w.prompt, string(out)
	}
	first, initial := apply(1, 2, '1', agentPromptVersion{})
	require.Equal(t, body, initial)
	require.NotEmpty(t, first.version.scope)
	for _, arg := range []struct {
		id, group int64
		stage     byte
	}{
		{1, 2, '1'}, {1, 2, '3'}, {1, 2, 'e'}, {2, 2, '2'}, {1, 3, '2'}, {0, 2, '2'}, {1, 0, '2'},
	} {
		_, out := apply(arg.id, arg.group, arg.stage, first.version)
		require.Equal(t, body, out)
	}
	c.Request.Header.Set(openAICodexTurnStateHeader, "bound")
	_, bound := apply(1, 2, '2', first.version)
	require.Equal(t, body, bound)
	c.Request.Header.Del(openAICodexTurnStateHeader)
	trial, out := apply(1, 2, '2', first.version)
	require.NotEmpty(t, trial.trial)
	require.Equal(t, trial.trial, gjson.Get(out, "prompt_cache_key").String())
	require.Equal(t, body, strings.Replace(out, trial.trial, promptTestThread, 1))
	_, unconfirmed := apply(1, 2, '1', agentPromptVersion{})
	require.Equal(t, body, unconfirmed)
}

func TestOpenAIFirstOutputPromptProof(t *testing.T) {
	for _, name := range []string{"valid", "no-write", "write-failed", "multiple-writes", "transport", "opened", "first-byte", "partial", "output", "headers", "no-deadline", "cancelled", "earlier-byte"} {
		t.Run(name, func(t *testing.T) {
			var w, next RouterFirstOutput
			w.SetPromptStage('1')
			w.prompt.version.scope = "thread"
			if name != "no-deadline" {
				w.SetDeadline(time.Now().Add(time.Second))
			}
			req, finish := w.traceRequest(httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
			h := httptrace.ContextClientTrace(req.Context())
			if name == "earlier-byte" {
				h.GotFirstResponseByte()
			}
			h.GetConn("host")
			switch name {
			case "no-write":
			case "write-failed":
				h.WroteRequest(httptrace.WroteRequestInfo{Err: http.ErrAbortHandler})
			default:
				h.WroteRequest(httptrace.WroteRequestInfo{})
			}
			switch name {
			case "first-byte":
				h.GotFirstResponseByte()
			case "multiple-writes":
				h.WroteRequest(httptrace.WroteRequestInfo{})
			case "partial":
				w.markIncomplete()
			case "output":
				w.observed.Store(true)
			case "opened":
				w.opened.Store(true)
			}
			if name == "headers" {
				finish(&http.Response{StatusCode: 200})
			} else {
				finish(nil)
			}
			if name != "transport" {
				w.notePromptHeaderTimeout()
			}
			if name == "cancelled" {
				w.ClearPromptTimeout()
			}
			next.InheritPromptTimeout(&w)
			require.Equal(t, name == "valid", next.prompt.prior.scope != "")
		})
	}
}

func TestOpenAIFirstOutputPromptWithResinControl(t *testing.T) {
	// The repository acquires a lease using the traced business context.
	// A real control POST must not count as a write or a response byte.
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/acquire") {
			t.Error("unexpected control request")
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"recovery_version": 1, "status": "available",
			"lease": map[string]string{"account": "test", "node_hash": strings.Repeat("1", 32),
				"created_at_ns": "1790000000000000001", "egress_ip": "198.51.100.1"},
		}); err != nil {
			t.Error(err)
		}
	}))
	defer control.Close()
	addr, err := url.Parse(control.URL)
	require.NoError(t, err)
	m := resinrecovery.New(resinrecovery.Config{Enabled: true, ProxyEndpoints: []string{addr.Host}})
	var first, next RouterFirstOutput
	first.SetDeadline(time.Now().Add(30 * time.Second))
	first.SetPromptStage('1')
	first.prompt.version.scope = "thread"
	req, finish := first.traceRequest(httptest.NewRequest(http.MethodPost, "https://agentrouter.org/v1/responses", nil))
	lease := m.Prepare(req.Context(), "socks5h://Global.test:dummy@"+addr.Host, req.URL)
	require.NotNil(t, lease)
	trace := httptrace.ContextClientTrace(req.Context())
	trace.GetConn(req.URL.Host)
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	finish(nil)
	first.notePromptHeaderTimeout()
	next.InheritPromptTimeout(&first)
	require.Equal(t, first.prompt.version, next.prompt.prior)
	var cache agentPromptCache
	defer cache.entries.Close()
	next.SetPromptStage('2')
	cache.selectKey(&next.prompt, "thread", time.Now())
	require.NotEmpty(t, next.prompt.trial)
}

func TestOpenAIFirstOutputPromptCommit(t *testing.T) {
	var cache agentPromptCache
	defer cache.entries.Close()
	now := time.Now()
	original := agentPromptVersion{scope: "thread"}
	attempt := func(at time.Time, version agentPromptVersion) *RouterFirstOutput {
		w := new(RouterFirstOutput)
		w.prompt.stage = '2'
		w.prompt.prior = version
		cache.selectKey(&w.prompt, version.scope, at)
		return w
	}
	var wg sync.WaitGroup
	trials := make(chan *RouterFirstOutput, 16)
	for range 16 {
		wg.Add(1)
		go func() { defer wg.Done(); trials <- attempt(now, original) }()
	}
	wg.Wait()
	close(trials)
	var old *RouterFirstOutput
	for w := range trials {
		if w.prompt.trial != "" {
			require.Nil(t, old)
			old = w
		}
	}
	require.NotNil(t, old)
	for _, event := range []string{
		`{"type":"response.failed"}`,
		`{"type":"response.completed","response":{"status":"incomplete","output":[]}}`,
		`{"type":"response.completed","response":{"status":"completed","output":[]}}`,
		`{"type":"response.completed","response":{"status":"completed","output":[],"error":{"message":"failed"}}}`,
	} {
		w := &RouterFirstOutput{prompt: old.prompt}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		ObserveRouterResponses(c, w)
		observeRouterEvent(c, []byte(event), gjson.Get(event, "type").String())
		cache.confirm(w, 0)
		require.Empty(t, cache.load(original.scope).active)
	}
	next := attempt(now.Add(agentPromptCooldown), original)
	require.NotEmpty(t, next.prompt.trial)
	require.NotEqual(t, old.prompt.trial, next.prompt.trial)
	for _, w := range []*RouterFirstOutput{old, next, old} {
		w.product.Store(true)
		w.prompt.completed = true
		cache.confirm(w, 0)
	}
	b := cache.load(original.scope)
	require.Equal(t, next.prompt.trial, b.active)
	require.Equal(t, "adopted", next.prompt.action)
	reuse := attempt(now, original)
	require.Empty(t, reuse.prompt.trial)
	require.Equal(t, b.active, reuse.prompt.version.active)
	require.Empty(t, attempt(time.Now(), reuse.prompt.version).prompt.trial)
	cache.entries.Close()
	require.Zero(t, cache.entries.ItemCount())
}

type promptSlowClose struct {
	io.Reader
	called  chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *promptSlowClose) Close() error {
	b.once.Do(func() {
		close(b.called)
		select {
		case <-b.release:
		case <-time.After(5 * time.Second):
		}
	})
	return nil
}

func TestOpenAIFirstOutputPromptPublishedBeforeClose(t *testing.T) {
	svc := newKeepaliveForwardService(3)
	defer svc.agentPromptKeys.entries.Close()
	c, rec := newKeepaliveForwardContext()
	var w RouterFirstOutput
	w.prompt.stage = '2'
	w.prompt.prior = agentPromptVersion{scope: "thread"}
	svc.agentPromptKeys.selectKey(&w.prompt, "thread", time.Now())
	candidate := w.prompt.trial
	require.NotEmpty(t, candidate)
	ObserveRouterResponses(c, &w)
	stream := `data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":80},"output_tokens":1}}}

`
	body := &promptSlowClose{Reader: strings.NewReader(stream), called: make(chan struct{}), release: make(chan struct{})}
	resp := &http.Response{Body: body, Header: http.Header{"Content-Type": {"text/event-stream"}}, StatusCode: 200}
	done := make(chan error, 1)
	go func() {
		_, err := svc.handleStreamingResponse(w.Bind(c.Request.Context()), resp, c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, time.Now(), "gpt-6.3-astra", "gpt-6.3-astra")
		done <- err
	}()
	select {
	case <-body.called:
		var next agentPromptAttempt
		next.stage = '1'
		svc.agentPromptKeys.selectKey(&next, "thread", time.Now())
		close(body.release)
		require.Equal(t, candidate, next.version.active)
	case <-time.After(4 * time.Second):
		close(body.release)
		t.Fatal("upstream close was not reached")
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not return after close")
	}
	require.Contains(t, rec.Body.String(), "response.completed")
	require.Equal(t, 80, w.prompt.readTokens)
}
