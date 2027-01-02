package service

import (
	"strings"
	"sync"
	"time"
)

const (
	// openAIModelTransientStreakTTL bounds how long a failure streak survives
	// without a new failure. It exists only so the map does not keep state for
	// account+model pairs that stopped being used; a streak is otherwise reset
	// by recordSuccess alone.
	//
	// It must stay well above the cooldowns. Resetting the streak on a short
	// wall-clock window makes the breaker's sensitivity depend on request rate:
	// a gateway called less often than the window never reaches streak 2, so a
	// broken upstream is never cooled down and every request pays a failed
	// attempt plus a failover before reaching a healthy account. Low-traffic
	// deployments were hit hardest, which is the opposite of what a breaker
	// should do.
	openAIModelTransientStreakTTL     = 30 * time.Minute
	openAIModelTransientShortCooldown = 10 * time.Second
	openAIModelTransientLongCooldown  = 45 * time.Second
	openAIModelTransientDefaultMax    = 4096
	openAIModelTransientMaxModelBytes = 512
)

type openAIAccountModelKey struct {
	AccountID int64
	Model     string
}

type openAIAccountModelTransientEntry struct {
	failureStreak int
	lastFailure   time.Time
	blockUntil    time.Time
	lastTouched   time.Time
	// Only ordinary 5xx cooldowns may be relaxed. A concurrent failure must
	// never shorten an explicit provider delay or a non-5xx block.
	hardUntil     time.Time
	providerUntil time.Time
	probe         *openAIModelProbe
	nextProbe     time.Time
}

// A unique lease prevents late releases from clearing a newer probe.
type openAIModelProbe struct{ started time.Time }

const openAIModelProbeInterval = time.Second

type openAIAccountModelTransientDecision struct {
	FailureStreak int
	Cooldown      time.Duration
	BlockUntil    time.Time
}

type openAIAccountModelTransientState struct {
	mu         sync.Mutex
	entries    map[openAIAccountModelKey]openAIAccountModelTransientEntry
	maxEntries int
}

func newOpenAIAccountModelTransientState(maxEntries int) *openAIAccountModelTransientState {
	if maxEntries <= 0 {
		maxEntries = openAIModelTransientDefaultMax
	}
	return &openAIAccountModelTransientState{
		entries:    make(map[openAIAccountModelKey]openAIAccountModelTransientEntry),
		maxEntries: maxEntries,
	}
}

func normalizeOpenAIAccountModelTransientModel(model string) string {
	model = strings.TrimSpace(model)
	if len(model) > openAIModelTransientMaxModelBytes {
		return ""
	}
	return strings.ToLower(model)
}

func openAIAccountModelTransientKey(accountID int64, model string) (openAIAccountModelKey, bool) {
	model = normalizeOpenAIAccountModelTransientModel(model)
	if accountID <= 0 || model == "" {
		return openAIAccountModelKey{}, false
	}
	return openAIAccountModelKey{AccountID: accountID, Model: model}, true
}

func (s *openAIAccountModelTransientState) recordFailure(accountID int64, model string, now time.Time) openAIAccountModelTransientDecision {
	return s.recordUpstreamFailure(accountID, model, now, false, 0)
}

func (s *openAIAccountModelTransientState) recordUpstreamFailure(accountID int64, model string, now time.Time, soft bool, retryAfter time.Duration) openAIAccountModelTransientDecision {
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if s == nil || !ok {
		return openAIAccountModelTransientDecision{}
	}
	if now.IsZero() {
		now = time.Now()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[openAIAccountModelKey]openAIAccountModelTransientEntry)
	}
	if s.maxEntries <= 0 {
		s.maxEntries = openAIModelTransientDefaultMax
	}

	entry, exists := s.entries[key]
	if !exists {
		if !s.evictOldestLocked(now) {
			return openAIAccountModelTransientDecision{}
		}
	}
	// Concurrent reports can arrive out of timestamp order. Reset only the
	// streak on expiry, leaving any longer explicit wait and live lease intact.
	if now.Before(entry.lastFailure) {
		now = entry.lastFailure
	}
	if now.Sub(entry.lastFailure) > openAIModelTransientStreakTTL {
		entry.failureStreak = 0
	}
	entry.failureStreak++
	entry.lastFailure = now
	entry.lastTouched = now

	cooldown := time.Duration(0)
	switch {
	case entry.failureStreak >= 3:
		cooldown = openAIModelTransientLongCooldown
	case entry.failureStreak == 2:
		cooldown = openAIModelTransientShortCooldown
	}
	// Respect an explicit provider wait even on the first failure.
	if retryAfter > 0 && now.Add(retryAfter).After(entry.providerUntil) {
		entry.providerUntil = now.Add(retryAfter)
	}
	if entry.providerUntil.After(entry.hardUntil) {
		entry.hardUntil = entry.providerUntil
	}
	if !soft && cooldown > 0 && now.Add(cooldown).After(entry.hardUntil) {
		entry.hardUntil = now.Add(cooldown)
	}
	entry.blockUntil = time.Time{}
	if cooldown > 0 {
		entry.blockUntil = now.Add(cooldown)
	}
	if entry.hardUntil.After(now) && entry.hardUntil.After(entry.blockUntil) {
		entry.blockUntil = entry.hardUntil
		cooldown = entry.blockUntil.Sub(now)
	}
	s.entries[key] = entry
	return openAIAccountModelTransientDecision{
		FailureStreak: entry.failureStreak,
		Cooldown:      cooldown,
		BlockUntil:    entry.blockUntil,
	}
}

func (s *openAIAccountModelTransientState) recordSuccess(accountID int64, model string) {
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if s == nil || !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A successful parallel request clears the local preference, but cannot
	// revoke a provider deadline or release another request's slot.
	entry := s.entries[key]
	if entry.probe == nil && !time.Now().Before(entry.providerUntil) {
		delete(s.entries, key)
		return
	}
	entry.failureStreak = 0
	entry.blockUntil = entry.providerUntil
	entry.hardUntil = entry.providerUntil
	s.entries[key] = entry
}

func (s *openAIAccountModelTransientState) isBlocked(accountID int64, model string, now time.Time) bool {
	return s.remaining(accountID, model, now) > 0
}

func (s *openAIAccountModelTransientState) remaining(accountID int64, model string, now time.Time) time.Duration {
	entry := s.active(accountID, model, now)
	if entry.blockUntil.IsZero() {
		return 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	return max(0, entry.blockUntil.Sub(now))
}

func (s *openAIAccountModelTransientState) active(accountID int64, model string, now time.Time) openAIAccountModelTransientEntry {
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if s == nil || !ok {
		return openAIAccountModelTransientEntry{}
	}
	if now.IsZero() {
		now = time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, exists := s.entries[key]
	if !exists {
		return openAIAccountModelTransientEntry{}
	}
	if now.Sub(entry.lastFailure) > openAIModelTransientStreakTTL && !now.Before(entry.providerUntil) && entry.probe == nil {
		delete(s.entries, key)
		return openAIAccountModelTransientEntry{}
	}
	entry.lastTouched = now
	s.entries[key] = entry
	if !now.Before(entry.blockUntil) {
		return openAIAccountModelTransientEntry{}
	}
	return entry
}

// A preference is not a Retry-After instruction. While a probe is running
// callers may recheck availability after a short interval.
func (e openAIAccountModelTransientEntry) retryDelay(now time.Time) time.Duration {
	if !now.Before(e.blockUntil) {
		return 0
	}
	delay := max(e.hardUntil.Sub(now), e.nextProbe.Sub(now), 0)
	if e.probe != nil {
		delay = max(delay, openAIModelProbeInterval)
	}
	return min(delay, e.blockUntil.Sub(now))
}

// Reserve only after normal eligibility, DB checks and slot admission. The
// selection owns this reservation for exactly the lifetime of the slot.
func (s *openAIAccountModelTransientState) reserveProbe(accountID int64, model string, now time.Time) (func(), bool) {
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if !ok || s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[key]
	if !now.Before(entry.blockUntil) {
		// A concurrent success or cooldown expiry restored a normal slot.
		return nil, true
	}
	if entry.retryDelay(now) > 0 {
		return nil, false
	}
	probe := &openAIModelProbe{started: now}
	entry.probe = probe
	entry.nextProbe = probe.started.Add(openAIModelProbeInterval)
	s.entries[key] = entry
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if current := s.entries[key]; current.probe == probe {
			current.probe = nil
			s.entries[key] = current
		}
	}, true
}

func (s *openAIAccountModelTransientState) size() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func (s *openAIAccountModelTransientState) evictOldestLocked(now time.Time) bool {
	if len(s.entries) < s.maxEntries {
		return true
	}
	var oldestKey openAIAccountModelKey
	var oldestTime time.Time
	found := false
	for key, entry := range s.entries {
		if entry.probe != nil || now.Before(entry.providerUntil) {
			continue
		}
		if !found || entry.lastTouched.Before(oldestTime) {
			oldestKey = key
			oldestTime = entry.lastTouched
			found = true
		}
	}
	if found {
		delete(s.entries, oldestKey)
	}
	return found
}
