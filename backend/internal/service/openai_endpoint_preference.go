package service

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A request-local soft preference, never a persistent endpoint ban. Distinct
// credentials at one endpoint may belong to different provider-side groups.
type openAIRejectedEndpointsKey struct{}

const (
	openAIEndpointOutageWindow           = 60 * time.Second
	openAIEndpointOutageCooldown         = 90 * time.Second
	openAIEndpointOutageDistinctMin      = 2
	openAIEndpointOutageSingleAccountMin = 3
	openAIEndpointOutageMaxEntries       = 512
)

type openAIEndpointOutageEntry struct {
	windowStart    time.Time
	lastTouched    time.Time
	blockedUntil   time.Time
	totalFailures  int
	failedAccounts map[int64]struct{}
}

// openAIEndpointOutageCircuit tracks short-term upstream 502/503/504 bursts
// per normalized OpenAI API-key endpoint. It acts as a soft preference during
// scheduling: healthy endpoints are tried first, and if every endpoint is
// degraded, selection falls back to normal failover without artificial 503s.
type openAIEndpointOutageCircuit struct {
	mu       sync.Mutex
	window   time.Duration
	cooldown time.Duration
	entries  map[string]*openAIEndpointOutageEntry
}

func newOpenAIEndpointOutageCircuit() *openAIEndpointOutageCircuit {
	return &openAIEndpointOutageCircuit{
		window:   openAIEndpointOutageWindow,
		cooldown: openAIEndpointOutageCooldown,
		entries:  make(map[string]*openAIEndpointOutageEntry),
	}
}

func (s *OpenAIGatewayService) getOpenAIEndpointOutageCircuit() *openAIEndpointOutageCircuit {
	if s == nil {
		return nil
	}
	s.openaiEndpointOutageOnce.Do(func() {
		if s.openaiEndpointOutage == nil {
			s.openaiEndpointOutage = newOpenAIEndpointOutageCircuit()
		}
	})
	return s.openaiEndpointOutage
}

func isOpenAIEndpointOutageFailover(failure *UpstreamFailoverError) bool {
	// A rejected account proxy can also surface as a synthetic 502.
	if failure == nil || failure.Scope == GatewayFailureScopeAccount {
		return false
	}
	switch failure.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (c *openAIEndpointOutageCircuit) recordFailure(endpoint string, accountID int64, now time.Time) bool {
	if c == nil || endpoint == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[endpoint]
	if !ok {
		c.ensureCapacityLocked(now)
		entry = &openAIEndpointOutageEntry{
			windowStart:    now,
			failedAccounts: make(map[int64]struct{}, 4),
		}
		c.entries[endpoint] = entry
	}
	if !entry.blockedUntil.IsZero() && now.Before(entry.blockedUntil) {
		entry.lastTouched = now
		return false
	}
	if entry.windowStart.IsZero() || now.Before(entry.windowStart) || now.Sub(entry.windowStart) > c.window {
		entry.windowStart = now
		entry.totalFailures = 0
		entry.blockedUntil = time.Time{}
		clear(entry.failedAccounts)
	}
	entry.totalFailures++
	if accountID > 0 {
		entry.failedAccounts[accountID] = struct{}{}
	}
	entry.lastTouched = now
	if len(entry.failedAccounts) >= openAIEndpointOutageDistinctMin || entry.totalFailures >= openAIEndpointOutageSingleAccountMin {
		entry.blockedUntil = now.Add(c.cooldown)
		return true
	}
	return false
}

func (c *openAIEndpointOutageCircuit) recordSuccess(endpoint string) {
	if c == nil || endpoint == "" {
		return
	}
	c.mu.Lock()
	delete(c.entries, endpoint)
	c.mu.Unlock()
}

// One snapshot per selection keeps the circuit lock out of the account loop.
func (c *openAIEndpointOutageCircuit) degradedEndpoints(now time.Time) map[string]struct{} {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var active map[string]struct{}
	for endpoint, entry := range c.entries {
		if entry.blockedUntil.IsZero() {
			continue
		}
		if !now.Before(entry.blockedUntil) {
			delete(c.entries, endpoint)
			continue
		}
		if active == nil {
			active = make(map[string]struct{})
		}
		active[endpoint] = struct{}{}
	}
	return active
}

func (c *openAIEndpointOutageCircuit) ensureCapacityLocked(now time.Time) {
	if len(c.entries) < openAIEndpointOutageMaxEntries {
		return
	}
	for endpoint, entry := range c.entries {
		stale := entry.blockedUntil.IsZero() && now.Sub(entry.lastTouched) > c.window
		expired := !entry.blockedUntil.IsZero() && !now.Before(entry.blockedUntil)
		if stale || expired {
			delete(c.entries, endpoint)
		}
	}
	if len(c.entries) < openAIEndpointOutageMaxEntries {
		return
	}
	var oldestKey string
	var oldest time.Time
	found := false
	for endpoint, entry := range c.entries {
		if !found || entry.lastTouched.Before(oldest) {
			oldestKey = endpoint
			oldest = entry.lastTouched
			found = true
		}
	}
	if found {
		delete(c.entries, oldestKey)
	}
}

// ObserveOpenAIEndpointOutage records an upstream 502/503/504 failover for the
// account's normalized API-key endpoint so subsequent requests briefly prefer
// healthy endpoints before falling back.
func (s *OpenAIGatewayService) ObserveOpenAIEndpointOutage(account *Account, failure *UpstreamFailoverError) bool {
	// Repeated first-output timeouts are an outage signal. An empty
	// completion or a request, connection or auth failure is not.
	if s == nil || !isOpenAIEndpointOutageFailover(failure) ||
		failure.Reason == EmptyResponsesCompletedReason || IsOpenAISilentRefusalErrorBody(failure.ResponseBody) ||
		failure.RequestScopedTransient || failure.Scope == GatewayFailureScopeRequest ||
		failure.ConnectionResetBeforeOutput || failure.IsCredentialFailure() {
		return false
	}
	endpoint := openAIResponsesEndpointIdentity(account)
	if endpoint == "" {
		return false
	}
	return s.getOpenAIEndpointOutageCircuit().recordFailure(endpoint, account.ID, time.Now())
}

// ClearOpenAIEndpointOutage clears short-term outage state for the account's
// endpoint once a request succeeds on it.
func (s *OpenAIGatewayService) ClearOpenAIEndpointOutage(account *Account) {
	if s == nil {
		return
	}
	endpoint := openAIResponsesEndpointIdentity(account)
	if endpoint == "" {
		return
	}
	s.getOpenAIEndpointOutageCircuit().recordSuccess(endpoint)
}

func openAIResponsesEndpointIdentity(account *Account) string {
	if account == nil || account.Platform != PlatformOpenAI || account.Type != AccountTypeAPIKey {
		return ""
	}
	base := account.GetOpenAIBaseURL()
	if account.UsesNativeCNResponses() && account.IsAdaptiveAPIProtocol() {
		base = account.GetCNProtocolBaseURL(APIProtocolResponses)
	}
	if base == "" {
		return ""
	}
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.User = nil
	parsed.RawQuery, parsed.Fragment = "", ""
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed.String()
}

// WithOpenAIModelRejectedEndpoint is called only after the handler has proved
// the failed attempt may change accounts and still has dispatch budget.
func WithOpenAIModelRejectedEndpoint(ctx context.Context, account *Account, failure *UpstreamFailoverError) context.Context {
	if failure == nil || (!IsOpenAICompatibleModelUnavailable(failure.StatusCode, failure.ResponseBody) && !isOpenAIEndpointOutageFailover(failure)) {
		return ctx
	}
	endpoint := openAIResponsesEndpointIdentity(account)
	if endpoint == "" {
		return ctx
	}
	before, _ := ctx.Value(openAIRejectedEndpointsKey{}).(map[string]struct{})
	next := make(map[string]struct{}, len(before)+1)
	maps.Copy(next, before)
	next[endpoint] = struct{}{}
	return context.WithValue(ctx, openAIRejectedEndpointsKey{}, next)
}

// Reuse the list already read for endpoint preference only inside this
// selection. Slot acquisition and fresh-account checks still run on every pass.
type endpointCandidatesKey struct {
	group    int64
	platform string
	forced   bool
}
type endpointCandidates struct {
	accounts []Account
	mixed    bool
}

func (s *OpenAIGatewayService) preferUntriedOpenAIEndpoints(ctx context.Context, group *int64, platform, previous string, canMove bool, excluded map[int64]struct{}) (context.Context, map[int64]struct{}) {
	platform = NormalizeOpenAICompatiblePlatform(platform)
	if platform != PlatformOpenAI || (previous != "" && !canMove) {
		return ctx, excluded
	}
	rejected, _ := ctx.Value(openAIRejectedEndpointsKey{}).(map[string]struct{})
	degraded := s.getOpenAIEndpointOutageCircuit().degradedEndpoints(time.Now())
	if len(rejected) == 0 && len(degraded) == 0 {
		return ctx, excluded
	}
	accounts, err := s.listSchedulableAccounts(ctx, group, platform)
	if err != nil {
		return ctx, excluded
	}
	ctx = context.WithValue(ctx, endpointCandidatesKey{group: derefGroupID(group), platform: platform}, endpointCandidates{accounts: accounts})
	return ctx, excludeEndpoints(accounts, excluded, rejected, degraded, openAIResponsesEndpointIdentity)
}

func (s *GatewayService) preferUntriedEndpoints(ctx context.Context, groupID *int64, model string, excluded map[int64]struct{}) (context.Context, map[int64]struct{}) {
	endpoints, _ := ctx.Value(openAIRejectedEndpointsKey{}).(map[string]struct{})
	if len(endpoints) == 0 {
		return ctx, excluded
	}
	group, resolved, err := s.checkClaudeCodeRestriction(ctx, groupID)
	if err != nil || derefGroupID(resolved) != derefGroupID(groupID) {
		return ctx, excluded
	}
	scope, platform, forced, err := s.resolvePlatform(s.withGroupContext(ctx, group), groupID, group, model)
	if err != nil {
		return ctx, excluded
	}
	scope = s.withCompositePoolQuotaAutoPauseContext(scope)
	accounts, mixed, err := s.listSchedulableAccounts(scope, groupID, platform, forced)
	if err != nil {
		return ctx, excluded
	}
	key := endpointCandidatesKey{derefGroupID(groupID), platform, forced}
	scope = context.WithValue(scope, key, endpointCandidates{accounts, mixed})
	return scope, excludeEndpoints(accounts, excluded, endpoints, nil, retryEndpoint)
}

func excludeEndpoints(accounts []Account, excluded map[int64]struct{}, rejected, degraded map[string]struct{}, identity func(*Account) string) map[int64]struct{} {
	var next map[int64]struct{}
	for i := range accounts {
		id := accounts[i].ID
		if _, skip := excluded[id]; skip {
			continue
		}
		endpoint := identity(&accounts[i])
		_, seen := rejected[endpoint]
		_, down := degraded[endpoint]
		if !seen && !down {
			continue
		}
		if next == nil {
			next = make(map[int64]struct{}, len(excluded)+1)
			maps.Copy(next, excluded)
		}
		next[id] = struct{}{}
	}
	if next == nil {
		return excluded
	}
	return next
}

// OpenAIAccountPreference contains no credential and is scoped to one retry.
type OpenAIAccountPreference struct {
	id            int64
	endpoint      string
	priorID       int64
	priorEndpoint string
}
type openAIAccountPreferenceKey struct{}

func OpenAIAccountHint(account *Account) OpenAIAccountPreference {
	if account == nil {
		return OpenAIAccountPreference{}
	}
	endpoint := retryEndpoint(account)
	if len(endpoint) > 1024 {
		endpoint = ""
	}
	return OpenAIAccountPreference{id: account.ID, endpoint: endpoint}
}

func retryEndpoint(a *Account) string {
	if a.Platform == PlatformOpenAI {
		return openAIResponsesEndpointIdentity(a)
	}
	if a.Type != AccountTypeAPIKey {
		return ""
	}
	base := a.GetBaseURL()
	if a.Platform == PlatformGemini {
		base = a.GetGeminiBaseURL("")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Host)
}

func (h OpenAIAccountPreference) After(previous OpenAIAccountPreference) OpenAIAccountPreference {
	h.priorID, h.priorEndpoint = previous.id, previous.endpoint
	return h
}

func (h OpenAIAccountPreference) excluding(original map[int64]struct{}) map[int64]struct{} {
	if h.id == 0 {
		return original
	}
	next := make(map[int64]struct{}, len(original)+2)
	maps.Copy(next, original)
	next[h.id] = struct{}{}
	if h.priorID > 0 {
		next[h.priorID] = struct{}{}
	}
	return next
}

func WithOpenAIAccountPreference(ctx context.Context, hint OpenAIAccountPreference) context.Context {
	if hint.id == 0 {
		return ctx
	}
	if hint.endpoint != "" || hint.priorEndpoint != "" {
		before, _ := ctx.Value(openAIRejectedEndpointsKey{}).(map[string]struct{})
		next := make(map[string]struct{}, len(before)+2)
		maps.Copy(next, before)
		for _, endpoint := range []string{hint.endpoint, hint.priorEndpoint} {
			if endpoint != "" {
				next[endpoint] = struct{}{}
			}
		}
		ctx = context.WithValue(ctx, openAIRejectedEndpointsKey{}, next)
	}
	return context.WithValue(ctx, openAIAccountPreferenceKey{}, hint)
}
