package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func aiStudioOpenAIAccount() *Account {
	return &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions",
		},
	}
}

// Codex history comes back through the Responses bridge without Gemini's
// extra_content.google.thought_signature, and AI Studio rejects any replayed
// function call that has none with 400 "Function call is missing a
// thought_signature in functionCall parts".
func TestEnsureGeminiChatThoughtSignatures_FillsMissing(t *testing.T) {
	body := []byte(`{"model":"gemini-4-neon","messages":[` +
		`{"role":"user","content":"run"},` +
		`{"role":"assistant","tool_calls":[` +
		`{"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{}"}},` +
		`{"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"call_a","content":"ok"},` +
		`{"role":"tool","tool_call_id":"call_b","content":"ok"}]}`)

	out := ensureGeminiChatThoughtSignatures(aiStudioOpenAIAccount(), body)

	calls := gjson.GetBytes(out, "messages.1.tool_calls")
	require.Len(t, calls.Array(), 2)
	for _, call := range calls.Array() {
		require.Equal(t, geminiDummyThoughtSignature, call.Get("extra_content.google.thought_signature").String())
	}
	require.Equal(t, "call_a", calls.Get("0.id").String())
	require.Equal(t, "call_a", gjson.GetBytes(out, "messages.2.tool_call_id").String())
}

// Unity's LiteLLM carries a signature in the call id, but it was issued by a
// different Google backend: AI Studio rejects it with 400 "Corrupted thought
// signature" (INVALID_THOUGHT_SIGNATURE). Such a call gets the placeholder and
// keeps the id it was answered under.
func TestEnsureGeminiChatThoughtSignatures_IgnoresLiteLLMIDSuffix(t *testing.T) {
	body := []byte(`{"model":"gemini-4-neon","messages":[` +
		`{"role":"assistant","tool_calls":[{"id":"call_a__thought__REALSIG","type":"function","function":{"name":"x","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"call_a__thought__REALSIG","content":"ok"}]}`)

	out := ensureGeminiChatThoughtSignatures(aiStudioOpenAIAccount(), body)

	require.Equal(t, geminiDummyThoughtSignature, gjson.GetBytes(out, "messages.0.tool_calls.0.extra_content.google.thought_signature").String())
	require.Equal(t, "call_a__thought__REALSIG", gjson.GetBytes(out, "messages.0.tool_calls.0.id").String())
}

func TestEnsureGeminiChatThoughtSignatures_KeepsExistingAndOtherUpstreams(t *testing.T) {
	withSig := []byte(`{"model":"gemini-4-neon","messages":[{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"x","arguments":"{}"},"extra_content":{"google":{"thought_signature":"REAL"}}}]}]}`)
	require.Equal(t, string(withSig), string(ensureGeminiChatThoughtSignatures(aiStudioOpenAIAccount(), withSig)))

	noCalls := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, string(noCalls), string(ensureGeminiChatThoughtSignatures(aiStudioOpenAIAccount(), noCalls)))

	other := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "sk-test", "base_url": "https://uai-litellm.internal.unity.com:8443",
	}}
	missing := []byte(`{"model":"gemini-4-neon","messages":[{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"x","arguments":"{}"}}]}]}`)
	require.Equal(t, string(missing), string(ensureGeminiChatThoughtSignatures(other, missing)))
}

func TestEnsureGeminiChatThoughtSignatures_AgentRouterModelScope(t *testing.T) {
	for _, tc := range []struct {
		name, baseURL, model string
		want                 bool
	}{
		{"neon", "https://agentrouter.org/", "gemini-4-neon", true},
		{"carbon", "https://agentrouter.org/v1", "gemini-4-carbon", true},
		{"case insensitive host", "https://AGENTROUTER.ORG/", "gemini-4-neon", true},
		{"other model", "https://agentrouter.org/", "gpt-6.2-sol", false},
		{"hydrogen", "https://agentrouter.org/", "gemini-4-hydrogen", false},
		{"similar host", "https://agentrouter.org.example.com/", "gemini-4-neon", false},
		{"different provider", "https://other.example/", "gemini-4-carbon", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"base_url": tc.baseURL}}
			body := []byte(`{"model":"` + tc.model + `","messages":[` +
				`{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"codex_js","arguments":"{}"}},` +
				`{"id":"call_b","type":"function","function":{"name":"codex_js","arguments":"{}"},"extra_content":{"google":{"thought_signature":"REAL"}}}]},` +
				`{"role":"tool","tool_call_id":"call_a","content":"tool failed"},` +
				`{"role":"tool","tool_call_id":"call_b","content":"ok"}]}`)
			out := ensureGeminiChatThoughtSignatures(account, body)
			if tc.want {
				require.Equal(t, geminiDummyThoughtSignature, gjson.GetBytes(out, "messages.0.tool_calls.0.extra_content.google.thought_signature").String())
			} else {
				require.Equal(t, string(body), string(out))
			}
			require.Equal(t, "REAL", gjson.GetBytes(out, "messages.0.tool_calls.1.extra_content.google.thought_signature").String())
			require.Equal(t, "call_a", gjson.GetBytes(out, "messages.1.tool_call_id").String())
		})
	}
}
