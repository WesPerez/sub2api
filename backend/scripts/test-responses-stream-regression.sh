#!/bin/sh
set -eu

# Run inside the existing hosted image build so tests share its Go cache.
# These cover the SSE spool incident and the v0.2.28 merge boundaries.
go test -tags unit ./internal/service ./internal/handler ./internal/repository ./internal/server/routes ./internal/server \
  -run 'Test(ReleaseDrain|OpenAIEndpointPreference|OpenAIManaged.*ModelNotFound|SanitizeOpenAICapacityShedErrorCodeForClient|OpenAI(FirstOutput|NativeFirstOutput|NativeStream.*Keepalive|Compact.*Keepalive|AdjustedWrittenSize|ResponseFlush_Keepalive|Forward.*ConnectionReset|UpstreamConnectionReset|StreamReadErrorMarksConnectionReset)|Responses(FirstOutputBudget|LocalTimeout|AttemptTimeout|FailoverExhausted)|StartOpenAICompactSSEKeepalive|WriteOpenAICompactSSEBridge|StopOpenAICompactSSEKeepalive|NormalizeCodex(Automation|Delegation)|CombinedCodexBootstrap|ParseOpenAIResponsesIngressFields|.*FailoverExhaustion.*RetryAfter|ProxyUpdate|EnqueueProxyAccountChanges|GatewayRoutes(OpenAIResponses|ResponsesSubpath))' \
  -count=1 -timeout=180s
