# AgentRouter Gemini tool continuation

AgentRouter exposes `gemini-4-neon` and `gemini-4-carbon` through its
OpenAI-compatible Chat Completions endpoint. Responses clients can replay tool
history without Gemini's `extra_content.google.thought_signature`. The provider
then rejects the second request with `Function call is missing a thought_signature`.

The shared Chat outbound path applies the existing Gemini compatibility value
`skip_thought_signature_validator` to missing signatures for these two models
on the exact `agentrouter.org` host. Existing signatures, tool names, call IDs,
arguments and tool results retain their values. Other AgentRouter models and
other hosts retain their existing behavior. Google AI Studio keeps its prior
compatibility rule.

This restores protocol compatibility when the client has no native signature;
it does not reconstruct or claim to preserve upstream hidden reasoning state.
The focused CI check covers multiple calls, an explicit tool failure result,
existing signatures and host/model exclusions. Real acceptance additionally
checks Codex tool continuation, images, compaction and model switching.

## Signed tool history on Messages upstreams

The two Responses bridges to native Messages preserve signed `thinking`
and opaque `redacted_thinking` blocks in `anthropic-thinking-v1:` envelopes,
including signatures delivered in several SSE deltas. The public model and
a fingerprint of the upstream mapping must match on replay. If the account
selection changes that mapping, the bridge renders the historical tool pair
as two marked user records. The upstream validates any replayed signature.
Unscoped legacy envelopes keep the original Claude compatibility rules.
Strict models with thinking disabled keep their existing filtering behavior.
The bridge leaves adaptive thinking, sampling and forced tool choice rules
unchanged. The native Gemini Responses bridge uses the same scoped envelope
with a separate `gemini-v1beta:` / `gemini-vertex:` mapping namespace to
round-trip real `thoughtSignature` values across `/v1beta` turns while
degrading mismatched cross-platform tool turns cleanly. Chat conversions do
not opt in.

## Gemini API Key accounts

The selected account supplies `credentials.user_agent` for Gemini API key
requests. Native actions, Messages, Responses, Chat Completions, Interactions,
explicit caches, model queries, admin probes, Vertex API keys and batch images
share the same header logic. Blank or absent values keep the transport default.
OAuth and service-account bearer requests retain their provider-specific headers.

## Neon through Responses

The Responses converter uses Neon's [65,536 synchronous output tokens](https://aistudio.google.com/docs/models/gemini-4-neon)
when the client omits the limit. Both `gemini-4-neon` and its Messages alias
`gemini-4-neon-cc-format` share this total for reasoning, text and tools.
The existing validation of explicit limits and Messages thinking budgets stays in place.

The native bridge reuses the Messages representation in memory. Its second
conversion preserves [all four Neon levels](https://aistudio.google.com/docs/thinking)
and restores Messages `max` to Gemini `XHIGH`. Native requests send a level
without a numeric thinking budget. The Messages endpoint still receives `max`.

When Router removes a provider-owned `previous_response_id` while switching
upstreams, it converts an unmatched tool result into portable user content.
The Gemini Responses bridge recognizes Router's developer transition notice
and retains that content, including inline images and files, through the
Messages-to-Gemini conversion. Ordinary unmatched results without that notice
remain subject to the existing tool-pairing rules.

The preservation is limited to Sub2API's Gemini Responses bridge. It runs in
Responses-to-Messages conversion before Messages-to-Gemini conversion. The
shared Responses-to-Anthropic adapter keeps its existing tool-pairing behavior.

## Top-level Gemini request field ordering

Gemini compat request assembly and subsequent top-level re-serialization
(`buildGeminiGenerateContent`, `ensureGeminiFunctionCallThoughtSignatures`,
`normalizeGeminiRequestForAIStudio`, and `CleanGeminiNativeThoughtSignatures`)
emit static top-level metadata (`systemInstruction`, `tools`,
`generationConfig`, etc.) before `contents`. Standard `encoding/json` map
marshaling sorts keys alphabetically, placing `contents` at byte offset 0 where
edge WAF inspection windows (first ~8 KiB) can reject ordinary shell snippets
or transcripts with HTTP 405.
