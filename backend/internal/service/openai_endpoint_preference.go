package service

import (
	"context"
	"net/url"
	"strings"
)

// A request-local soft preference, never a persistent endpoint ban. Distinct
// credentials at one endpoint may belong to different provider-side groups.
type openAIRejectedEndpointsKey struct{}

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
	if failure == nil || !IsOpenAICompatibleModelUnavailable(failure.StatusCode, failure.ResponseBody) {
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
	if len(rejected) == 0 || NormalizeOpenAICompatiblePlatform(platform) != PlatformOpenAI || (previous != "" && !canMove) {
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
		if _, seen := rejected[openAIResponsesEndpointIdentity(&accounts[i])]; seen {
			next[accounts[i].ID] = struct{}{}
		}
	}
	return next
}
