package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsMissingThoughtSignatureError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "exact gemini message",
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"Function call is missing a thought_signature in functionCall parts."}}`,
			want: true,
		},
		{
			name: "uppercase missing a thought_signature",
			body: `MISSING A THOUGHT_SIGNATURE`,
			want: true,
		},
		{
			name: "thought_signature and functionCall combination",
			body: `{"error":{"message":"Invalid thought_signature on functionCall turn"}}`,
			want: true,
		},
		{
			name: "claude thinking block signature error does not match",
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid signature in thinking block"}}`,
			want: false,
		},
		{
			name: "empty body",
			body: "",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isMissingThoughtSignatureError([]byte(tc.body)))
		})
	}
}

func TestIsTooManyFunctionDeclarationsError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "at most 512 function declarations",
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"Request can have at most 512 function declarations, got 907"}}`,
			want: true,
		},
		{
			name: "function_declarations and 512",
			body: `{"error":{"message":"tools[0].function_declarations: must contain <= 512 items"}}`,
			want: true,
		},
		{
			name: "unrelated 400 error",
			body: `{"error":{"message":"max_tokens must be positive"}}`,
			want: false,
		},
		{
			name: "empty body",
			body: "",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isTooManyFunctionDeclarationsError([]byte(tc.body)))
		})
	}
}

func TestFilterAndCapClaudeTools_DeferLoadingAndToolReferenceReveal(t *testing.T) {
	t.Parallel()

	tools := []any{
		map[string]any{"type": "web_search_20250305", "name": "web_search"},
		map[string]any{"name": "Read", "input_schema": map[string]any{"type": "object"}},
		map[string]any{"name": "mcp__unrevealed_top", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
		map[string]any{
			"type": "custom",
			"name": "mcp__unrevealed_custom",
			"custom": map[string]any{
				"defer_loading": true,
				"input_schema":  map[string]any{"type": "object"},
			},
		},
		map[string]any{"name": "mcp__revealed_direct", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
		map[string]any{"name": "mcp__revealed_nested_tool_name", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
		map[string]any{
			"type": "custom",
			"name": "mcp__revealed_nested_name",
			"custom": map[string]any{
				"defer_loading": true,
				"input_schema":  map[string]any{"type": "object"},
			},
		},
		map[string]any{"name": "mcp__history_used", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
		map[string]any{"name": "mcp__forced_choice", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
		// Duplicate of Read must be deduplicated (first wins)
		map[string]any{"name": "Read", "description": "duplicate"},
		nil,
	}

	messages := []any{
		map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "mcp__history_used"},
				map[string]any{"type": "tool_reference", "tool_name": "mcp__revealed_direct"},
			},
		},
		map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{
					"type":        "tool_result",
					"tool_use_id": "tu_1",
					"content": []any{
						map[string]any{"type": "tool_reference", "tool_name": "mcp__revealed_nested_tool_name"},
						map[string]any{"type": "tool_reference", "name": "mcp__revealed_nested_name"},
					},
				},
			},
		},
	}

	toolChoice := map[string]any{"type": "tool", "name": "mcp__forced_choice"}

	kept, truncated := filterAndCapClaudeTools(tools, messages, toolChoice, MaxGeminiFunctionDeclarations)
	require.Equal(t, 0, truncated, "lossless defer_loading filter and dedup must not count as truncated")

	var keptNames []string
	hasWebSearch := false
	hasNil := false
	for _, item := range kept {
		if item == nil {
			hasNil = true
			continue
		}
		tm := item.(map[string]any)
		if tp, _ := tm["type"].(string); strings.HasPrefix(tp, "web_search") {
			hasWebSearch = true
			continue
		}
		keptNames = append(keptNames, extractClaudeToolName(tm))
		if extractClaudeToolName(tm) == "Read" {
			require.NotEqual(t, "duplicate", tm["description"], "first occurrence must win on deduplication")
		}
	}

	require.True(t, hasWebSearch, "non-function web_search tool must be preserved")
	require.True(t, hasNil, "nil non-function entry must be preserved without counting")
	require.Equal(t, []string{
		"Read",
		"mcp__revealed_direct",
		"mcp__revealed_nested_tool_name",
		"mcp__revealed_nested_name",
		"mcp__history_used",
		"mcp__forced_choice",
	}, keptNames)
}

func TestFilterAndCapClaudeTools_907ToolsDeterministicallyCappedTo512(t *testing.T) {
	t.Parallel()

	// Build 907 function tools + 1 non-function web_search tool:
	// - 10 non-MCP tools
	// - 897 MCP tools (in reverse alphabetical order to prove lexicographical MCP selection)
	// Among the late MCP tools (which would otherwise be dropped):
	// - mcp__zzz_forced is forced by tool_choice (Tier 0)
	// - mcp__zzz_hist_use is referenced by historical tool_use (Tier 1)
	// - mcp__zzz_revealed is revealed by tool_reference (Tier 1)
	tools := make([]any, 0, 908)
	tools = append(tools, map[string]any{"type": "web_search_20250305", "name": "web_search"})

	nonMCPNames := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("BuiltinTool_%02d", i)
		nonMCPNames = append(nonMCPNames, name)
		tools = append(tools, map[string]any{"name": name, "input_schema": map[string]any{"type": "object"}})
	}

	// Add 894 regular MCP tools in reverse order: mcp__srv_0893 down to mcp__srv_0000
	for i := 893; i >= 0; i-- {
		name := fmt.Sprintf("mcp__srv_%04d", i)
		tools = append(tools, map[string]any{"name": name, "input_schema": map[string]any{"type": "object"}})
	}

	// Add 3 alphabetically-last MCP tools at the tail
	tools = append(tools,
		map[string]any{"name": "mcp__zzz_revealed", "input_schema": map[string]any{"type": "object"}},
		map[string]any{"name": "mcp__zzz_hist_use", "input_schema": map[string]any{"type": "object"}},
		map[string]any{"name": "mcp__zzz_forced", "input_schema": map[string]any{"type": "object"}},
	)
	require.Len(t, tools, 908) // 1 web_search + 907 function tools

	messages := []any{
		map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "mcp__zzz_hist_use"},
			},
		},
		map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{
					"type":        "tool_result",
					"tool_use_id": "tu_1",
					"content": []any{
						map[string]any{"type": "tool_reference", "tool_name": "mcp__zzz_revealed"},
					},
				},
			},
		},
	}
	toolChoice := map[string]any{"type": "tool", "name": "mcp__zzz_forced"}

	kept, truncated := filterAndCapClaudeTools(tools, messages, toolChoice, MaxGeminiFunctionDeclarations)
	require.Equal(t, 907-512, truncated)
	require.Len(t, kept, 513, "1 non-function web_search + 512 function tools")

	// Verify web_search stays at index 0
	require.Equal(t, "web_search_20250305", kept[0].(map[string]any)["type"])

	keptFuncNames := make([]string, 0, 512)
	keptSet := make(map[string]bool, 512)
	for _, item := range kept[1:] {
		name := extractClaudeToolName(item.(map[string]any))
		keptFuncNames = append(keptFuncNames, name)
		keptSet[name] = true
	}
	require.Len(t, keptFuncNames, 512)

	// Tier 0 & Tier 1 must all be present
	require.True(t, keptSet["mcp__zzz_forced"], "Tier 0 tool_choice tool must be kept")
	require.True(t, keptSet["mcp__zzz_hist_use"], "Tier 1 historical tool_use tool must be kept")
	require.True(t, keptSet["mcp__zzz_revealed"], "Tier 1 tool_reference tool must be kept")

	// Tier 2: all 10 non-MCP tools must be kept in original order at the beginning
	require.Equal(t, nonMCPNames, keptFuncNames[:10])

	// Remaining 512 - 10 - 3 = 499 slots must be the lexicographically smallest MCP tools:
	// mcp__srv_0000 .. mcp__srv_0498 (emitted in original relative order, i.e., descending here).
	for i := 0; i < 499; i++ {
		want := fmt.Sprintf("mcp__srv_%04d", i)
		require.True(t, keptSet[want], "expected lexicographically smallest MCP tool %s to be kept", want)
	}
	for i := 499; i <= 893; i++ {
		dropped := fmt.Sprintf("mcp__srv_%04d", i)
		require.False(t, keptSet[dropped], "expected higher-sorted MCP tool %s to be dropped", dropped)
	}

	// Verify original relative order is preserved among kept MCP tools:
	// mcp__srv_0498 appears before mcp__srv_0000, followed by the 3 tail tools in original order.
	require.Equal(t, "mcp__srv_0498", keptFuncNames[10])
	require.Equal(t, "mcp__srv_0000", keptFuncNames[10+498])
	require.Equal(t, []string{"mcp__zzz_revealed", "mcp__zzz_hist_use", "mcp__zzz_forced"}, keptFuncNames[509:])

	// Determinism check: running again produces identical order.
	kept2, truncated2 := filterAndCapClaudeTools(tools, messages, toolChoice, MaxGeminiFunctionDeclarations)
	require.Equal(t, truncated, truncated2)
	require.Equal(t, kept, kept2)
}

func TestPruneClaudeRequestBodyTools(t *testing.T) {
	t.Parallel()

	// Case 1: Under limit and no deferred tools -> unchanged.
	smallBody, err := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5",
		"tools": []any{
			map[string]any{"name": "Read"},
			map[string]any{"name": "Write"},
		},
	})
	require.NoError(t, err)
	pruned, truncated, changed := pruneClaudeRequestBodyTools(smallBody, MaxGeminiFunctionDeclarations)
	require.False(t, changed)
	require.Equal(t, 0, truncated)
	require.Equal(t, smallBody, pruned)

	// Case 2: Over limit -> pruned and marshaled back cleanly.
	bigTools := make([]any, 0, 520)
	for i := 0; i < 520; i++ {
		bigTools = append(bigTools, map[string]any{"name": fmt.Sprintf("mcp__t_%04d", i)})
	}
	bigBody, err := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 1024,
		"tools":      bigTools,
	})
	require.NoError(t, err)

	pruned, truncated, changed = pruneClaudeRequestBodyTools(bigBody, MaxGeminiFunctionDeclarations)
	require.True(t, changed)
	require.Equal(t, 8, truncated)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(pruned, &decoded))
	require.Equal(t, "claude-sonnet-4-5", decoded["model"])
	require.Len(t, decoded["tools"].([]any), MaxGeminiFunctionDeclarations)
}
