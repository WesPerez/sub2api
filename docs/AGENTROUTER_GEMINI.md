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
