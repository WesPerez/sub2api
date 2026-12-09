package service

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const geminiAIStudioHost = "generativelanguage.googleapis.com"

// targetsGeminiAIStudio reports whether the account's Chat Completions
// upstream is Google AI Studio's OpenAI-compatible endpoint.
func targetsGeminiAIStudio(account *Account) bool {
	if account == nil {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(account.GetOpenAIBaseURL()))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), geminiAIStudioHost)
}

// AgentRouter exposes these Gemini models through the same OpenAI-compatible
// function-call validator. Limit the compatibility rule to the actual model
// and exact provider host, including model mappings resolved before this step.
func targetsAgentRouterGemini(account *Account, body []byte) bool {
	if account == nil || !account.IsOpenAI() || account.Type != AccountTypeAPIKey {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(account.GetOpenAIBaseURL()))
	if err != nil || !strings.EqualFold(u.Hostname(), "agentrouter.org") {
		return false
	}
	switch gjson.GetBytes(body, "model").String() {
	case "gemini-4-neon", "gemini-4-carbon":
		return true
	default:
		return false
	}
}

// ensureGeminiChatThoughtSignatures gives every replayed assistant tool call a
// Gemini thought signature before the request goes to AI Studio or the
// explicitly supported AgentRouter Gemini models.
//
// Gemini returns the signature in tool_calls[].extra_content.google, but the
// Responses items Codex keeps have no place for it, so history comes back
// without one and AI Studio answers 400 "Function call is missing a
// thought_signature in functionCall parts". Missing signatures get the
// documented skip_thought_signature_validator value, the same one the native
// Gemini path uses. The "__thought__<signature>" suffix that Unity's LiteLLM
// puts in call ids is deliberately not reused: it comes from a different
// Google backend and AI Studio rejects it as "Corrupted thought signature".
// Existing signatures are kept, and other upstreams get the body unchanged.
func ensureGeminiChatThoughtSignatures(account *Account, body []byte) []byte {
	if !targetsGeminiAIStudio(account) && !targetsAgentRouterGemini(account, body) {
		return body
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}
	updated := body
	for i, msg := range messages.Array() {
		if msg.Get("role").String() != "assistant" {
			continue
		}
		calls := msg.Get("tool_calls")
		if !calls.IsArray() {
			continue
		}
		for j, call := range calls.Array() {
			if call.Get("extra_content.google.thought_signature").String() != "" {
				continue
			}
			path := "messages." + strconv.Itoa(i) + ".tool_calls." + strconv.Itoa(j) + ".extra_content.google.thought_signature"
			next, err := sjson.SetBytes(updated, path, geminiDummyThoughtSignature)
			if err != nil {
				return body
			}
			updated = next
		}
	}
	return updated
}
