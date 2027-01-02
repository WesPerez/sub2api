//go:build unit

package repository

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestSchedulerCacheUpdateLastUsedUsesSideKeyWithoutRewritingPayloads(t *testing.T) {
	ctx := context.Background()
	cache := newSchedulerCacheUnit(t)
	bucket := service.SchedulerBucket{
		GroupID:  9,
		Platform: service.PlatformGrok,
		Mode:     service.SchedulerModeSingle,
	}
	initial := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	account := service.Account{
		ID:          9201,
		Name:        "grok-large-oauth",
		Platform:    service.PlatformGrok,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		LastUsedAt:  &initial,
		Credentials: map[string]any{
			"access_token":  strings.Repeat("a", 4096),
			"refresh_token": strings.Repeat("r", 4096),
		},
		Extra: map[string]any{"large": strings.Repeat("x", 4096)},
	}
	token, err := cache.CaptureBucketWriteToken(ctx, bucket)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(ctx, bucket, token, []service.Account{account}))

	id := strconv.FormatInt(account.ID, 10)
	fullBefore, err := cache.rdb.Get(ctx, schedulerAccountKey(id)).Bytes()
	require.NoError(t, err)
	metaBefore, err := cache.rdb.Get(ctx, schedulerAccountMetaKey(id)).Bytes()
	require.NoError(t, err)

	latest := initial.Add(37 * time.Second)
	require.NoError(t, cache.UpdateLastUsed(ctx, map[int64]time.Time{account.ID: latest}))

	fullAfter, err := cache.rdb.Get(ctx, schedulerAccountKey(id)).Bytes()
	require.NoError(t, err)
	metaAfter, err := cache.rdb.Get(ctx, schedulerAccountMetaKey(id)).Bytes()
	require.NoError(t, err)
	require.Equal(t, fullBefore, fullAfter)
	require.Equal(t, metaBefore, metaAfter)
	require.Equal(t, strconv.FormatInt(latest.UnixMilli(), 10), cache.rdb.Get(ctx, schedulerLastUsedKey(id)).Val())

	cached, err := cache.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.NotNil(t, cached.LastUsedAt)
	require.Equal(t, latest, *cached.LastUsedAt)

	snapshot, hit, err := cache.GetSnapshot(ctx, bucket)
	require.NoError(t, err)
	require.True(t, hit)
	require.Len(t, snapshot, 1)
	require.NotNil(t, snapshot[0].LastUsedAt)
	require.Equal(t, latest, *snapshot[0].LastUsedAt)
}

type capacityAccountRepo struct {
	service.AccountRepository
	rows map[int64]service.Account
}

func (r capacityAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	row := r.rows[id]
	return &row, nil
}

func TestOpenAIFirstOutputSpilloverWithSchedulerLastUsed(t *testing.T) {
	ctx := context.Background()
	cache := newSchedulerCacheUnit(t)
	sticky := NewGatewayCache(cache.rdb)
	slots := NewConcurrencyCache(cache.rdb, 1, 30)
	group := int64(9)
	bucket := service.SchedulerBucket{GroupID: group, Platform: service.PlatformOpenAI, Mode: service.SchedulerModeSingle}
	initial := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	latest := initial.Add(time.Minute)
	a := service.Account{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Credentials: map[string]any{"base_url": "https://example.com", "api_key": "one"},
		UpdatedAt:   initial, Concurrency: 1, GroupIDs: []int64{group}, Status: service.StatusActive, Schedulable: true}
	b := a
	b.ID = 2
	b.Credentials = map[string]any{"base_url": "https://example.com", "api_key": "two"}
	token, err := cache.CaptureBucketWriteToken(ctx, bucket)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(ctx, bucket, token, []service.Account{a, b}))
	require.NoError(t, cache.UpdateLastUsed(ctx, map[int64]time.Time{1: latest, 2: latest}))
	require.NoError(t, sticky.SetSessionAccountID(ctx, group, "openai:session", 1, time.Minute))
	ok, err := slots.AcquireAccountSlot(ctx, 1, 1, "active")
	require.NoError(t, err)
	require.True(t, ok)
	for _, id := range []int64{1, 2} {
		cached, err := cache.GetAccount(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, cached)
		require.Equal(t, initial, cached.UpdatedAt)
		require.Equal(t, &latest, cached.LastUsedAt)
	}
	a.UpdatedAt, b.UpdatedAt = latest, latest
	repo := capacityAccountRepo{rows: map[int64]service.Account{1: a, 2: b}}
	snapshot := service.NewSchedulerSnapshotService(cache, nil, repo, nil, nil)
	gateway := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, sticky, nil, snapshot, service.NewConcurrencyService(slots),
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	selectSlot := func() *service.AccountSelectionResult {
		t.Helper()
		request := service.WithRouterSlotDeadline(ctx, time.Now().Add(5*time.Second), false)
		got, err := gateway.SelectAccountWithLoadAwareness(request, &group, "session", "gpt-4", nil)
		require.NoError(t, err)
		require.NotNil(t, got)
		return got
	}
	first := selectSlot()
	require.NotNil(t, first.WaitPlan)
	require.NotNil(t, first.ReleaseFunc)
	defer first.ReleaseFunc()
	// No handler has incremented Redis waiting yet.
	next := selectSlot()
	require.True(t, next.Acquired && next.RouterCapacitySpillover && next.PreserveStickyBinding())
	require.EqualValues(t, 2, next.Account.ID)
	require.Equal(t, latest, next.Account.UpdatedAt)
	next.ReleaseFunc()
	bound, err := sticky.GetSessionAccountID(ctx, group, "openai:session")
	require.NoError(t, err)
	require.EqualValues(t, 1, bound)

	for _, change := range []func(*service.Account){
		func(row *service.Account) { row.Concurrency++ },
		func(row *service.Account) { factor := 2; row.LoadFactor = &factor },
		func(row *service.Account) {
			row.Credentials = map[string]any{"base_url": "https://example.com", "api_key": "rotated"}
		},
		func(row *service.Account) { row.GroupIDs = nil },
		func(row *service.Account) { row.ProxyID = new(int64) },
		func(row *service.Account) { row.Schedulable = false },
	} {
		stale := b
		change(&stale)
		require.NoError(t, cache.SetAccount(ctx, &stale))
		got := selectSlot()
		require.False(t, got.Acquired)
		require.NotNil(t, got.WaitPlan)
		require.EqualValues(t, 1, got.Account.ID)
		count, err := slots.GetAccountConcurrency(ctx, 2)
		require.NoError(t, err)
		require.Zero(t, count)
	}
}

func TestSchedulerCacheLastUsedSideKeyIsMonotonicAndRequiresAccount(t *testing.T) {
	ctx := context.Background()
	cache := newSchedulerCacheUnit(t)
	account := service.Account{ID: 9202, Platform: service.PlatformGrok, Type: service.AccountTypeOAuth}
	require.NoError(t, cache.SetAccount(ctx, &account))

	newer := time.Now().UTC().Truncate(time.Millisecond)
	older := newer.Add(-time.Minute)
	require.NoError(t, cache.UpdateLastUsed(ctx, map[int64]time.Time{account.ID: newer}))
	require.NoError(t, cache.UpdateLastUsed(ctx, map[int64]time.Time{account.ID: older}))

	id := strconv.FormatInt(account.ID, 10)
	require.Equal(t, strconv.FormatInt(newer.UnixMilli(), 10), cache.rdb.Get(ctx, schedulerLastUsedKey(id)).Val())
	cached, err := cache.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, newer, *cached.LastUsedAt)

	const missingID int64 = 9299
	require.NoError(t, cache.UpdateLastUsed(ctx, map[int64]time.Time{missingID: newer}))
	_, err = cache.rdb.Get(ctx, schedulerLastUsedKey(strconv.FormatInt(missingID, 10))).Result()
	require.ErrorIs(t, err, redis.Nil)

	require.NoError(t, cache.DeleteAccount(ctx, account.ID))
	_, err = cache.rdb.Get(ctx, schedulerLastUsedKey(id)).Result()
	require.ErrorIs(t, err, redis.Nil)
}

func TestSchedulerCacheLastUsedSideKeyFallsBackToNewerEmbeddedValue(t *testing.T) {
	ctx := context.Background()
	cache := newSchedulerCacheUnit(t)
	embedded := time.Now().UTC().Truncate(time.Millisecond)
	account := service.Account{
		ID:         9203,
		Platform:   service.PlatformGrok,
		Type:       service.AccountTypeOAuth,
		LastUsedAt: &embedded,
	}
	require.NoError(t, cache.SetAccount(ctx, &account))

	id := strconv.FormatInt(account.ID, 10)
	require.NoError(t, cache.rdb.Set(ctx, schedulerLastUsedKey(id), embedded.Add(-time.Hour).UnixMilli(), 0).Err())
	cached, err := cache.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, embedded, *cached.LastUsedAt)
}

func TestSchedulerCacheLastUsedSideKeySurvivesStaleAccountAndSnapshotWrites(t *testing.T) {
	ctx := context.Background()
	cache := newSchedulerCacheUnit(t)
	bucket := service.SchedulerBucket{
		GroupID:  10,
		Platform: service.PlatformGrok,
		Mode:     service.SchedulerModeSingle,
	}
	embedded := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)
	latest := embedded.Add(30 * time.Second)
	account := service.Account{
		ID:          9204,
		Platform:    service.PlatformGrok,
		Type:        service.AccountTypeOAuth,
		Schedulable: true,
		LastUsedAt:  &embedded,
	}
	require.NoError(t, cache.SetAccount(ctx, &account))
	require.NoError(t, cache.UpdateLastUsed(ctx, map[int64]time.Time{account.ID: latest}))

	require.NoError(t, cache.SetAccount(ctx, &account))
	token, err := cache.CaptureBucketWriteToken(ctx, bucket)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(ctx, bucket, token, []service.Account{account}))

	id := strconv.FormatInt(account.ID, 10)
	require.Equal(t, strconv.FormatInt(latest.UnixMilli(), 10), cache.rdb.Get(ctx, schedulerLastUsedKey(id)).Val())
	cached, err := cache.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, latest, *cached.LastUsedAt)
	snapshot, hit, err := cache.GetSnapshot(ctx, bucket)
	require.NoError(t, err)
	require.True(t, hit)
	require.Len(t, snapshot, 1)
	require.Equal(t, latest, *snapshot[0].LastUsedAt)
}

func TestSchedulerCacheUpdateLastUsedChunksLargeBatches(t *testing.T) {
	ctx := context.Background()
	cache := newSchedulerCacheUnit(t)
	total := schedulerLastUsedUpdateChunkSize + 1
	accounts := make([]service.Account, 0, total)
	updates := make(map[int64]time.Time, total)
	base := time.Now().UTC().Truncate(time.Millisecond)
	for i := 0; i < total; i++ {
		id := int64(9300 + i)
		accounts = append(accounts, service.Account{ID: id, Platform: service.PlatformGrok})
		updates[id] = base.Add(time.Duration(i) * time.Millisecond)
	}

	written, err := cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	require.Len(t, written, total)
	require.NoError(t, cache.UpdateLastUsed(ctx, updates))

	for id, usedAt := range updates {
		key := schedulerLastUsedKey(strconv.FormatInt(id, 10))
		require.Equal(t, strconv.FormatInt(usedAt.UnixMilli(), 10), cache.rdb.Get(ctx, key).Val())
	}
}
