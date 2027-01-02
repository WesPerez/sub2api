package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type endpointCountingRepo struct {
	schedulerTestOpenAIAccountRepo
	reads int
}

func (r *endpointCountingRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, group int64, platform string) ([]Account, error) {
	r.reads++
	return r.schedulerTestOpenAIAccountRepo.ListSchedulableByGroupIDAndPlatform(ctx, group, platform)
}

func TestOpenAIEndpointPreferenceBothSchedulers(t *testing.T) {
	for _, advanced := range []bool{false, true} {
		t.Run(fmt.Sprint(advanced), func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			group := int64(11)
			accounts := []Account{}
			for id := int64(1); id <= 15; id++ {
				accounts = append(accounts, Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, GroupIDs: []int64{group}, Credentials: map[string]any{"base_url": "https://first.invalid/v1"}})
			}
			other := accounts[0]
			other.ID = 20
			other.Priority = 10
			other.Credentials = map[string]any{"base_url": "https://second.invalid/v1"}
			accounts = append(accounts, other)
			repo := &endpointCountingRepo{schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts}}
			svc := &OpenAIGatewayService{accountRepo: repo, cache: &schedulerTestGatewayCache{}, cfg: &config.Config{}, concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{})}
			if advanced {
				svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
			}
			failure := &UpstreamFailoverError{StatusCode: 404, ResponseBody: []byte(`{"error":{"message":"Model \"gpt-6.2-sol\" is not supported by any configured account in this group"}}`)}
			ctx := WithOpenAIModelRejectedEndpoint(context.Background(), &accounts[0], failure)
			selected, _, err := svc.SelectAccountWithScheduler(ctx, &group, "", "", "gpt-6.2-sol", map[int64]struct{}{1: {}}, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, int64(20), selected.Account.ID)
			require.Equal(t, 1, repo.reads)
			if selected.ReleaseFunc != nil {
				selected.ReleaseFunc()
			}
			// The other endpoint is exhausted, so another credential at the first
			// endpoint remains eligible rather than being permanently blacklisted.
			selected, _, err = svc.SelectAccountWithScheduler(ctx, &group, "", "", "gpt-6.2-sol", map[int64]struct{}{1: {}, 20: {}}, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Less(t, selected.Account.ID, int64(20))
			require.Equal(t, 2, repo.reads, "fallback must reuse this selection’s candidate list")
			require.NotEqual(t, int64(1), selected.Account.ID)
			if selected.ReleaseFunc != nil {
				selected.ReleaseFunc()
			}
		})
	}
}

func TestOpenAIEndpointPreferenceClassification(t *testing.T) {
	for _, row := range []struct {
		status int
		body   string
		want   bool
	}{
		{404, `{"error":{"message":"Model \"gpt-6.2-sol\" is not supported by any configured account in this group"}}`, true},
		{400, `{"error":{"code":"model_not_found","param":"model"}}`, true},
		{404, `{"error":{"message":"route not found"}}`, false},
		{404, `{"error":{"type":"invalid_request_error","message":"The model missing does not exist"}}`, true},
		{404, `{"error":{"code":"invalid_request_error","message":"Model not found: x"}}`, true},
		{404, `{"error":{"code":"invalid_request_error","param":"tools","message":"Model not found: x"}}`, false},
		{400, `{"error":{"code":"model_not_supported","param":"model"}}`, true},
		{404, `{"error":{"code":"unsupported_model_parameter","param":"temperature"}}`, false},
		{404, `{"error":{"code":"model_not_found","param":"tools"}}`, false},
		{404, `{"response":{"error":{"code":"route_not_found"}},"message":"Model not found: x"}`, false},
		{400, `{"error":{"message":"model output is not supported"}}`, false},
		{429, `{"error":{"code":"model_not_found"}}`, false},
		{401, `{"error":{"code":"model_not_found"}}`, false},
	} {
		require.Equal(t, row.want, IsOpenAICompatibleModelUnavailable(row.status, []byte(row.body)), row.body)
	}
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://EXAMPLE.invalid:443/a/?secret=ignored#fragment"}}
	require.Equal(t, "https://example.invalid:443/a", openAIResponsesEndpointIdentity(account))
	ctx := WithOpenAIModelRejectedEndpoint(context.Background(), account, &UpstreamFailoverError{StatusCode: 404, ResponseBody: []byte(`{"error":{"code":"model_not_found"}}`)})
	svc := &OpenAIGatewayService{}
	excluded := map[int64]struct{}{1: {}}
	_, preferred := svc.preferUntriedOpenAIEndpoints(ctx, nil, PlatformOpenAI, "bound-response", false, excluded)
	require.Equal(t, excluded, preferred)
}

func TestOpenAIEndpointPreferenceOutageScope(t *testing.T) {
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://local.invalid/v1"}}
	endpoint := openAIResponsesEndpointIdentity(account)
	svc := &OpenAIGatewayService{}
	for _, failure := range []*UpstreamFailoverError{
		{StatusCode: 502, Reason: EmptyResponsesCompletedReason},
		{StatusCode: 502, ResponseBody: openAISilentRefusalErrorBody()},
		{StatusCode: 503, RequestScopedTransient: true},
		{StatusCode: 502, Scope: GatewayFailureScopeRequest},
		{StatusCode: 502, ConnectionResetBeforeOutput: true},
		{StatusCode: 503, Stage: GatewayFailureStageAccountAuth},
	} {
		require.False(t, svc.ObserveOpenAIEndpointOutage(account, failure))
		require.Empty(t, svc.getOpenAIEndpointOutageCircuit().entries)
	}
	ctx := WithOpenAIModelRejectedEndpoint(context.Background(), account, &UpstreamFailoverError{StatusCode: 502, Reason: EmptyResponsesCompletedReason})
	require.Contains(t, ctx.Value(openAIRejectedEndpointsKey{}), endpoint)

	now := time.Now()
	circuit := svc.getOpenAIEndpointOutageCircuit()
	require.False(t, circuit.recordFailure(endpoint, account.ID, now))
	require.False(t, circuit.recordFailure(endpoint, account.ID, now))
	require.True(t, circuit.recordFailure(endpoint, account.ID, now))
	require.Contains(t, circuit.degradedEndpoints(now), endpoint)
	require.Empty(t, circuit.degradedEndpoints(now.Add(openAIEndpointOutageCooldown)))
}

func TestOpenAIEndpointPreferenceOutageAvoidanceAndCircuit(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	group := int64(11)
	accounts := []Account{
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 1, GroupIDs: []int64{group}, Credentials: map[string]any{"base_url": "https://outage.invalid/v1"}},
		{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 1, GroupIDs: []int64{group}, Credentials: map[string]any{"base_url": "https://outage.invalid/v1"}},
		{ID: 20, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 10, GroupIDs: []int64{group}, Credentials: map[string]any{"base_url": "https://healthy.invalid/v1"}},
	}
	svc := &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
		cache:              &schedulerTestGatewayCache{},
		cfg:                &config.Config{},
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
	}

	// 1. In-request soft avoidance on 504/503/502 prefers another endpoint immediately.
	ctx := WithOpenAIModelRejectedEndpoint(context.Background(), &accounts[0], &UpstreamFailoverError{StatusCode: 504})
	selected, _, err := svc.SelectAccountWithScheduler(ctx, &group, "", "", "gpt-6.3-astra", map[int64]struct{}{1: {}}, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, int64(20), selected.Account.ID)
	if selected.ReleaseFunc != nil {
		selected.ReleaseFunc()
	}

	// 2. Cross-request circuit trips after 2 distinct accounts fail with 502/503/504.
	require.False(t, svc.ObserveOpenAIEndpointOutage(&accounts[0], &UpstreamFailoverError{StatusCode: 504, Reason: FirstOutputTimeoutReason}))
	require.True(t, svc.ObserveOpenAIEndpointOutage(&accounts[1], &UpstreamFailoverError{StatusCode: 503}))

	// A fresh request with empty context skips the degraded endpoint and picks healthy.invalid.
	selected, _, err = svc.SelectAccountWithScheduler(context.Background(), &group, "", "", "gpt-6.3-astra", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, int64(20), selected.Account.ID)
	if selected.ReleaseFunc != nil {
		selected.ReleaseFunc()
	}

	// 3. Fail-open: when healthy.invalid is excluded, outage.invalid remains usable instead of 503.
	selected, _, err = svc.SelectAccountWithScheduler(context.Background(), &group, "", "", "gpt-6.3-astra", map[int64]struct{}{20: {}}, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Contains(t, []int64{1, 2}, selected.Account.ID)
	if selected.ReleaseFunc != nil {
		selected.ReleaseFunc()
	}

	// 4. Success on the degraded endpoint clears its cooldown immediately.
	svc.ClearOpenAIEndpointOutage(&accounts[0])
	selected, _, err = svc.SelectAccountWithScheduler(context.Background(), &group, "", "", "gpt-6.3-astra", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Contains(t, []int64{1, 2}, selected.Account.ID)
	if selected.ReleaseFunc != nil {
		selected.ReleaseFunc()
	}
}
