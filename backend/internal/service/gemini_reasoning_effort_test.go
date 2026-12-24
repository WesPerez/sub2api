package service

import "testing"

func TestGeminiExplicitThinkingLevel(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"router_xhigh", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}`, "xhigh"},
		{"snake_case_xhigh", `{"generation_config":{"thinking_config":{"thinking_level":"XHIGH"}}}`, "xhigh"},
		{"trimmed_high", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":" HIGH "}}}`, "high"},
		{"budget_only", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":24576}}}`, ""},
		{"unspecified", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"THINKING_LEVEL_UNSPECIFIED"}}}`, ""},
		{"missing", `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractGeminiReasoningEffortFromBody([]byte(tc.body))
			if tc.want == "" {
				if got != nil {
					t.Fatalf("got %q; want no explicit level", *got)
				}
				return
			}
			if got == nil || *got != tc.want {
				t.Fatalf("got %v; want %q", got, tc.want)
			}
		})
	}
}
