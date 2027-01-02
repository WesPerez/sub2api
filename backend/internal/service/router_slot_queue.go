package service

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// Only set by the Responses handlers after validating the loopback deadline
// and mobility of the original request. Never set a deadline on the stream.
type routerSlotKey struct{}
type routerAdmission struct {
	started time.Time
	end     time.Time
	retry   bool
}
type routerWaiterKey struct{}

type routerQueueHead struct {
	accountID int64
	entry     *list.Element
	ready     <-chan struct{}
	leave     func()
}

// RouterWaitContext carries only the FIFO position into admission, never
// the scheduler's pricing or selection context.
func (p *AccountWaitPlan) RouterWaitContext(ctx context.Context) context.Context {
	if p == nil || p.routerHead == nil {
		return ctx
	}
	return context.WithValue(ctx, routerWaiterKey{}, p.routerHead)
}

func WithRouterSlotDeadline(ctx context.Context, end time.Time, retry bool) context.Context {
	if end.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, routerSlotKey{}, routerAdmission{started: time.Now(), end: end, retry: retry})
}

func RouterSlotDeadline(ctx context.Context) time.Time {
	if ctx == nil {
		return time.Time{}
	}
	admission, _ := ctx.Value(routerSlotKey{}).(routerAdmission)
	return admission.end
}

func routerSlotManaged(ctx context.Context) bool {
	return !RouterSlotDeadline(ctx).IsZero()
}

// Each serving worker has one ConcurrencyService. Coordinate its waiters
// locally, including scheduler fast paths. Redis remains the sole authority
// for capacity across workers. Polling covers releases by a draining worker.
type routerSlotQueues struct {
	mu        sync.Mutex
	byAccount map[int64]*list.List
	size      int
}

const maxRouterSlotWaiters = 2048

func (q *routerSlotQueues) canTry(ctx context.Context, accountID int64) bool {
	waiter, registered := ctx.Value(routerWaiterKey{}).(*routerQueueHead)
	if registered && waiter == nil {
		// Registry full. The normal Redis wait-count and deadline still apply.
		return true
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	line := q.byAccount[accountID]
	return line == nil || waiter != nil && waiter.accountID == accountID && line.Front() == waiter.entry
}

func (q *routerSlotQueues) wake(accountID int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	wakeRouterHead(q.byAccount[accountID])
}

func wakeRouterHead(line *list.List) {
	if line == nil || line.Len() == 0 {
		return
	}
	ready, _ := line.Front().Value.(chan struct{})
	select {
	case ready <- struct{}{}:
	default:
	}
}

// Reserve only the first local place before returning a sticky wait plan.
// A second zero read from Redis must see this head before deciding to wait.
// No Redis slot or wait count is taken here. Rejected selections release the
// position, and the original deadline also bounds abandoned plans.
func (q *routerSlotQueues) reserveFirst(ctx context.Context, selection *AccountSelectionResult, end time.Time) bool {
	plan := selection.WaitPlan
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.byAccount[plan.AccountID] != nil {
		return false
	}
	if q.size >= maxRouterSlotWaiters {
		return true // retain the existing bounded polling fallback
	}
	entry, ready, leave := q.joinLocked(plan.AccountID)
	wait, cancel := context.WithDeadline(ctx, end)
	stop := context.AfterFunc(wait, leave)
	release := sync.OnceFunc(func() {
		stop()
		cancel()
		leave()
	})
	plan.routerHead = &routerQueueHead{accountID: plan.AccountID, entry: entry, ready: ready, leave: release}
	selection.ReleaseFunc = release
	return true
}

// Reuse a sticky reservation or join at the back after normal admission.
func (s *ConcurrencyService) JoinRouterSlotQueue(ctx context.Context, accountID int64) (context.Context, <-chan struct{}, func()) {
	if head, _ := ctx.Value(routerWaiterKey{}).(*routerQueueHead); head != nil && head.accountID == accountID {
		return ctx, head.ready, head.leave
	}
	q := &s.routerSlots
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.size >= maxRouterSlotWaiters {
		// Fall back to bounded polling rather than starving an unregistered waiter.
		return context.WithValue(ctx, routerWaiterKey{}, (*routerQueueHead)(nil)), nil, func() {}
	}
	entry, ready, leave := q.joinLocked(accountID)
	waiter := &routerQueueHead{accountID: accountID, entry: entry, ready: ready, leave: leave}
	return context.WithValue(ctx, routerWaiterKey{}, waiter), ready, leave
}

func (q *routerSlotQueues) joinLocked(accountID int64) (*list.Element, <-chan struct{}, func()) {
	if q.byAccount == nil {
		q.byAccount = make(map[int64]*list.List)
	}
	line := q.byAccount[accountID]
	if line == nil {
		line = list.New()
		q.byAccount[accountID] = line
	}
	ready := make(chan struct{}, 1)
	entry := line.PushBack(ready)
	q.size++
	leave := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		head := line.Front() == entry
		line.Remove(entry)
		q.size--
		if line.Len() == 0 {
			delete(q.byAccount, accountID)
		} else if head {
			// Also try the next waiter when multiple slots were freed
			// together or the previous head was canceled.
			wakeRouterHead(line)
		}
	}
	return entry, ready, sync.OnceFunc(leave)
}

// A capacity spillover must preserve the provider, effective model, protocol,
// configured priority and price. No endpoint preference or health change.
func sameRouterCapacityPool(original, other *Account, model string) bool {
	return original != nil && other != nil && original.ID != other.ID && equivalentRouterCapacity(original, other, model)
}

func equivalentRouterCapacity(original, other *Account, model string) bool {
	if original == nil || other == nil ||
		!original.IsOpenAIApiKey() || !other.IsOpenAIApiKey() || original.IsShadow() || other.IsShadow() ||
		original.Priority != other.Priority || original.BillingRateMultiplier() != other.BillingRateMultiplier() ||
		original.IsOpenAIPassthroughEnabled() != other.IsOpenAIPassthroughEnabled() ||
		original.IsOpenAIResponsesWebSocketV2Enabled() != other.IsOpenAIResponsesWebSocketV2Enabled() ||
		original.GetOpenAIBaseURL() != other.GetOpenAIBaseURL() ||
		original.IsHeaderOverrideEnabled() || other.IsHeaderOverrideEnabled() ||
		original.IsOpenAILongContextBillingEnabled() != other.IsOpenAILongContextBillingEnabled() ||
		original.IsOpenAIIgnoreDefaultServiceTierDowngradeEnabled() != other.IsOpenAIIgnoreDefaultServiceTierDowngradeEnabled() ||
		original.GetAPIProtocol() != other.GetAPIProtocol() ||
		original.IsOpenAIWSForceHTTPEnabled() != other.IsOpenAIWSForceHTTPEnabled() ||
		shouldForwardOpenAIResponsesViaRawChatCompletions(original) != shouldForwardOpenAIResponsesViaRawChatCompletions(other) ||
		(original.ProxyID == nil) != (other.ProxyID == nil) || original.ProxyID != nil && *original.ProxyID != *other.ProxyID {
		return false
	}
	endpoint := openAIResponsesEndpointIdentity(original)
	if endpoint == "" || endpoint != openAIResponsesEndpointIdentity(other) {
		return false
	}
	now := time.Now()
	price, ok := openAISchedulingRate(original, now, nil)
	alternative, known := openAISchedulingRate(other, now, nil)
	billing, upstream := resolveOpenAIForwardMappedModels(original, model, false)
	nextBilling, nextUpstream := resolveOpenAIForwardMappedModels(other, model, false)
	return ok && known && price == alternative && billing == nextBilling && upstream != "" && upstream == nextUpstream
}
