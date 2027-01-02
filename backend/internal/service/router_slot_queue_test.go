package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type routerSlotTestCache struct {
	ConcurrencyCache
	take     func() bool
	released int
}

func (c *routerSlotTestCache) AcquireAccountSlot(context.Context, int64, int, string) (bool, error) {
	return c.take(), nil
}

func (c *routerSlotTestCache) ReleaseAccountSlot(context.Context, int64, string) error {
	c.released++
	return nil
}

func TestOpenAIFirstOutputRouterSlotFairness(t *testing.T) {
	calls := 0
	cache := &routerSlotTestCache{take: func() bool { calls++; return true }}
	s := NewConcurrencyService(cache)
	ctx := WithRouterSlotDeadline(context.Background(), time.Now().Add(time.Second), false)
	take := func(ctx context.Context, id int64, want bool) func() {
		r, err := s.AcquireAccountSlot(ctx, id, 1)
		require.NoError(t, err)
		require.Equal(t, want, r.Acquired)
		return r.ReleaseFunc
	}
	held := take(ctx, 1, true)
	head, first, leaveFirst := s.JoinRouterSlotQueue(ctx, 1)
	next, second, leaveSecond := s.JoinRouterSlotQueue(ctx, 1)
	take(next, 1, false)
	take(ctx, 1, false)
	require.Equal(t, 1, calls)
	take(ctx, 2, true)()
	held()
	select {
	case <-first:
	default:
		t.Fatal("release missed oldest waiter")
	}
	require.Empty(t, second)
	// A wake does not transfer ownership. Another worker could have won.
	cache.take = func() bool { return false }
	take(head, 1, false)
	cache.take = func() bool { return true }
	take(ctx, 1, false)
	leaveFirst()
	leaveFirst()
	require.Len(t, second, 1)
	release := take(next, 1, true)
	leaveSecond()
	release()
	require.Zero(t, s.routerSlots.size)
	require.Empty(t, s.routerSlots.byAccount)
	take(ctx, 1, true)()
	require.Equal(t, 4, cache.released)
}

func TestOpenAIFirstOutputRouterSlotCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(WithRouterSlotDeadline(context.Background(), time.Now().Add(time.Second), false))
	defer cancel()
	cache := &routerSlotTestCache{take: func() bool { cancel(); return true }}
	s := NewConcurrencyService(cache)
	head, _, leave := s.JoinRouterSlotQueue(ctx, 1)
	r, err := s.AcquireAccountSlot(head, 1, 1)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, r)
	require.Equal(t, 1, cache.released)
	leave()
	require.Empty(t, s.routerSlots.byAccount)
}

func TestOpenAIFirstOutputRouterConcurrentFirstWaiter(t *testing.T) {
	s := NewConcurrencyService(&routerSlotTestCache{take: func() bool { return true }})
	end := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithCancel(WithRouterSlotDeadline(context.Background(), end, false))
	defer cancel()
	winners := make(chan *AccountSelectionResult, 16)
	var wg sync.WaitGroup
	for range cap(winners) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			selection := &AccountSelectionResult{WaitPlan: &AccountWaitPlan{AccountID: 1}}
			if s.routerSlots.reserveFirst(ctx, selection, end) {
				winners <- selection
			}
		}()
	}
	wg.Wait()
	require.Len(t, winners, 1)
	head := <-winners
	request := head.WaitPlan.RouterWaitContext(ctx)
	require.True(t, s.routerSlots.canTry(request, 1))
	require.False(t, s.routerSlots.canTry(ctx, 1))
	second, ready, leaveSecond := s.JoinRouterSlotQueue(ctx, 1)
	defer leaveSecond()
	adopted, _, leave := s.JoinRouterSlotQueue(request, 1)
	require.True(t, s.routerSlots.canTry(adopted, 1))
	require.False(t, s.routerSlots.canTry(second, 1))
	cancel()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("canceled reservation did not wake next waiter")
	}
	leave()
	head.ReleaseFunc()
	require.True(t, s.routerSlots.canTry(second, 1))
	leaveSecond()
	require.Zero(t, s.routerSlots.size)
}

func TestOpenAIFirstOutputRouterSlotBoundAndConcurrentCleanup(t *testing.T) {
	ctx := WithRouterSlotDeadline(context.Background(), time.Now().Add(time.Second), true)
	s := NewConcurrencyService(&routerSlotTestCache{take: func() bool { return true }})
	var wg sync.WaitGroup
	leaves := make([]func(), maxRouterSlotWaiters)
	for i := range leaves {
		_, _, leaves[i] = s.JoinRouterSlotQueue(ctx, 1)
	}
	overflow, ready, leave := s.JoinRouterSlotQueue(ctx, 1)
	require.Nil(t, ready)
	require.True(t, s.routerSlots.canTry(overflow, 1))
	leave()
	// Pinned / non-Router traffic is not made dependent on this queue.
	result, err := s.AcquireAccountSlot(context.Background(), 1, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	result.ReleaseFunc()
	for j := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := j; i < len(leaves); i += 4 {
				s.routerSlots.wake(1)
				leaves[i]()
			}
		}()
	}
	wg.Wait()
	require.Zero(t, s.routerSlots.size)
	require.Empty(t, s.routerSlots.byAccount)
}
