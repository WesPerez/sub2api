package service

import (
	"context"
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
	if failure == nil {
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

func (c *openAIEndpointOutageCircuit) isDegraded(endpoint string, now time.Time) bool {
	if c == nil || endpoint == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[endpoint]
	if !ok || entry.blockedUntil.IsZero() {
		return false
	}
	if !now.Before(entry.blockedUntil) {
		delete(c.entries, endpoint)
		return false
	}
	return true
}

func (c *openAIEndpointOutageCircuit) hasDegraded(now time.Time) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for endpoint, entry := range c.entries {
		if !entry.blockedUntil.IsZero() {
			if now.Before(entry.blockedUntil) {
				return true
			}
			delete(c.entries, endpoint)
		}
	}
	return false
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
	if s == nil || !isOpenAIEndpointOutageFailover(failure) {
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
	for value := range before {
		next[value] = struct{}{}
	}
	next[endpoint] = struct{}{}
	return context.WithValue(ctx, openAIRejectedEndpointsKey{}, next)
}

func (s *OpenAIGatewayService) preferUntriedOpenAIEndpoints(ctx context.Context, group *int64, platform, previous string, canMove bool, excluded map[int64]struct{}) map[int64]struct{} {
	rejected, _ := ctx.Value(openAIRejectedEndpointsKey{}).(map[string]struct{})
	now := time.Now()
	circuit := s.getOpenAIEndpointOutageCircuit()
	hasDegraded := circuit != nil && circuit.hasDegraded(now)
	if (len(rejected) == 0 && !hasDegraded) || NormalizeOpenAICompatiblePlatform(platform) != PlatformOpenAI || (previous != "" && !canMove) {
		return excluded
	}
	accounts, err := s.listSchedulableAccounts(ctx, group, platform)
	if err != nil {
		return excluded
	}
	next := make(map[int64]struct{}, len(excluded))
	for id := range excluded {
		next[id] = struct{}{}
	}
	for i := range accounts {
		endpoint := openAIResponsesEndpointIdentity(&accounts[i])
		if endpoint == "" {
			continue
		}
		if _, seen := rejected[endpoint]; seen || (hasDegraded && circuit.isDegraded(endpoint, now)) {
			next[accounts[i].ID] = struct{}{}
		}
	}
	return next
}
