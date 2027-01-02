package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type transientCooldownAccountRepo struct {
	AccountRepository
}

func (transientCooldownAccountRepo) SetOverloaded(context.Context, int64, time.Time) error {
	return nil
}

func TestHandleOpenAITransientError_BlocksOnlyRequestedModel(t *testing.T) {
	svc := &OpenAIGatewayService{}
	svc.rateLimitService = NewRateLimitService(transientCooldownAccountRepo{}, nil, &config.Config{}, nil, nil)
	account := &Account{
		ID:       5105,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
	}

	firstShouldDisable := svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusBadGateway, http.Header{}, []byte(`{"error":{"message":"Upstream request failed","type":"upstream_error"}}`), "gpt-5.5")
	secondShouldDisable := svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusBadGateway, http.Header{}, []byte(`{"error":{"message":"Upstream request failed","type":"upstream_error"}}`), "gpt-5.5")

	require.False(t, firstShouldDisable)
	require.False(t, secondShouldDisable)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
	require.True(t, svc.isOpenAIAccountModelRuntimeBlocked(account, "gpt-5.5"))
	require.False(t, svc.isOpenAIAccountModelRuntimeBlocked(account, "gpt-5.6-terra"))
}

func TestHandleOpenAITransientError_TransientStatusesUseModelScope(t *testing.T) {
	for _, statusCode := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 520, 521, 522, 523, 524} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			svc := &OpenAIGatewayService{}
			svc.rateLimitService = NewRateLimitService(transientCooldownAccountRepo{}, nil, &config.Config{}, nil, nil)
			account := &Account{
				ID:       int64(5100 + statusCode),
				Platform: PlatformOpenAI,
				Type:     AccountTypeAPIKey,
			}

			firstShouldDisable := svc.handleOpenAIAccountUpstreamError(context.Background(), account, statusCode, http.Header{}, []byte(`{"error":{"message":"temporary upstream failure"}}`), "gpt-5.5")
			secondShouldDisable := svc.handleOpenAIAccountUpstreamError(context.Background(), account, statusCode, http.Header{}, []byte(`{"error":{"message":"temporary upstream failure"}}`), "gpt-5.5")

			require.False(t, firstShouldDisable)
			require.False(t, secondShouldDisable)
			require.False(t, svc.isOpenAIAccountRuntimeBlocked(account), "status %d must not block the whole account", statusCode)
			require.True(t, svc.isOpenAIAccountModelRuntimeBlocked(account, "gpt-5.5"), "status %d should block the failing model", statusCode)
		})
	}
}

func TestHandleOpenAITransientError_529RemainsOverloadOnly(t *testing.T) {
	require.False(t, shouldCooldownOpenAITransientUpstreamError(529, []byte(`{"error":{"message":"overloaded"}}`)))
}

func TestHandleOpenAITransientError_CanonicalModelIsNotMappedTwice(t *testing.T) {
	svc := &OpenAIGatewayService{}
	svc.rateLimitService = NewRateLimitService(transientCooldownAccountRepo{}, nil, &config.Config{}, nil, nil)
	account := &Account{
		ID:       5107,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"model_mapping": map[string]any{
				"public-alias": "upstream-a",
				"upstream-a":   "upstream-b",
			},
		},
	}
	canonicalModel := account.GetMappedModel("public-alias")
	require.Equal(t, "upstream-a", canonicalModel)

	for range 2 {
		svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusBadGateway, http.Header{}, []byte(`{"error":{"message":"temporary upstream failure"}}`), canonicalModel)
	}

	require.True(t, svc.isOpenAIAccountModelRuntimeBlocked(account, "public-alias"))
	svc.ReportOpenAIAccountScheduleResult(account, canonicalModel, true, nil)
	require.False(t, svc.isOpenAIAccountModelRuntimeBlocked(account, "public-alias"))
}

func TestHandleOpenAITransientError_DoesNotBlockParameter400(t *testing.T) {
	svc := &OpenAIGatewayService{}
	svc.rateLimitService = NewRateLimitService(transientCooldownAccountRepo{}, nil, &config.Config{}, nil, nil)
	account := &Account{
		ID:       5103,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
	}

	shouldDisable := svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusBadRequest, http.Header{}, []byte(`{"error":{"message":"Invalid type for input[0].arguments"}}`), "gpt-5.5")

	require.False(t, shouldDisable)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
	require.False(t, svc.isOpenAIAccountModelRuntimeBlocked(account, "gpt-5.5"))
}

func TestHandleOpenAITransientError_HardDisableStillBlocksWholeAccount(t *testing.T) {
	svc := &OpenAIGatewayService{}
	account := &Account{ID: 5106, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}

	svc.BlockAccountScheduling(account, time.Now().Add(time.Minute), "upstream_disable")

	require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))
	require.False(t, svc.isOpenAIAccountRequestRuntimeBlocked(account, "gpt-5.5"))
	require.False(t, svc.isOpenAIAccountRequestRuntimeBlocked(account, "gpt-5.6-sol"))
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
}

func TestOpenAIModelTransientProviderHints(t *testing.T) {
	for _, tc := range []struct {
		header http.Header
		body   string
	}{
		{http.Header{"Retry-After": {"60"}}, "{}"},
		{http.Header{"Retry-After-Ms": {"60000"}}, "{}"},
		{nil, `{"error":{"headers":{"retry-after":"60"}}}`},
		{nil, `{"response":{"error":{"headers":{"retry-after-ms":"60000"}}}}`},
	} {
		svc := &OpenAIGatewayService{rateLimitService: NewRateLimitService(transientCooldownAccountRepo{}, nil, &config.Config{}, nil, nil)}
		a := &Account{ID: 5, Type: AccountTypeAPIKey, Platform: PlatformOpenAI}
		svc.handleOpenAIAccountUpstreamError(context.Background(), a, 503, tc.header, []byte(tc.body), "gpt-6.1-sol")
		require.Greater(t, svc.openAIAccountModelTransientRemainingByKey(a.ID, "gpt-6.1-sol", time.Now()), 55*time.Second)
		require.False(t, svc.isOpenAIAccountModelRuntimeBlocked(a, "other"))
	}
}

func TestOpenAIModelTransientFallbackSelection(t *testing.T) {
	for _, mode := range []string{"legacy", "batch", "advanced"} {
		t.Run(mode, func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
			ctx := context.Background()
			const model = "gpt-6.1-sol"
			group := int64(11)
			a := Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 2, GroupIDs: []int64{group}, Credentials: map[string]any{"base_url": "https://a.invalid/v1"}}
			b := a
			b.ID, b.Priority = 2, 10
			repo := &endpointCountingRepo{schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{a, b}}}
			cache := &sessionExclusionCacheStub{schedulerTestGatewayCache: &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:session": a.ID}}}
			var releases []int64
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, cache: cache, concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{releasedIDs: &releases})}
			svc.cfg.Gateway.Scheduling.LoadBatchEnabled = mode == "batch"
			if mode == "advanced" {
				svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
			}
			state := svc.getOpenAIAccountModelTransientState()
			cool := func(id int64) {
				for range 3 {
					state.recordUpstreamFailure(id, model, time.Now(), true, 0)
				}
			}
			selectAccount := func(ctx context.Context, exclusions map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
				return svc.SelectAccountWithSchedulerForCapability(WithOpenAITransientFallback(ctx, true), &group, "", "session", model, exclusions, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, true)
			}
			cool(a.ID)
			selection, _, err := selectAccount(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, b.ID, selection.Account.ID, "healthy account wins despite priority and sticky binding")
			require.False(t, selection.TransientFallback)
			selection.ReleaseFunc()

			cool(b.ID)
			// Two failures at the same endpoint also trip the independent endpoint preference.
			for _, acc := range []*Account{&a, &b} {
				svc.ObserveOpenAIEndpointOutage(acc, &UpstreamFailoverError{StatusCode: 503})
			}
			reject := func(c context.Context, exclusions map[int64]struct{}) {
				t.Helper()
				selection, _, err := selectAccount(c, exclusions)
				require.ErrorIs(t, err, ErrNoAvailableAccounts)
				require.Nil(t, selection)
			}
			reject(ctx, map[int64]struct{}{a.ID: {}})
			reject(WithRouterSlotDeadline(ctx, time.Now().Add(time.Minute), true), nil)
			require.NoError(t, cache.RecordOpenAISessionAccountExclusion(ctx, group, "session", model, b.ID, time.Minute))
			before := repo.reads
			selection, _, err = selectAccount(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, before+1, repo.reads)
			require.True(t, selection.TransientFallback)
			require.Equal(t, a.ID, selection.Account.ID)
			require.True(t, selection.Acquired)
			reject(ctx, nil)
			before = len(releases)
			selection.ReleaseFunc()
			selection.ReleaseFunc()
			require.Len(t, releases, before+1)
			svc.ReportOpenAIAccountScheduleResult(&a, model, true, nil)
			require.False(t, svc.isOpenAIAccountModelRuntimeBlocked(&a, model))
			require.True(t, svc.isOpenAIAccountModelRuntimeBlocked(&b, model))
			require.Equal(t, 0, repo.accounts[0].Priority)
			require.Equal(t, 10, repo.accounts[1].Priority)
		})
	}
}

func TestOpenAIModelTransientSinglePoolAccount(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	ctx := context.Background()
	group := int64(11)
	const model = "gpt-6.1-sol"
	a := Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
		Schedulable: true, Concurrency: 2, GroupIDs: []int64{group}, Credentials: map[string]any{
			"pool_mode": true, "pool_mode_retry_status_codes": []any{float64(429)},
			"model_mapping": map[string]any{"alias": model},
		}}
	repo := &endpointCountingRepo{schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{a}}}
	slots := map[int64]bool{a.ID: false}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, cache: &schedulerTestGatewayCache{},
		rateLimitService:   NewRateLimitService(transientCooldownAccountRepo{}, nil, &config.Config{}, nil, nil),
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: slots})}
	for range 3 {
		require.False(t, svc.handleOpenAIAccountUpstreamError(ctx, &a, 503, nil,
			[]byte(`{"error":{"code":"gpt_cache_tpm_unavailable","message":"upstream unavailable"}}`), model))
	}
	diagnose := func() int {
		d := svc.DiagnoseModelAvailabilityForPlatform(ctx, &group, "alias", PlatformOpenAI)
		require.True(t, d.HasModelSupport)
		return d.RetryAfterSeconds
	}
	selectAccount := func(c context.Context) (*AccountSelectionResult, error) {
		selection, _, err := svc.SelectAccountWithScheduler(c, &group, "", "", "alias", nil, OpenAIUpstreamTransportAny, false)
		return selection, err
	}
	reject := func(c context.Context) {
		t.Helper()
		selection, err := selectAccount(c)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
		require.Nil(t, selection)
	}
	fresh := WithOpenAITransientFallback(ctx, true)
	require.True(t, svc.isOpenAIAccountRequestRuntimeBlocked(&a, "alias"))
	require.Zero(t, diagnose(), "the local 45s preference is not a provider wait")
	reject(ctx)
	reject(WithOpenAITransientFallback(ctx, false))
	reject(WithRouterSlotDeadline(fresh, time.Now().Add(-time.Second), false))
	reject(fresh) // busy probes never queue
	slots[a.ID] = true
	until := time.Now().Add(time.Minute)
	repo.accounts[0].RateLimitResetAt = &until
	reject(fresh)
	repo.accounts[0].RateLimitResetAt = nil
	repo.accounts[0].TempUnschedulableUntil = &until
	reject(fresh)
	repo.accounts[0].TempUnschedulableUntil = nil
	repo.accounts[0].Schedulable = false
	reject(fresh)
	repo.accounts[0].Schedulable = true
	before := repo.reads
	selection, err := selectAccount(fresh)
	require.NoError(t, err)
	require.True(t, selection.Acquired && selection.TransientFallback)
	require.Equal(t, a.ID, selection.Account.ID)
	require.Equal(t, before+1, repo.reads)
	require.Equal(t, 1, diagnose())
	reject(fresh)
	selection.ReleaseFunc()
	svc.ReportOpenAIAccountScheduleResult(&a, model, true, nil)
	require.Zero(t, diagnose())
	selection, err = selectAccount(ctx)
	require.NoError(t, err)
	require.False(t, selection.TransientFallback)
	selection.ReleaseFunc()
}

func TestOpenAIModelTransientBusyFirstChoice(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	ctx := WithOpenAITransientFallback(context.Background(), true)
	group := int64(11)
	a := Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 2, GroupIDs: []int64{group}}
	b := a
	b.ID, b.Priority = 2, 10
	cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
	repo := &endpointCountingRepo{schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{a, b}}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, cache: cache,
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: map[int64]bool{a.ID: false}})}
	for _, id := range []int64{a.ID, b.ID} {
		for range 2 {
			svc.getOpenAIAccountModelTransientState().recordUpstreamFailure(id, "gpt-6.1-sol", time.Now(), true, 0)
		}
	}
	selection, _, err := svc.SelectAccountWithScheduler(ctx, &group, "", "session", "gpt-6.1-sol", nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.Equal(t, b.ID, selection.Account.ID)
	require.True(t, selection.TransientFallback)
	require.Empty(t, cache.sessionBindings, "bind only after admission")
	require.Equal(t, 1, repo.reads)
	selection.ReleaseFunc()
	require.False(t, canProbeOpenAIModel(ctx, PlatformOpenAI, "resp_prev", nil, false, OpenAIUpstreamTransportAny, "", ""))
	require.False(t, canProbeOpenAIModel(ctx, PlatformOpenAI, "", nil, true, OpenAIUpstreamTransportAny, "", ""))
	require.False(t, canProbeOpenAIModel(ctx, PlatformOpenAI, "", nil, false, OpenAIUpstreamTransportResponsesWebsocketV2Ingress, "", ""))
	require.False(t, canProbeOpenAIModel(ctx, PlatformOpenAI, "", nil, false, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, ""))
}
