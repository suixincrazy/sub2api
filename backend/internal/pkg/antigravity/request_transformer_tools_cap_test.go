package antigravity

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseToolResultContent_ToolReference(t *testing.T) {
	t.Parallel()

	t.Run("renders tool_name and name fallback alongside text", func(t *testing.T) {
		raw := json.RawMessage(`[
			{"type":"text","text":"Loaded tools:"},
			{"type":"tool_reference","tool_name":"mcp__craft__open"},
			{"type":"tool_reference","name":"mcp__legacy__fallback"},
			{"type":"tool_reference"}
		]`)
		got := parseToolResultContent(raw, false)
		want := "Loaded tools:\n[tool_reference: mcp__craft__open]\n[tool_reference: mcp__legacy__fallback]"
		require.Equal(t, want, got)
	})

	t.Run("tool_reference only does not fall back to empty message", func(t *testing.T) {
		raw := json.RawMessage(`[{"type":"tool_reference","tool_name":"mcp__foo__bar"}]`)
		got := parseToolResultContent(raw, false)
		require.Equal(t, "[tool_reference: mcp__foo__bar]", got)
	})
}

func TestTransformClaudeToGemini_DeferLoadingRevealAndDedupe(t *testing.T) {
	t.Parallel()

	reqJSON := `{
		"model": "claude-sonnet-4-5",
		"tool_choice": {"type": "tool", "name": "mcp__forced__tool"},
		"messages": [
			{
				"role": "user",
				"content": "find and run tools"
			},
			{
				"role": "assistant",
				"content": [
					{"type": "tool_use", "id": "tu_search", "name": "ToolSearch", "input": {"query": "open"}},
					{"type": "tool_use", "id": "tu_hist", "name": "mcp__history__tool", "input": {}}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "tu_search",
						"content": [
							{"type": "tool_reference", "tool_name": "mcp__revealed__top"},
							{"type": "tool_reference", "name": "mcp__revealed__custom"}
						]
					},
					{
						"type": "tool_result",
						"tool_use_id": "tu_hist",
						"content": "ok"
					}
				]
			}
		],
		"tools": [
			{
				"name": "ToolSearch",
				"description": "first ToolSearch",
				"input_schema": {"type": "object"}
			},
			{
				"name": "ToolSearch",
				"description": "duplicate ToolSearch",
				"input_schema": {"type": "object"}
			},
			{
				"name": "mcp__hidden__top",
				"description": "deferred and unused",
				"defer_loading": true,
				"input_schema": {"type": "object"}
			},
			{
				"type": "custom",
				"name": "mcp__hidden__custom",
				"custom": {
					"description": "custom deferred and unused",
					"defer_loading": true,
					"input_schema": {"type": "object"}
				}
			},
			{
				"name": "mcp__revealed__top",
				"description": "revealed via tool_reference.tool_name",
				"defer_loading": true,
				"input_schema": {"type": "object"}
			},
			{
				"type": "custom",
				"name": "mcp__revealed__custom",
				"custom": {
					"description": "revealed via tool_reference.name",
					"defer_loading": true,
					"input_schema": {"type": "object"}
				}
			},
			{
				"name": "mcp__history__tool",
				"description": "used in historical tool_use",
				"defer_loading": true,
				"input_schema": {"type": "object"}
			},
			{
				"name": "mcp__forced__tool",
				"description": "forced via tool_choice",
				"defer_loading": true,
				"input_schema": {"type": "object"}
			}
		]
	}`

	var req ClaudeRequest
	require.NoError(t, json.Unmarshal([]byte(reqJSON), &req))

	body, err := TransformClaudeToGemini(&req, "proj-1", "gemini-2.5-flash")
	require.NoError(t, err)

	var v1 V1InternalRequest
	require.NoError(t, json.Unmarshal(body, &v1))

	require.Len(t, v1.Request.Tools, 1)
	decls := v1.Request.Tools[0].FunctionDeclarations
	names := make([]string, len(decls))
	for i, d := range decls {
		names[i] = d.Name
	}
	require.Equal(t, []string{
		"ToolSearch",
		"mcp__revealed__top",
		"mcp__revealed__custom",
		"mcp__history__tool",
		"mcp__forced__tool",
	}, names)
	require.Equal(t, "first ToolSearch", decls[0].Description)

	// Verify tool_reference blocks in tool_result were rendered in Gemini functionResponse.
	var foundSearchResp bool
	for _, c := range v1.Request.Contents {
		for _, p := range c.Parts {
			if p.FunctionResponse != nil && p.FunctionResponse.ID == "tu_search" {
				foundSearchResp = true
				require.Equal(t,
					"[tool_reference: mcp__revealed__top]\n[tool_reference: mcp__revealed__custom]",
					p.FunctionResponse.Response["result"],
				)
			}
		}
	}
	require.True(t, foundSearchResp, "expected ToolSearch functionResponse in transformed contents")
}

func TestBuildToolsForRequest_CapOver512PriorityAndOrder(t *testing.T) {
	t.Parallel()

	// Build 600 tools in a deliberate non-lexicographical order:
	// - 540 MCP tools (named in reverse order z..a so lexicographical selection differs from input order)
	// - 57 non-MCP tools interleaved
	// - 1 revealed MCP tool near the end (lexicographically largest)
	// - 1 historical tool_use MCP tool near the end (lexicographically largest)
	// - 1 tool_choice forced MCP tool at the very end (lexicographically largest)
	// Total = 600 tools.
	var tools []ClaudeTool
	var allMCPNames []string

	nonMCPCount := 57
	mcpCount := 540
	nonMCPAdded := 0
	for i := 0; i < mcpCount; i++ {
		if i%10 == 0 && nonMCPAdded < nonMCPCount {
			tools = append(tools, ClaudeTool{
				Name:        fmt.Sprintf("core_tool_%03d", nonMCPAdded),
				InputSchema: map[string]any{"type": "object"},
			})
			nonMCPAdded++
		}
		// Reverse index so input order is descending while lexicographical order is ascending.
		rev := mcpCount - 1 - i
		mcpName := fmt.Sprintf("mcp__srv__t%04d", rev)
		allMCPNames = append(allMCPNames, mcpName)
		tools = append(tools, ClaudeTool{
			Name:        mcpName,
			InputSchema: map[string]any{"type": "object"},
		})
	}
	for nonMCPAdded < nonMCPCount {
		tools = append(tools, ClaudeTool{
			Name:        fmt.Sprintf("core_tool_%03d", nonMCPAdded),
			InputSchema: map[string]any{"type": "object"},
		})
		nonMCPAdded++
	}

	revealedTool := "mcp__zzz__revealed"
	historyTool := "mcp__zzz__history"
	forcedTool := "mcp__zzz__forced"
	tools = append(tools,
		ClaudeTool{Name: revealedTool, InputSchema: map[string]any{"type": "object"}},
		ClaudeTool{Name: historyTool, InputSchema: map[string]any{"type": "object"}},
		ClaudeTool{Name: forcedTool, InputSchema: map[string]any{"type": "object"}},
	)
	require.Len(t, tools, 600)

	req := &ClaudeRequest{
		ToolChoice: json.RawMessage(`{"type":"tool","name":"mcp__zzz__forced"}`),
		Messages: []ClaudeMessage{
			{
				Role: "assistant",
				Content: json.RawMessage(`[
					{"type":"tool_use","id":"id1","name":"mcp__zzz__history","input":{}},
					{"type":"tool_use","id":"id2","name":"ToolSearch","input":{}}
				]`),
			},
			{
				Role: "user",
				Content: json.RawMessage(`[
					{"type":"tool_result","tool_use_id":"id2","content":[{"type":"tool_reference","tool_name":"mcp__zzz__revealed"}]}
				]`),
			},
		},
		Tools: tools,
	}

	result := buildToolsForRequest(req)
	require.Len(t, result, 1)
	decls := result[0].FunctionDeclarations
	require.Len(t, decls, maxAntigravityFunctionDeclarations)

	// Build expected kept set:
	// Priority 1: forcedTool (1)
	// Priority 2: historyTool + revealedTool (2)
	// Priority 3: all 57 non-MCP tools (57)
	// Priority 4: first (512 - 1 - 2 - 57 = 452) MCP tools sorted lexicographically
	expectedSet := map[string]bool{
		forcedTool:   true,
		historyTool:  true,
		revealedTool: true,
	}
	for i := 0; i < nonMCPCount; i++ {
		expectedSet[fmt.Sprintf("core_tool_%03d", i)] = true
	}
	sort.Strings(allMCPNames)
	remainingSlots := maxAntigravityFunctionDeclarations - len(expectedSet)
	require.Equal(t, 452, remainingSlots)
	for i := 0; i < remainingSlots; i++ {
		expectedSet[allMCPNames[i]] = true
	}

	// Expected output must preserve original relative order from req.Tools.
	var expectedOrder []string
	for _, tool := range tools {
		if expectedSet[tool.Name] {
			expectedOrder = append(expectedOrder, tool.Name)
		}
	}
	require.Len(t, expectedOrder, maxAntigravityFunctionDeclarations)

	gotOrder := make([]string, len(decls))
	for i, d := range decls {
		gotOrder[i] = d.Name
	}
	require.Equal(t, expectedOrder, gotOrder)

	// Confirm dropped MCP tools are indeed the lexicographically largest ones.
	keptMap := make(map[string]bool, len(gotOrder))
	for _, n := range gotOrder {
		keptMap[n] = true
	}
	for i := remainingSlots; i < len(allMCPNames); i++ {
		require.False(t, keptMap[allMCPNames[i]], "expected %s to be dropped", allMCPNames[i])
	}
}

func TestBuildToolsForRequest_CapOver512NonMCPOriginalOrder(t *testing.T) {
	t.Parallel()

	// 550 non-MCP tools named in reverse lexicographical order, plus 1 forced and 1 referenced at the end.
	var tools []ClaudeTool
	for i := 0; i < 548; i++ {
		tools = append(tools, ClaudeTool{
			Name:        fmt.Sprintf("tool_%04d", 9999-i),
			InputSchema: map[string]any{"type": "object"},
		})
	}
	tools = append(tools,
		ClaudeTool{Name: "late_history_tool", InputSchema: map[string]any{"type": "object"}},
		ClaudeTool{Name: "late_forced_tool", InputSchema: map[string]any{"type": "object"}},
	)

	req := &ClaudeRequest{
		ToolChoice: json.RawMessage(`{"type":"tool","name":"late_forced_tool"}`),
		Messages: []ClaudeMessage{
			{
				Role:    "assistant",
				Content: json.RawMessage(`[{"type":"tool_use","id":"h1","name":"late_history_tool","input":{}}]`),
			},
		},
		Tools: tools,
	}

	result := buildToolsForRequest(req)
	require.Len(t, result, 1)
	decls := result[0].FunctionDeclarations
	require.Len(t, decls, maxAntigravityFunctionDeclarations)

	// First 510 non-MCP tools in original order + late_history_tool + late_forced_tool.
	for i := 0; i < 510; i++ {
		require.Equal(t, tools[i].Name, decls[i].Name)
	}
	require.Equal(t, "late_history_tool", decls[510].Name)
	require.Equal(t, "late_forced_tool", decls[511].Name)
}

func TestBuildToolsForRequest_UnderOrEqual512Lossless(t *testing.T) {
	t.Parallel()

	tools := make([]ClaudeTool, 0, maxAntigravityFunctionDeclarations)
	for i := 0; i < maxAntigravityFunctionDeclarations; i++ {
		prefix := "tool_"
		if i%2 == 0 {
			prefix = "mcp__srv__"
		}
		// Reverse numbering so any accidental sorting would be caught immediately.
		name := fmt.Sprintf("%s%04d", prefix, maxAntigravityFunctionDeclarations-i)
		tools = append(tools, ClaudeTool{
			Name:        name,
			Description: fmt.Sprintf("desc-%d", i),
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"x": map[string]any{"type": "string"}},
			},
		})
	}

	result := buildToolsForRequest(&ClaudeRequest{Tools: tools})
	require.Len(t, result, 1)
	decls := result[0].FunctionDeclarations
	require.Len(t, decls, maxAntigravityFunctionDeclarations)

	for i, tool := range tools {
		require.Equal(t, tool.Name, decls[i].Name)
		require.Equal(t, tool.Description, decls[i].Description)
		if i%2 == 0 {
			require.True(t, strings.HasPrefix(decls[i].Name, "mcp__"))
		}
	}
}
