package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type sessionExclusionCacheStub struct {
	*schedulerTestGatewayCache
	records      map[string][]int64
	reads        int
	recordCtx    context.Context
	recordCtxErr error
	err          error
}

func (c *sessionExclusionCacheStub) RecordOpenAISessionAccountExclusion(ctx context.Context, group int64, session, model string, id int64, ttl time.Duration) error {
	c.recordCtx = ctx
	c.recordCtxErr = ctx.Err()
	if err := c.recordCtxErr; err != nil {
		return err
	}
	if c.records == nil {
		c.records = make(map[string][]int64)
	}
	key := fmt.Sprintf("%d/%s/%s", group, session, model)
	c.records[key] = append(c.records[key], id)
	return c.err
}

func (c *sessionExclusionCacheStub) GetOpenAISessionAccountExclusions(_ context.Context, group int64, session, model string) ([]int64, error) {
	c.reads++
	return c.records[fmt.Sprintf("%d/%s/%s", group, session, model)], c.err
}

func TestSessionBindingExclusionsAreScopedAndFailOpen(t *testing.T) {
	cache := &sessionExclusionCacheStub{schedulerTestGatewayCache: &schedulerTestGatewayCache{}}
	group := int64(11)
	require.NoError(t, cache.RecordOpenAISessionAccountExclusion(context.Background(), group, "session", "model", 2290, time.Minute))
	svc := &OpenAIGatewayService{cache: cache}
	existing := map[int64]struct{}{7: {}}
	merged := svc.withOpenAISessionAccountExclusions(context.Background(), &group, "session", "model", existing)
	require.Contains(t, merged, int64(2290))
	require.Contains(t, merged, int64(7))
	require.NotContains(t, existing, int64(2290))
	require.Empty(t, svc.withOpenAISessionAccountExclusions(context.Background(), &group, "other-session", "model", nil))
	require.Empty(t, svc.withOpenAISessionAccountExclusions(context.Background(), &group, "session", "other-model", nil))
	otherGroup := int64(12)
	require.Empty(t, svc.withOpenAISessionAccountExclusions(context.Background(), &otherGroup, "session", "model", nil))

	cache.err = errors.New("redis unavailable")
	require.Equal(t, existing, svc.withOpenAISessionAccountExclusions(context.Background(), &group, "session", "model", existing))
}

func TestSessionBindingExclusionSelectsReplacementInBothSchedulers(t *testing.T) {
	for _, advanced := range []bool{false, true} {
		t.Run(fmt.Sprintf("advanced=%t", advanced), func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			group := int64(11)
			accounts := []Account{
				{ID: 2290, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, GroupIDs: []int64{group}},
				{ID: 2265, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, GroupIDs: []int64{group}, Priority: 10},
			}
			cache := &sessionExclusionCacheStub{schedulerTestGatewayCache: &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:session": 2290}}}
			svc := &OpenAIGatewayService{accountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts}, cache: cache, cfg: &config.Config{}, concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{})}
			if advanced {
				svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
			}
			require.NoError(t, cache.RecordOpenAISessionAccountExclusion(context.Background(), group, "session", "gpt-6-astra", accounts[0].ID, time.Minute))
			selection, _, err := svc.SelectAccountWithScheduler(context.Background(), &group, "", "session", "gpt-6-astra", nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, int64(2265), selection.Account.ID)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			// A delayed failure of the old attempt never deletes a newer binding.
			cache.sessionBindings["openai:session"] = 2265
			require.NoError(t, cache.RecordOpenAISessionAccountExclusion(context.Background(), group, "session", "gpt-6-astra", accounts[0].ID, time.Minute))
			require.Equal(t, int64(2265), cache.sessionBindings["openai:session"])
			// Relax the soft retry preference without dropping the session conflict.
			before := cache.reads
			ctx := WithOpenAIAccountPreference(context.Background(), OpenAIAccountHint(&accounts[1]))
			selection, _, err = svc.SelectAccountWithScheduler(ctx, &group, "", "session", "gpt-6-astra", nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, int64(2265), selection.Account.ID)
			require.Equal(t, before+1, cache.reads)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			// All candidates excluded returns capacity exhaustion, never the stale sticky.
			require.NoError(t, cache.RecordOpenAISessionAccountExclusion(context.Background(), group, "session", "gpt-6-astra", accounts[1].ID, time.Minute))
			selection, _, err = svc.SelectAccountWithScheduler(context.Background(), &group, "", "session", "gpt-6-astra", nil, OpenAIUpstreamTransportAny, false)
			require.Error(t, err)
			require.ErrorIs(t, err, ErrNoAvailableAccounts)
			require.ErrorIs(t, err, ErrOpenAISessionExclusionCapacity)
			require.Nil(t, selection)
		})
	}
}
