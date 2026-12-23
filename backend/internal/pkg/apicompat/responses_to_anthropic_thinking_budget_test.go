package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// #6569: Anthropic rejects thinking.budget_tokens >= max_tokens. The matrix
// mirrors the reported probes on claude-opus-4-6, where every effort above
// medium returned 400 without max_output_tokens (Codex never sends it).
func TestResponsesToAnthropicRequestKeepsMaxTokensAboveThinkingBudget(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	tests := []struct {
		name          string
		effort        string
		maxOutput     *int
		wantBudget    int
		wantMaxTokens int
	}{
		{name: "medium default fits", effort: "medium", wantBudget: 4096, wantMaxTokens: 64000},
		{name: "high default fits", effort: "high", wantBudget: 10240, wantMaxTokens: 64000},
		{name: "high 8192 is raised", effort: "high", maxOutput: intPtr(8192), wantBudget: 10240, wantMaxTokens: 11240},
		{name: "high 10000 is raised", effort: "high", maxOutput: intPtr(10000), wantBudget: 10240, wantMaxTokens: 11240},
		{name: "high equal to budget is raised", effort: "high", maxOutput: intPtr(10240), wantBudget: 10240, wantMaxTokens: 11240},
		{name: "high 12000 already fits", effort: "high", maxOutput: intPtr(12000), wantBudget: 10240, wantMaxTokens: 12000},
		{name: "xhigh default fits", effort: "xhigh", wantBudget: 32768, wantMaxTokens: 64000},
		{name: "xhigh 32000 is raised", effort: "xhigh", maxOutput: intPtr(32000), wantBudget: 32768, wantMaxTokens: 33768},
		{name: "xhigh 64000 already fits", effort: "xhigh", maxOutput: intPtr(64000), wantBudget: 32768, wantMaxTokens: 64000},
		{name: "max default fits", effort: "max", wantBudget: 32768, wantMaxTokens: 64000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
				Model:           "claude-opus-4-6",
				Input:           json.RawMessage(`"hi"`),
				MaxOutputTokens: tt.maxOutput,
				Reasoning:       &ResponsesReasoning{Effort: tt.effort},
			})

			require.NoError(t, err)
			require.NotNil(t, out.Thinking)
			require.Equal(t, "enabled", out.Thinking.Type)
			require.Equal(t, tt.wantBudget, out.Thinking.BudgetTokens)
			require.Equal(t, tt.wantMaxTokens, out.MaxTokens)
			require.Greater(t, out.MaxTokens, out.Thinking.BudgetTokens)
		})
	}
}

func TestResponsesToAnthropicRequestLeavesMaxTokensWithoutEnabledThinking(t *testing.T) {
	low, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-opus-4-6", Input: json.RawMessage(`"hi"`), Reasoning: &ResponsesReasoning{Effort: "low"},
	})
	require.NoError(t, err)
	require.Nil(t, low.Thinking)
	require.Equal(t, 64000, low.MaxTokens)

	noReasoning, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-opus-4-6", Input: json.RawMessage(`"hi"`)})
	require.NoError(t, err)
	require.Nil(t, noReasoning.Thinking)
	require.Equal(t, 64000, noReasoning.MaxTokens)
}

func TestDefaultAnthropicMaxTokens(t *testing.T) {
	tests := []struct {
		model string
		want  int
	}{
		{model: "gemini-4-neon-cc-format", want: 64000},
		{model: "gemini-4-neon", want: 64000},
		{model: "models/gemini-3.1-pro-preview", want: 64000},
		{model: "gemini-2.5-pro", want: 64000},
		{model: "gemini-3-pro-image", want: 32768},
		{model: "gemini-2.0-flash", want: 8192},
		{model: "gemini-2.5-flash-native-audio-latest", want: 8192},
		{model: "claude-opus-5-6", want: 64000},
		{model: "us.anthropic.claude-opus-5-5", want: 64000},
		{model: "anthropic/claude-sonnet-5.6", want: 64000},
		{model: "claude-haiku-5-5", want: 64000},
		{model: "claude-fable-5-2", want: 64000},
		{model: "claude-mythos-5-2", want: 64000},
		{model: "claude-opus-4-6", want: 64000},
		{model: "claude-sonnet-4-5-20250929", want: 64000},
		{model: "claude-haiku-4-5-20251001", want: 64000},
		{model: "claude-3-7-sonnet-20250219", want: 64000},
		{model: "claude-opus-4-1-20250805", want: 32000},
		{model: "claude-opus-4-20250514", want: 32000},
		{model: "claude-3-5-sonnet-20241022", want: 8192},
		{model: "claude-3-haiku-20240307", want: 4096},
		{model: "deepseek-v4-pro", want: 8192},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			require.Equal(t, tt.want, defaultAnthropicMaxTokens(tt.model))
		})
	}
}

func TestResponsesToAnthropicRequest_DefaultAndExplicitMaxOutputTokens(t *testing.T) {
	explicitSmall := 2048
	explicitLarge := 128000

	// Omitted max_output_tokens on gemini-4-neon-cc-format with xhigh gets 64000.
	neonDefault, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model:     "gemini-4-neon-cc-format",
		Input:     json.RawMessage(`"hi"`),
		Reasoning: &ResponsesReasoning{Effort: "xhigh"},
	})
	require.NoError(t, err)
	require.Equal(t, 64000, neonDefault.MaxTokens)

	// Explicit max_output_tokens is preserved verbatim.
	neonSmall, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model:           "gemini-4-neon-cc-format",
		Input:           json.RawMessage(`"hi"`),
		MaxOutputTokens: &explicitSmall,
		Reasoning:       &ResponsesReasoning{Effort: "xhigh"},
	})
	require.NoError(t, err)
	require.Equal(t, 2048, neonSmall.MaxTokens)

	claudeLarge, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model:           "claude-opus-5-6",
		Input:           json.RawMessage(`"hi"`),
		MaxOutputTokens: &explicitLarge,
		Reasoning:       &ResponsesReasoning{Effort: "max"},
	})
	require.NoError(t, err)
	require.Equal(t, 128000, claudeLarge.MaxTokens)
}

func TestEnsureMaxTokensAboveThinkingBudgetIgnoresNonEnabledThinking(t *testing.T) {
	adaptive := &AnthropicRequest{MaxTokens: 8192, Thinking: &AnthropicThinking{Type: "adaptive", BudgetTokens: 10240}}
	ensureMaxTokensAboveThinkingBudget(adaptive)
	require.Equal(t, 8192, adaptive.MaxTokens)

	ensureMaxTokensAboveThinkingBudget(nil)
	noThinking := &AnthropicRequest{MaxTokens: 100}
	ensureMaxTokensAboveThinkingBudget(noThinking)
	require.Equal(t, 100, noThinking.MaxTokens)
}
