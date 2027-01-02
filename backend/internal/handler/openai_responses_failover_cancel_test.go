//go:build unit

package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// openAIResponsesFailoverCancelUpstream 固定返回 HTTP 520，可在首次上游调用时
// 触发回调（用于模拟“上游在途期间客户端断开”）。
type openAIResponsesFailoverCancelUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	accountIDs []int64
	onFirstDo  func()
}

func (u *openAIResponsesFailoverCancelUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	first := len(u.accountIDs) == 1
	u.mu.Unlock()
	if first && u.onFirstDo != nil {
		u.onFirstDo()
	}
	return &http.Response{
		StatusCode: 520,
		Header:     http.Header{"Content-Type": []string{"text/html"}},
		Body:       io.NopCloser(bytes.NewBufferString("<html>520: unknown error</html>")),
	}, nil
}

func (u *openAIResponsesFailoverCancelUpstream) calls() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func newOpenAIResponsesFailoverTestHandler(t *testing.T, upstream service.HTTPUpstream) *OpenAIGatewayHandler {
	return newOpenAIResponsesFailoverTestHandlerWithTimeoutCache(t, upstream, nil)
}

func newOpenAIResponsesFailoverTestHandlerWithTimeoutCache(t *testing.T, upstream service.HTTPUpstream, cache service.GatewayCache) *OpenAIGatewayHandler {
	return newOpenAIResponsesFailoverTestHandlerWithRuntime(t, upstream, cache, 0, nil)
}

func newOpenAIResponsesFailoverTestHandlerWithRuntime(t *testing.T, upstream service.HTTPUpstream, cache service.GatewayCache, accountConcurrency int, concurrencyCache service.ConcurrencyCache) *OpenAIGatewayHandler {
	return newOpenAIResponsesFailoverTestHandlerForPlatform(t, upstream, cache, accountConcurrency, concurrencyCache, service.PlatformOpenAI)
}

func newOpenAIResponsesFailoverTestHandlerForPlatform(t *testing.T, upstream service.HTTPUpstream, cache service.GatewayCache, accountConcurrency int, concurrencyCache service.ConcurrencyCache, platform string, channels ...*service.ChannelService) *OpenAIGatewayHandler {
	return newOpenAIResponsesFailoverTestHandlerWithAccountCount(t, upstream, cache, accountConcurrency, concurrencyCache, platform, 2, nil, channels...)
}

func newOpenAIResponsesFailoverTestHandlerWithAccountCount(t *testing.T, upstream service.HTTPUpstream, cache service.GatewayCache, accountConcurrency int, concurrencyCache service.ConcurrencyCache, platform string, accountCount int, usageRepo service.UsageLogRepository, channels ...*service.ChannelService) *OpenAIGatewayHandler {
	t.Helper()
	return newResponsesTestHandlerForEndpoint(t, "https://example.com", upstream, cache, accountConcurrency, concurrencyCache, platform, accountCount, usageRepo, channels...)
}

func newResponsesTestHandlerForEndpoint(t *testing.T, endpoint string, upstream service.HTTPUpstream, cache service.GatewayCache, accountConcurrency int, concurrencyCache service.ConcurrencyCache, platform string, accountCount int, usageRepo service.UsageLogRepository, channels ...*service.ChannelService) *OpenAIGatewayHandler {
	t.Helper()
	if accountCount < 1 {
		t.Fatalf("accountCount must be positive, got %d", accountCount)
	}
	accounts := make([]service.Account, accountCount)
	for i := range accounts {
		id := int64(i + 1)
		accountPlatform := platform
		if accountPlatform == "" {
			accountPlatform = service.PlatformOpenAI
		}
		accounts[i] = service.Account{
			ID: id, Name: fmt.Sprintf("responses-account-%d", id), Platform: accountPlatform,
			Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true,
			Concurrency: accountConcurrency, Priority: i,
			Credentials: map[string]any{"access_token": fmt.Sprintf("token-%d", id)},
		}
	}
	var channelService *service.ChannelService
	if len(channels) > 0 {
		channelService = channels[0]
	}
	accountRepo := openAIImagesFailoverAccountRepo{accounts: accounts}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	if cache != nil {
		cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 1
		for i := range accounts {
			accounts[i].Type = service.AccountTypeAPIKey
			accounts[i].Credentials = map[string]any{"api_key": "test-key", "base_url": endpoint}
		}
	}
	if platform != service.PlatformOpenAI {
		for i := range accounts {
			accounts[i].Platform = platform
			accounts[i].Type = service.AccountTypeAPIKey
			accounts[i].Credentials = map[string]any{"api_key": "test-key", "base_url": "https://example.com", "api_protocol": service.APIProtocolAnthropic}
		}
	}
	concurrencyService := service.NewConcurrencyService(concurrencyCache)
	var gatewayConcurrency *service.ConcurrencyService
	if concurrencyCache != nil {
		gatewayConcurrency = concurrencyService
	}
	gatewayService := service.NewOpenAIGatewayService(
		accountRepo,
		usageRepo,
		nil,
		nil,
		nil,
		nil,
		cache,
		cfg,
		nil,
		gatewayConcurrency,
		service.NewBillingService(cfg, nil),
		nil,
		nil,
		upstream,
		&service.DeferredService{},
		nil,
		nil,
		nil,
		channelService,
		nil,
		nil,
		nil,
	)
	billingService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingService.Stop)
	handler := NewOpenAIGatewayHandler(
		gatewayService,
		concurrencyService,
		billingService,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil,
		nil,
		nil,
		nil,
		cfg,
	)
	handler.maxAccountSwitches = 10
	return handler
}

type timeoutThenSuccessUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	accountIDs []int64
}

func (u *timeoutThenSuccessUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	attempt := len(u.accountIDs)
	u.mu.Unlock()
	if attempt < 5 {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	stream := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(stream)), Request: req}, nil
}

func (u *timeoutThenSuccessUpstream) attemptedAccounts() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func TestResponsesFirstOutputTimeoutStopsAfterOneSwitchWithoutSessionExclusion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &timeoutThenSuccessUpstream{}
	cache := &handlerSessionExclusionCache{}
	usageRepo := &compositePoolUsageLogRepo{}
	h := newOpenAIResponsesFailoverTestHandlerWithAccountCount(t, upstream, cache, 0, nil, service.PlatformOpenAI, 5, usageRepo)
	h.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 1
	h.cfg.Gateway.OpenAIHighEffortFirstOutputTimeoutSeconds = 1
	c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
	body := []byte(`{"model":"gpt-5.2","stream":true,"store":false,"input":"hello"}`)
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	c.Request.Header.Set("session_id", "timeout-session")
	h.Responses(c)
	require.Equal(t, []int64{1, 2}, upstream.attemptedAccounts(), "first-output timeout allows one account switch")
	require.False(t, cache.recorded, "first-output timeout does not create a session exclusion")
	require.Equal(t, http.StatusBadGateway, rec.Code)
}

type responseFailAfterVisibleUpstream struct {
	service.HTTPUpstream
	calls int
}

func (u *responseFailAfterVisibleUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.calls++
	stream := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"already visible\"}\n\n" +
		"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1},\"error\":{\"code\":\"server_error\",\"message\":\"after output\"}}}\n\n"
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(stream)), Request: req}, nil
}

func TestResponsesFirstOutputRetryStopsAfterVisibleOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &responseFailAfterVisibleUpstream{}
	usageRepo := &compositePoolUsageLogRepo{}
	h := newOpenAIResponsesFailoverTestHandlerWithAccountCount(t, upstream, nil, 0, nil, service.PlatformOpenAI, 5, usageRepo)
	c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
	body := []byte(`{"model":"gpt-5.2","stream":true,"input":"hello"}`)
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	h.Responses(c)
	require.Equal(t, 1, upstream.calls, "output already delivered to the client must never be replayed")
	require.Equal(t, 1, strings.Count(rec.Body.String(), "already visible"))
	logs := usageRepo.snapshot()
	require.Len(t, logs, 1, "partial output must complete usage recording without a recovered panic")
	require.Equal(t, int64(1), logs[0].AccountID)
}

type canceledFirstOutputUpstream struct {
	service.HTTPUpstream
	cancelClient context.CancelFunc
	calls        int
}

func (u *canceledFirstOutputUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.calls++
	<-req.Context().Done() // confirm the local timer before disconnecting the client
	u.cancelClient()
	return nil, req.Context().Err()
}

type handlerSessionExclusionCache struct {
	service.GatewayCache
	accountID      int64
	recorded       bool
	contextErr     error
	excluded       []int64
	group          int64
	session, model string
	failedAccount  int64
}

func (c *handlerSessionExclusionCache) GetSessionAccountID(context.Context, int64, string) (int64, error) {
	return c.accountID, nil
}
func (c *handlerSessionExclusionCache) SetSessionAccountID(_ context.Context, _ int64, _ string, id int64, _ time.Duration) error {
	c.accountID = id
	return nil
}
func (c *handlerSessionExclusionCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}
func (c *handlerSessionExclusionCache) DeleteSessionAccountID(context.Context, int64, string) error {
	c.accountID = 0
	return nil
}
func (c *handlerSessionExclusionCache) GetOpenAISessionAccountExclusions(context.Context, int64, string, string) ([]int64, error) {
	return c.excluded, nil
}
func (c *handlerSessionExclusionCache) RecordOpenAISessionAccountExclusion(ctx context.Context, group int64, session string, model string, account int64, _ time.Duration) error {
	c.recorded = true
	c.contextErr = ctx.Err()
	c.group, c.session, c.model, c.failedAccount = group, session, model, account
	return c.contextErr
}

func TestResponsesConfirmedTimeoutDoesNotCreateSessionExclusionAfterDisconnect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cache := &handlerSessionExclusionCache{}
	upstream := &canceledFirstOutputUpstream{cancelClient: cancel}
	handler := newOpenAIResponsesFailoverTestHandlerWithTimeoutCache(t, upstream, cache)
	c, rec := newOpenAIResponsesFailoverTestContext(t, ctx)
	body := []byte(`{"model":"gpt-5.1","stream":true,"input":"hello"}`)
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	c.Request.Header.Set("session_id", "timeout-session")
	handler.Responses(c)
	require.False(t, cache.recorded, "first-output timeouts must not cool or exclude an account for later requests")
	require.Equal(t, 1, upstream.calls, "cancellation must not trigger another upstream attempt")
	require.Equal(t, statusClientClosedRequest, c.Writer.Status())
	require.Zero(t, rec.Body.Len())
}

func TestResponsesSessionBindingExclusionExhaustionReturnsCapacity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := &handlerSessionExclusionCache{excluded: []int64{1, 2}}
	upstream := &openAIResponsesFailoverCancelUpstream{}
	handler := newOpenAIResponsesFailoverTestHandlerWithTimeoutCache(t, upstream, cache)
	c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
	c.Request.Header.Set("session_id", "timeout-session")
	handler.Responses(c)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "api_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
	require.Empty(t, upstream.calls())
}

func newOpenAIResponsesFailoverTestContext(t *testing.T, ctx context.Context) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	groupID := int64(3131)
	body := []byte(`{"model":"gpt-5.1","stream":false,"input":"hello"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      99,
		GroupID: &groupID,
		Group: &service.Group{
			ID:       groupID,
			Platform: service.PlatformOpenAI,
		},
		User: &service.User{ID: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100, Concurrency: 0})
	return c, rec
}

// TestOpenAIGatewayHandlerResponses_FailoverAbortsWhenClientDisconnected 复现
// #4257：客户端在上游请求在途期间断开，上游随后返回可 failover 的 520。
// 期望：不再用已取消的 context 重新选号（不触达账号 2）、不把取消误报成
// 502 账号耗尽、请求按 499 归类。
func TestOpenAIGatewayHandlerResponses_FailoverAbortsWhenClientDisconnected(t *testing.T) {
	gin.SetMode(gin.TestMode)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	upstream := &openAIResponsesFailoverCancelUpstream{onFirstDo: cancel}
	handler := newOpenAIResponsesFailoverTestHandler(t, upstream)
	c, rec := newOpenAIResponsesFailoverTestContext(t, ctx)

	handler.Responses(c)

	require.Equal(t, []int64{1}, upstream.calls(), "客户端断开后不应再切换到账号 2")
	require.Equal(t, statusClientClosedRequest, c.Writer.Status(), "应按 499 归类")
	require.Zero(t, rec.Body.Len(), "不应写入 502 错误响应体")

	_, hasFinalUpstreamErr := c.Get(service.OpsUpstreamStatusCodeKey)
	require.False(t, hasFinalUpstreamErr, "不应记录 failover 耗尽的上游错误终态")

	// 真实发生过的 520 应保留 failover 事件（service 层在返回 failover 错误前记录）
	rawEvents, ok := c.Get(service.OpsUpstreamErrorsKey)
	require.True(t, ok)
	events, ok := rawEvents.([]*service.OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.Equal(t, "failover", events[0].Kind)
	require.Equal(t, 520, events[0].UpstreamStatusCode)
}

// TestOpenAIGatewayHandlerResponses_FailoverContinuesForConnectedClient 回归
// 守卫：客户端在线时 failover 行为不变——切换到账号 2，两个账号都 520 后按
// 耗尽返回 502。
func TestOpenAIGatewayHandlerResponses_FailoverContinuesForConnectedClient(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := &openAIResponsesFailoverCancelUpstream{}
	handler := newOpenAIResponsesFailoverTestHandler(t, upstream)
	c, rec := newOpenAIResponsesFailoverTestContext(t, nil)

	handler.Responses(c)

	require.Equal(t, []int64{1, 2}, upstream.calls(), "在线客户端应正常切换账号")
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
}

type sessionBindingInvalidationUpstream struct {
	service.HTTPUpstream
	ids []int64
}

func (u *sessionBindingInvalidationUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	u.ids = append(u.ids, id)
	return &http.Response{StatusCode: 409, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"error":{"code":"session_binding_invalidated","type":"invalid_request_error","message":"session binding invalidated: fixture [trace_id=redacted code=30013]","param":""}}`)), Request: req}, nil
}
func TestSessionBindingRejectionRecordsRoutingModelAcrossHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, protocol := range []string{"responses", "chat", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			cache := &handlerSessionExclusionCache{}
			upstream := &sessionBindingInvalidationUpstream{}
			channels := service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{
				channels: []service.Channel{{ID: 7701, Name: "binding-regression", Status: service.StatusActive,
					GroupIDs: []int64{3131}, ModelMapping: map[string]map[string]string{service.PlatformOpenAI: {"public-model": "mapped-model"}}}},
				groupPlatforms: map[int64]string{3131: service.PlatformOpenAI},
			}, nil, nil, nil, nil)
			handler := newOpenAIResponsesFailoverTestHandlerForPlatform(t, upstream, cache, 0, nil, service.PlatformOpenAI, channels)
			c, _ := newOpenAIResponsesFailoverTestContext(t, context.Background())
			key, ok := middleware2.GetAPIKeyFromContext(c)
			require.True(t, ok)
			key.Group.AllowMessagesDispatch = true
			body := `{"model":"public-model","stream":false,"input":"hello"}`
			if protocol != "responses" {
				body = `{"model":"public-model","stream":false,"max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
			}
			c.Request.Body = io.NopCloser(strings.NewReader(body))
			c.Request.ContentLength = int64(len(body))
			c.Request.Header.Set("session_id", "binding-session")
			switch protocol {
			case "responses":
				handler.Responses(c)
			case "chat":
				handler.ChatCompletions(c)
			case "messages":
				handler.Messages(c)
			}
			require.Equal(t, []int64{1, 2}, upstream.ids, "a rejected binding must not retry the same account")
			require.True(t, cache.recorded, "explicit session_binding_invalidated must retain its scoped exclusion")
			require.Equal(t, int64(3131), cache.group)
			require.Equal(t, service.DeriveSessionHashFromSeed("binding-session"), cache.session)
			require.Equal(t, "mapped-model", cache.model)
			require.Equal(t, int64(2), cache.failedAccount)
		})
	}
}

func TestResponsesRouterOwnsTimeoutAndPrefersAnotherAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &timeoutThenSuccessUpstream{}
	h := newOpenAIResponsesFailoverTestHandlerWithAccountCount(t, upstream, &handlerSessionExclusionCache{}, 0, nil, service.PlatformOpenAI, 3, nil)
	for _, attempt := range []string{"1", "2", "3"} {
		c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
		body := []byte(`{"model":"gpt-5.2","stream":true,"store":false,"input":"hello"}`)
		c.Request.RemoteAddr = "127.0.0.1:10001"
		c.Request.Header.Set(firstOutputHeader, strings.Repeat("a", 32)+"."+attempt)
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		c.Request.ContentLength = int64(len(body))
		h.Responses(c)
		require.Equal(t, http.StatusGatewayTimeout, rec.Code)
		require.Equal(t, "first_output_timeout", rec.Header().Get("X-Sub2-Error-Code"))
		require.Equal(t, "true", rec.Header().Get("X-Sub2-Retry-Safe"))
		require.Equal(t, "false", rec.Header().Get("X-Sub2-Semantic-Started"))
		require.Equal(t, "account", rec.Header().Get("X-Sub2-Failure-Scope"))
		require.Empty(t, c.GetHeader(firstOutputHeader))
	}
	require.Equal(t, []int64{1, 2, 3}, upstream.attemptedAccounts())
}

// Use the real Router handoff, account selection, request builder, transport
// hooks and SSE writer. Only the provider transport is a test double.
type promptRecoveryUpstream struct {
	service.HTTPUpstream
	bodies   []string
	accounts []int64
	t        *testing.T
}

func (u *promptRecoveryUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	require.NoError(u.t, err)
	require.EqualValues(u.t, len(body), req.ContentLength)
	u.bodies = append(u.bodies, string(body))
	u.accounts = append(u.accounts, id)
	hooks := httptrace.ContextClientTrace(req.Context())
	require.NotNil(u.t, hooks)
	hooks.GetConn(req.URL.Host)
	hooks.WroteRequest(httptrace.WroteRequestInfo{})
	if len(u.bodies) == 1 {
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(2 * time.Second):
			return nil, fmt.Errorf("missing first output deadline")
		}
	}
	hooks.GotFirstResponseByte()
	stream := `data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":80},"output_tokens":1}}}

`
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)), Request: req}, nil
}

func TestResponsesRouterPromptCacheRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const thread = "018f98b2-3210-7abc-8def-0123456789ab"
	for _, tc := range []struct {
		name, endpoint string
		recoverKey     bool
	}{
		{"agentrouter", "https://agentrouter.org", true},
		{"unrelated", "https://example.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &promptRecoveryUpstream{t: t}
			h := newResponsesTestHandlerForEndpoint(t, tc.endpoint, u, &handlerSessionExclusionCache{}, 0, nil, service.PlatformOpenAI, 2, &compositePoolUsageLogRepo{})
			defer h.gatewayService.CloseOpenAIWSPool()
			body := strings.ReplaceAll(`{"model":"gpt-6.3-astra","stream":true,"store":false,"prompt_cache_key":"THREAD","client_metadata":{"thread_id":"THREAD","session_id":"THREAD"},"reasoning":{"effort":"disabled","context":"all_turns"},"input":[{"role":"user","content":"hello"}]}`, "THREAD", thread)
			for i, stage := range []string{"a.1", "a.2", "b.1"} {
				c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
				c.Request.RemoteAddr = "127.0.0.1:10001"
				c.Request.URL.Path = "/responses"
				c.Request.Header.Set("User-Agent", "Codex Desktop/0.180.0")
				c.Request.Header.Set(firstOutputHeader, strings.Repeat("a", 31)+stage)
				c.Request.Header.Set(firstDeadlineHeader, fmt.Sprint(time.Now().Add(700*time.Millisecond).UnixMilli()))
				if i == 2 {
					body = strings.Replace(body, "hello", "next turn", 1)
				}
				c.Request.Body = io.NopCloser(strings.NewReader(body))
				c.Request.ContentLength = int64(len(body))
				h.Responses(c)
				require.Len(t, u.bodies, i+1, rec.Body.String())
				if i == 0 {
					require.Equal(t, 504, rec.Code, rec.Body.String())
					require.Equal(t, "true", rec.Header().Get("X-Sub2-Retry-Safe"))
				} else {
					require.Equal(t, 200, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), "response.completed")
				}
				require.Equal(t, thread, gjson.Get(u.bodies[i], "client_metadata.thread_id").String())
				require.Equal(t, thread, gjson.Get(u.bodies[i], "client_metadata.session_id").String())
			}
			require.NotEqual(t, u.accounts[0], u.accounts[1])
			key := gjson.Get(u.bodies[1], "prompt_cache_key").String()
			require.Equal(t, thread, gjson.Get(u.bodies[0], "prompt_cache_key").String())
			require.Len(t, key, 36)
			require.Equal(t, tc.recoverKey, key != thread)
			require.JSONEq(t, u.bodies[0], strings.Replace(u.bodies[1], key, thread, 1))
			require.Equal(t, key, gjson.Get(u.bodies[2], "prompt_cache_key").String())
			require.Contains(t, u.bodies[2], "next turn")
		})
	}
}

func TestRouterTimeoutReceiptRequiresUncommittedMovableTimeout(t *testing.T) {
	c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
	first := &firstOutputHint{}
	timeout := &service.UpstreamFailoverError{StatusCode: 504, Reason: service.FirstOutputTimeoutReason}
	first.markRouterTimeout(c, timeout, false, false)
	first.markRouterTimeout(c, timeout, true, true)
	first.markRouterTimeout(c, &service.UpstreamFailoverError{Reason: service.EmptyResponsesCompletedReason}, true, false)
	first.markRouterTimeout(c, &service.UpstreamFailoverError{Reason: service.FirstOutputTimeoutReason, NextAccountAction: service.NextAccountStop}, true, false)
	first.completed = true
	first.markRouterTimeout(c, timeout, true, false)
	first.completed = false
	c.Writer.WriteHeaderNow()
	first.markRouterTimeout(c, timeout, true, false)
	require.Empty(t, rec.Header().Get("X-Sub2-Retry-Safe"))
}

func TestResponsesRouterStopsReplayAfterOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &responseFailAfterVisibleUpstream{}
	usageRepo := &compositePoolUsageLogRepo{}
	h := newOpenAIResponsesFailoverTestHandlerWithAccountCount(t, upstream, nil, 0, nil, service.PlatformOpenAI, 2, usageRepo)
	for _, attempt := range []string{"1", "2"} {
		c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
		body := []byte(`{"model":"gpt-5.2","stream":true,"store":false,"input":"hello"}`)
		c.Request.RemoteAddr = "127.0.0.1:10001"
		c.Request.Header.Set(firstOutputHeader, strings.Repeat("d", 32)+"."+attempt)
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		c.Request.ContentLength = int64(len(body))
		h.Responses(c)
		if attempt == "1" {
			require.Equal(t, 1, strings.Count(rec.Body.String(), "already visible"))
			require.Contains(t, rec.Body.String(), "response.failed")
		} else {
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "prior_attempt_active")
			require.Equal(t, "false", rec.Header().Get("X-Sub2-Retry-Safe"))
		}
	}
	require.Equal(t, 1, upstream.calls)
	require.Len(t, usageRepo.snapshot(), 1)
}

func TestResponsesFirstOutputWaitsForLocalCleanup(t *testing.T) {
	var hints firstOutputHints
	key := firstOutputRoute{key: 1, body: "one"}
	first := hints.remember(key, &service.Account{ID: 9})
	_, reason := hints.take(context.Background(), key)
	require.Equal(t, "active", reason, "a live first attempt must veto concurrent replay")
	close(first.done)
	_, reason = hints.take(context.Background(), key)
	require.Empty(t, reason)
	_, reason = hints.take(context.Background(), key)
	require.Equal(t, "claimed", reason)
}

func TestResponsesActiveDrainOutlivesHintTTL(t *testing.T) {
	var hints firstOutputHints
	route := firstOutputRoute{key: 1, body: "same", stage: '1'}
	first := hints.remember(route, &service.Account{ID: 9})
	first.expires = time.Now().Add(-time.Second)
	route.stage = '2'
	require.False(t, first.expired(time.Now()))
	_, reason := hints.take(context.Background(), route)
	require.Equal(t, "active", reason)
	close(first.done)
	require.True(t, first.expired(time.Now()))
}

func TestResponsesFirstOutputHintIsolationAndSafety(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	r.Header.Set(firstOutputHeader, strings.Repeat("b", 32)+".2")
	r.Header.Set(firstDeadlineHeader, fmt.Sprint(time.Now().Add(time.Second).UnixMilli()))
	hint, second, deadline := takeFirstOutputRoute(r, 1)
	require.True(t, deadline.IsZero())
	require.Empty(t, r.Header.Get(firstDeadlineHeader))
	require.False(t, second)
	require.Zero(t, hint.key)
	require.Empty(t, r.Header.Get(firstOutputHeader))
	for _, body := range []string{`{}`, `{"store":false`, `{"store":true}`, `{"store":false,"store":false}`, `{"store":false,"background":true}`, `{"store":false,"previous_response_id":"r"}`, `{"store":false,"tools":[{"type":"web_search"}]}`, `{"store":false,"input":[{"type":"item_reference"}]}`, `{"store":false,"input":[{"type":"compaction_trigger"}]}`, `{"store":false,"input":[{"type":"additional_tools","tools":[{"type":"computer_use"}]}]}`} {
		require.False(t, firstOutputCanMove(r, []byte(body)), body)
	}
	require.True(t, firstOutputCanMove(r, []byte(`{"store":false,"tools":[{"type":"function","name":"local"}]}`)))
	r.Header.Set("X-Codex-Turn-State", "state")
	require.False(t, firstOutputCanMove(r, []byte(`{"store":false}`)))
}

type meteredEmptyUpstream struct {
	service.HTTPUpstream
	accounts []int64
}

func (u *meteredEmptyUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.accounts = append(u.accounts, accountID)
	prefix := ""
	if len(u.accounts) > 1 {
		prefix = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"recovered\"}\n\n"
	}
	stream := prefix + fmt.Sprintf("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_%d\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":100,\"output_tokens\":40}}}\n\n", accountID)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {fmt.Sprintf("req_%d", accountID)}}, Body: io.NopCloser(strings.NewReader(stream)), Request: req}, nil
}
func TestResponsesMeteredEmptyNeedsBothReceipts(t *testing.T) {
	usage := &compositePoolUsageLogRepo{}
	up := &meteredEmptyUpstream{}
	h := newOpenAIResponsesFailoverTestHandlerWithAccountCount(t, up, &handlerSessionExclusionCache{}, 0, nil, service.PlatformOpenAI, 3, usage)
	for _, tc := range []struct {
		stage  string
		status int
	}{{"e", 400}, {"1", 200}, {"2", 400}, {"e", 200}, {"e", 400}, {"3", 400}} {
		c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
		body := `{"model":"gpt-5.2","store":false,"stream":true,"input":"hello"}`
		c.Request.RemoteAddr = "127.0.0.1:10001"
		c.Request.Header.Set(firstOutputHeader, strings.Repeat("a", 32)+"."+tc.stage)
		c.Request.Body = io.NopCloser(strings.NewReader(body))
		c.Request.ContentLength = int64(len(body))
		h.Responses(c)
		require.Equal(t, tc.status, rec.Code, rec.Body.String())
		require.Empty(t, c.GetHeader(firstOutputHeader))
		if tc.status == 200 {
			require.Contains(t, rec.Body.String(), "response.completed")
		}
		if tc.stage == "e" && tc.status == 200 {
			require.Contains(t, rec.Body.String(), "recovered")
		}
	}
	require.Equal(t, []int64{1, 2}, up.accounts)
	require.Len(t, usage.snapshot(), 2)
}

func TestResponsesRouterDeadlineScope(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		offset                      time.Duration
		duplicate, forwarded, valid bool
	}{
		{"local", time.Second, false, false, true},
		{"expired", -time.Second, false, false, false},
		{"out-of-range", time.Minute, false, false, false},
		{"duplicate", time.Second, true, false, false},
		{"forwarded", time.Second, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			r.RemoteAddr = "127.0.0.1:20001"
			r.Header.Set(firstOutputHeader, strings.Repeat("a", 32)+".1")
			ms := time.Now().Add(tc.offset).UnixMilli()
			r.Header.Set(firstDeadlineHeader, fmt.Sprint(ms))
			if tc.duplicate {
				r.Header.Add(firstDeadlineHeader, fmt.Sprint(ms))
			}
			if tc.forwarded {
				r.Header.Set("X-Forwarded-For", "192.0.2.1")
			}
			r.Header.Set(eventGraceHeader, "3000")
			r.Header.Set(admissionReceiptHeader, "1")
			route, _, end := takeFirstOutputRoute(r, 99)
			require.Empty(t, r.Header.Values(admissionReceiptHeader))
			require.Equal(t, tc.valid, route.receipt)
			require.Empty(t, r.Header.Get(eventGraceHeader))
			require.Equal(t, tc.valid, route.grace == 3*time.Second)
			require.Equal(t, tc.valid, !end.IsZero())
			if tc.valid {
				require.Equal(t, ms, end.UnixMilli())
			}
			require.Equal(t, !tc.forwarded, route.key == 99)
			require.Empty(t, r.Header.Get(firstDeadlineHeader))
			require.Empty(t, r.Header.Get(firstOutputHeader))
		})
	}
}

func TestResponsesEventGraceScope(t *testing.T) {
	for _, values := range [][]string{nil, {"1", "1"}, {"3001"}, {"0"}, {"-1"}, {"3s"}} {
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		r.RemoteAddr = "127.0.0.1:20001"
		r.Header.Set(firstOutputHeader, strings.Repeat("a", 32)+".1")
		r.Header.Set(firstDeadlineHeader, fmt.Sprint(time.Now().Add(time.Second).UnixMilli()))
		for _, v := range values {
			r.Header.Add(eventGraceHeader, v)
		}
		route, _, end := takeFirstOutputRoute(r, 99)
		require.Zero(t, route.grace)
		require.False(t, end.IsZero())
		require.Empty(t, r.Header.Values(eventGraceHeader))
	}
}

type routerPrefixUpstream struct {
	service.HTTPUpstream
	prefix string
	calls  int
	leaked bool
}

func (u *routerPrefixUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.calls++
	u.leaked = u.leaked || req.Header.Get(firstOutputHeader) != "" || req.Header.Get(firstDeadlineHeader) != "" || req.Header.Get(eventGraceHeader) != ""
	if u.calls == 1 && u.prefix == "" {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	reader, writer := io.Pipe()
	prefix := u.prefix
	first := u.calls == 1
	go func() {
		defer func() { _ = writer.Close() }()
		if first {
			_, _ = io.WriteString(writer, prefix)
			select {
			case <-req.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		_, _ = io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"recovered\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
	}()
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader, Request: req}, nil
}

func TestResponsesRouterDeadlineHandoff(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, prefix string
		blocked      bool
	}{
		{"headers", "", false},
		{"quiet", "event: keepalive\ndata: {\"type\":\"keepalive\"}\n\ndata: {\"type\":\"response.created\",\"response\":{\"output\":[]}}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\" \"}\n\n", false},
		{"empty-heartbeat", "event: keepalive\ndata: \n\n: idle\n\n", false},
		{"partial-line", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"half", true},
		{"missing-separator", "data: {\"type\":\"response.reasoning_encrypted_content.delta\",\"delta\":\"opaque\"}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &routerPrefixUpstream{prefix: tc.prefix}
			h := newOpenAIResponsesFailoverTestHandlerWithAccountCount(t, upstream, &handlerSessionExclusionCache{}, 0, nil, service.PlatformOpenAI, 2, &compositePoolUsageLogRepo{})
			for _, stage := range []string{"1", "2"} {
				c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
				const body = `{"model":"gpt-5.2","stream":true,"store":false,"input":"hello"}`
				c.Request.RemoteAddr = "127.0.0.1:20002"
				c.Request.Header.Set(firstOutputHeader, strings.Repeat("e", 32)+"."+stage)
				started := time.Now()
				c.Request.Header.Set(firstDeadlineHeader, fmt.Sprint(started.Add(400*time.Millisecond).UnixMilli()))
				if !tc.blocked && stage == "1" {
					c.Request.Header.Set(eventGraceHeader, "3000")
				}
				c.Request.Body = io.NopCloser(strings.NewReader(body))
				c.Request.ContentLength = int64(len(body))
				h.Responses(c)
				require.False(t, upstream.leaked)
				require.Empty(t, c.GetHeader(firstDeadlineHeader))
				if stage == "1" {
					require.Less(t, time.Since(started), 850*time.Millisecond, "must use the shared clock, not the one-second native timer")
					require.Equal(t, 1, upstream.calls)
					if tc.blocked {
						require.Equal(t, 400, rec.Code, rec.Body.String())
						require.Contains(t, rec.Body.String(), "incomplete_upstream_event")
						require.Equal(t, "false", rec.Header().Get("X-Should-Retry"))
					} else {
						require.Equal(t, 504, rec.Code, rec.Body.String())
						require.Equal(t, "true", rec.Header().Get("X-Sub2-Retry-Safe"))
						require.Equal(t, "false", rec.Header().Get("X-Sub2-Semantic-Started"))
						require.Equal(t, "first_output_timeout", rec.Header().Get("X-Sub2-Error-Code"))
					}
				} else if tc.blocked {
					require.Equal(t, 400, rec.Code)
					require.Contains(t, rec.Body.String(), "prior_attempt_active")
					require.Equal(t, 1, upstream.calls)
				} else {
					require.Equal(t, 2, upstream.calls)
					require.Equal(t, 200, rec.Code)
					require.Contains(t, rec.Body.String(), "recovered")
					require.Equal(t, 1, strings.Count(rec.Body.String(), "response.completed"))
				}
			}
		})
	}
}

func TestResponsesRouterEventHandoffVeto(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &routerPrefixUpstream{prefix: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"unconfirmed"}
	h := newOpenAIResponsesFailoverTestHandlerWithAccountCount(t, upstream, &handlerSessionExclusionCache{}, 0, nil, service.PlatformOpenAI, 2, &compositePoolUsageLogRepo{})
	for _, stage := range []string{"1", "2"} {
		c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())
		const body = `{"model":"gpt-5.2","stream":true,"store":false,"input":"hello"}`
		c.Request.RemoteAddr = "127.0.0.1:20002"
		c.Request.Header.Set(firstOutputHeader, strings.Repeat("b", 32)+"."+stage)
		c.Request.Header.Set(firstDeadlineHeader, fmt.Sprint(time.Now().Add(400*time.Millisecond).UnixMilli()))
		if stage == "1" {
			c.Request.Header.Set(eventGraceHeader, "220")
		}
		c.Request.Body = io.NopCloser(strings.NewReader(body))
		c.Request.ContentLength = int64(len(body))
		h.Responses(c)
		require.False(t, upstream.leaked)
		require.Equal(t, 1, upstream.calls)
		if stage == "1" {
			require.Equal(t, 200, rec.Code)
			require.Equal(t, "partial_line", rec.Result().Header.Get("X-Sub2-Event-Pending"))
			require.Equal(t, "false", rec.Result().Header.Get("X-Sub2-Retry-Safe"))
			require.Empty(t, rec.Body.String())
		} else {
			require.Equal(t, 400, rec.Code)
			require.Contains(t, rec.Body.String(), "prior_attempt_active")
		}
	}
}
