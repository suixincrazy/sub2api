//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/tidwall/gjson"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAdaptResponsesClientToolsForAnthropic_FlattensNamespace(t *testing.T) {
	t.Parallel()

	body := []byte(`{
		"model":"claude-fable-5",
		"input":[{"type":"function_call","call_id":"call_1","namespace":"codex_app","name":"read_thread","arguments":"{}"}],
		"tools":[{"type":"namespace","name":"codex_app","tools":[{"type":"function","name":"read_thread","description":"Read a task","parameters":{"type":"object","properties":{}}}]}]
	}`)

	adapted, mapping, err := adaptResponsesClientToolsForAnthropic(body)
	require.NoError(t, err)
	require.Equal(t, apicompat.ResponsesNamespaceName{Namespace: "codex_app", Name: "read_thread"}, mapping.NamespaceTools["codex_app__read_thread"])

	var request map[string]any
	require.NoError(t, json.Unmarshal(adapted, &request))
	tools := request["tools"].([]any)
	require.Len(t, tools, 1)
	tool := tools[0].(map[string]any)
	require.Equal(t, "function", tool["type"])
	require.Equal(t, "codex_app__read_thread", tool["name"])

	input := request["input"].([]any)
	call := input[0].(map[string]any)
	require.Equal(t, "codex_app__read_thread", call["name"])
	require.NotContains(t, call, "namespace")
}

func TestAdaptResponsesClientToolsForAnthropic_LiftsAdditionalTools(t *testing.T) {
	body := []byte(`{
		"model":"claude-fable-5",
		"input":[
			{"type":"additional_tools","tools":[
				{"type":"custom","name":"exec","description":"Run a command"},
				{"type":"namespace","name":"codex_app","tools":[
					{"type":"function","name":"read_thread","parameters":{"type":"object"}}
				]}
			]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"inspect"}]}
		]
	}`)

	adapted, mapping, err := adaptResponsesClientToolsForAnthropic(body)
	require.NoError(t, err)
	require.True(t, mapping.CustomTools["exec"])
	require.Equal(t, apicompat.ResponsesNamespaceName{Namespace: "codex_app", Name: "read_thread"}, mapping.NamespaceTools["codex_app__read_thread"])

	var request map[string]any
	require.NoError(t, json.Unmarshal(adapted, &request))
	tools := request["tools"].([]any)
	require.Len(t, tools, 2)
	require.Equal(t, "function", tools[0].(map[string]any)["type"])
	require.Equal(t, "codex_app__read_thread", tools[1].(map[string]any)["name"])

	input := request["input"].([]any)
	require.Len(t, input, 1)
	require.Equal(t, "message", input[0].(map[string]any)["type"])
}

// Codex 的 codex_app 工具（如 automation_update）把 parameters 根节点声明成对象
// 联合；Responses→Anthropic 转换后 input_schema 顶部不能再出现联合关键字。
func TestAdaptResponsesClientToolsForAnthropic_FlattensRootUnionSchema(t *testing.T) {
	t.Parallel()

	body := []byte(`{
		"model":"claude-opus-5",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"create an automation"}]}],
		"tools":[{"type":"namespace","name":"codex_app","tools":[{
			"type":"function",
			"name":"automation_update",
			"description":"Create, update, view, or delete recurring automations",
			"parameters":{"oneOf":[
				{"type":"object","properties":{"mode":{"enum":["view"]},"id":{"type":"string"}},"required":["mode","id"]},
				{"type":"object","properties":{"mode":{"enum":["update"]},"id":{"type":"string"}},"required":["mode","id"]}
			]}
		}]}]
	}`)

	adapted, _, err := adaptResponsesClientToolsForAnthropic(body)
	require.NoError(t, err)

	var responsesReq apicompat.ResponsesRequest
	require.NoError(t, json.Unmarshal(adapted, &responsesReq))

	claudeReq, err := apicompat.ResponsesToAnthropicRequest(&responsesReq)
	require.NoError(t, err)
	require.Len(t, claudeReq.Tools, 1)

	tool := claudeReq.Tools[0]
	require.Equal(t, "codex_app__automation_update", tool.Name)

	var schema map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(tool.InputSchema, &schema))
	require.JSONEq(t, `"object"`, string(schema["type"]))
	require.NotContains(t, schema, "oneOf")
	require.NotContains(t, schema, "anyOf")
	require.NotContains(t, schema, "allOf")
	require.JSONEq(t, `["mode","id"]`, string(schema["required"]))

	wire, err := json.Marshal(tool)
	require.NoError(t, err)
	require.NotContains(t, string(wire), `"input_schema":{"oneOf"`)
	require.NotContains(t, string(wire), `"input_schema":{"anyOf"`)
	require.NotContains(t, string(wire), `"input_schema":{"allOf"`)
}

func namespaceToolAnthropicStream() string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_namespace","type":"message","role":"assistant","content":[],"model":"claude-fable-5","stop_reason":"","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_namespace","name":"codex_app__read_thread","input":{"thread_id":"123"}}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
}

func namespaceToolMapping() apicompat.ResponsesClientToolMapping {
	return apicompat.ResponsesClientToolMapping{NamespaceTools: map[string]apicompat.ResponsesNamespaceName{
		"codex_app__read_thread": {Namespace: "codex_app", Name: "read_thread"},
	}}
}

func TestHandleResponsesBufferedStreamingResponse_RestoresNamespaceTool(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(namespaceToolAnthropicStream()))}

	svc := &GatewayService{}
	_, err := svc.handleResponsesBufferedStreamingResponse(resp, c, "claude-fable-5", "claude-fable-5", nil, time.Now(), namespaceToolMapping())
	require.NoError(t, err)
	require.Contains(t, rec.Body.String(), `"type":"function_call"`)
	require.Contains(t, rec.Body.String(), `"name":"read_thread"`)
	require.Contains(t, rec.Body.String(), `"namespace":"codex_app"`)
	require.NotContains(t, rec.Body.String(), `"name":"codex_app__read_thread"`)
}

func TestHandleResponsesBufferedStreamingResponse_ToolArgumentsAreValidJSON(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(toolAnthropicSSEStream()))}

	_, err := (&GatewayService{}).handleResponsesBufferedStreamingResponse(resp, c, "claude-fable-5", "claude-fable-5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)

	var body struct {
		Output []struct {
			Type      string `json:"type"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Output, 1)
	require.Equal(t, "function_call", body.Output[0].Type)
	require.JSONEq(t, `{"query":"status"}`, body.Output[0].Arguments)
}

func TestAppendRawJSON_EmptyObjectPlaceholder(t *testing.T) {
	t.Parallel()

	fragment := `{"query":"status"}`
	require.JSONEq(t, fragment, string(appendRawJSON(json.RawMessage("{ \n\t }"), fragment)))
	require.Equal(t, `{"existing":true}{"query":"status"}`, string(appendRawJSON(json.RawMessage(`{"existing":true}`), fragment)))
}

func TestHandleResponsesStreamingResponse_RestoresNamespaceTool(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(namespaceToolAnthropicStream()))}

	svc := &GatewayService{}
	_, err := svc.handleResponsesStreamingResponse(resp, c, "claude-fable-5", "claude-fable-5", nil, time.Now(), namespaceToolMapping())
	require.NoError(t, err)
	require.Contains(t, rec.Body.String(), `response.output_item.added`)
	require.Contains(t, rec.Body.String(), `"name":"read_thread"`)
	require.Contains(t, rec.Body.String(), `"namespace":"codex_app"`)
	require.NotContains(t, rec.Body.String(), `"name":"codex_app__read_thread"`)
}

func TestExtractResponsesReasoningEffortFromBody(t *testing.T) {
	t.Parallel()

	got := ExtractResponsesReasoningEffortFromBody([]byte(`{"model":"claude-sonnet-4.5","reasoning":{"effort":"HIGH"}}`))
	require.NotNil(t, got)
	require.Equal(t, "high", *got)

	maxGot := ExtractResponsesReasoningEffortFromBody([]byte(`{"model":"deepseek-v4-pro","reasoning":{"effort":"max"}}`))
	require.NotNil(t, maxGot)
	require.Equal(t, "max", *maxGot)

	mappedMax := ExtractResponsesReasoningEffortFromBody(
		[]byte(`{"model":"public-alias","reasoning":{"effort":"max"}}`),
		"provider/glm-5.2",
		"public-alias",
	)
	require.NotNil(t, mappedMax)
	require.Equal(t, "max", *mappedMax)

	legacyMax := ExtractResponsesReasoningEffortFromBody([]byte(`{"model":"gpt-5.5","reasoning":{"effort":"max"}}`))
	require.NotNil(t, legacyMax)
	require.Equal(t, "xhigh", *legacyMax)

	require.Nil(t, ExtractResponsesReasoningEffortFromBody([]byte(`{"model":"claude-sonnet-4.5"}`)))
}

func TestHandleResponsesBufferedStreamingResponse_PreservesMessageStartCacheUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_buffered"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","stop_reason":"","usage":{"input_tokens":12,"cache_read_input_tokens":9,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3}}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hello"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
			``,
		}, "\n"))),
	}

	svc := &GatewayService{}
	result, err := svc.handleResponsesBufferedStreamingResponse(resp, c, "claude-sonnet-4.5", "claude-sonnet-4.5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 12, result.Usage.InputTokens)
	require.Equal(t, 7, result.Usage.OutputTokens)
	require.Equal(t, 9, result.Usage.CacheReadInputTokens)
	require.Equal(t, 5, result.Usage.CacheCreationInputTokens)
	require.Equal(t, 2, result.Usage.CacheCreation5mTokens)
	require.Equal(t, 3, result.Usage.CacheCreation1hTokens)
	require.Contains(t, rec.Body.String(), `"cached_tokens":9`)
}

func TestHandleResponsesStreamingResponse_PreservesMessageStartCacheUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_stream"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","stop_reason":"","usage":{"input_tokens":20,"cache_read_input_tokens":11,"cache_creation_input_tokens":4}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hello"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n"))),
	}

	svc := &GatewayService{}
	result, err := svc.handleResponsesStreamingResponse(resp, c, "claude-sonnet-4.5", "claude-sonnet-4.5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 20, result.Usage.InputTokens)
	require.Equal(t, 8, result.Usage.OutputTokens)
	require.Equal(t, 11, result.Usage.CacheReadInputTokens)
	require.Equal(t, 4, result.Usage.CacheCreationInputTokens)
	require.Contains(t, rec.Body.String(), `response.completed`)
}

func TestHandleResponsesStreamingResponse_NormalizesTerminalUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name              string
		startUsage        string
		deltaUsage        string
		wantInput         int
		wantOutput        int
		wantCached        int
		wantCacheCreation int
	}{
		{
			name:       "cache_read_input_tokens full cache",
			startUsage: `"input_tokens":173306,"prompt_tokens":173306`,
			deltaUsage: `"input_tokens":0,"output_tokens":8,"prompt_tokens":173306,"cache_read_input_tokens":173306`,
			wantOutput: 8,
			wantCached: 173306,
		},
		{
			name:       "cached_tokens full cache",
			startUsage: `"input_tokens":173306,"prompt_tokens":173306`,
			deltaUsage: `"input_tokens":0,"output_tokens":8,"prompt_tokens":173306,"cached_tokens":173306`,
			wantOutput: 8,
			wantCached: 173306,
		},
		{
			name:       "prompt_tokens_details full cache",
			startUsage: `"input_tokens":173306,"prompt_tokens":173306`,
			deltaUsage: `"input_tokens":0,"output_tokens":8,"prompt_tokens":173306,"prompt_tokens_details":{"cached_tokens":173306}`,
			wantOutput: 8,
			wantCached: 173306,
		},
		{
			name:       "DeepSeek input total with hit and miss buckets",
			startUsage: `"input_tokens":0`,
			deltaUsage: `"input_tokens":1200,"output_tokens":30,"prompt_cache_hit_tokens":800,"prompt_cache_miss_tokens":400`,
			wantInput:  400,
			wantOutput: 30,
			wantCached: 800,
		},
		{
			name:       "OpenAI prompt total with cached details",
			startUsage: `"input_tokens":0`,
			deltaUsage: `"prompt_tokens":1200,"output_tokens":30,"prompt_tokens_details":{"cached_tokens":800}`,
			wantInput:  400,
			wantOutput: 30,
			wantCached: 800,
		},
		{
			name:              "cache creation only without prompt total or miss bucket keeps independent input",
			startUsage:        `"input_tokens":1200`,
			deltaUsage:        `"input_tokens":0,"output_tokens":30,"cache_creation_input_tokens":800`,
			wantInput:         1200,
			wantOutput:        30,
			wantCacheCreation: 800,
		},
		{
			name:       "explicit aggregate caps contradictory TTL breakdown",
			startUsage: `"input_tokens":10,"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_1h_input_tokens":200}`,
			deltaUsage: `"output_tokens":7,"cache_creation":{"ephemeral_1h_input_tokens":200}`,
			wantInput:  10, wantOutput: 7, wantCacheCreation: 100,
		},
		{
			name:       "explicit zero falls back to TTL breakdown",
			startUsage: `"input_tokens":10,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_1h_input_tokens":200}`,
			deltaUsage: `"output_tokens":7,"cache_creation":{"ephemeral_1h_input_tokens":200}`,
			wantInput:  10, wantOutput: 7, wantCacheCreation: 200,
		},
		{
			name:       "null aggregate and TTL preserve partial snapshots",
			startUsage: `"input_tokens":10,"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":null}`,
			deltaUsage: `"output_tokens":7,"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_5m_input_tokens":null,"ephemeral_1h_input_tokens":30}`,
			wantInput:  10, wantOutput: 7, wantCacheCreation: 50,
		},
		{
			name:       "null does not clear explicit aggregate zero",
			startUsage: `"input_tokens":10,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_1h_input_tokens":200}`,
			deltaUsage: `"output_tokens":7,"cache_creation_input_tokens":null,"cache_creation":{"ephemeral_1h_input_tokens":null}`,
			wantInput:  10, wantOutput: 7, wantCacheCreation: 200,
		},
		{
			name:       "zero placeholders preserve normalized prompt total",
			startUsage: `"input_tokens":100,"prompt_tokens":100,"cache_read_input_tokens":30,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":20}`,
			deltaUsage: `"input_tokens":0,"output_tokens":7,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_1h_input_tokens":10}`,
			wantInput:  40, wantOutput: 7, wantCached: 30, wantCacheCreation: 30,
		},
	}

	for _, tt := range tests {
		for _, terminal := range []string{"message_stop", "eof"} {
			t.Run(tt.name+"/"+terminal, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				lines := []string{
					`event: message_start`,
					`data: {"type":"message_start","message":{"id":"msg_usage","type":"message","role":"assistant","content":[],"model":"k3","stop_reason":"","usage":{` + tt.startUsage + `}}}`,
					``,
					`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`, ``,
					`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`, ``,
					`data: {"type":"content_block_stop","index":0}`, ``,
					`event: message_delta`,
					`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{` + tt.deltaUsage + `}}`,
					``,
				}
				if terminal == "message_stop" {
					lines = append(lines, `event: message_stop`, `data: {"type":"message_stop"}`, ``)
				}
				resp := &http.Response{Body: io.NopCloser(strings.NewReader(strings.Join(lines, "\n")))}

				result, err := (&GatewayService{}).handleResponsesStreamingResponse(resp, c, "k3", "k3", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
				require.NoError(t, err)
				require.Equal(t, tt.wantInput, result.Usage.InputTokens)
				require.Equal(t, tt.wantCached, result.Usage.CacheReadInputTokens)
				require.Equal(t, tt.wantCacheCreation, result.Usage.CacheCreationInputTokens)

				var completed apicompat.ResponsesStreamEvent
				for _, line := range strings.Split(rec.Body.String(), "\n") {
					if !strings.HasPrefix(line, "data: ") {
						continue
					}
					var event apicompat.ResponsesStreamEvent
					require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event))
					if event.Type == "response.completed" {
						completed = event
					}
				}
				require.NotNil(t, completed.Response)
				require.NotNil(t, completed.Response.Usage)
				require.Equal(t, tt.wantInput+tt.wantCached+tt.wantCacheCreation, completed.Response.Usage.InputTokens)
				require.Equal(t, tt.wantOutput, completed.Response.Usage.OutputTokens)
				require.Equal(t, completed.Response.Usage.InputTokens+tt.wantOutput, completed.Response.Usage.TotalTokens)
				require.Equal(t, tt.wantCacheCreation, completed.Response.Usage.CacheCreationInputTokens)
				if tt.wantCached == 0 {
					require.Nil(t, completed.Response.Usage.InputTokensDetails)
				} else {
					require.Equal(t, tt.wantCached, completed.Response.Usage.InputTokensDetails.CachedTokens)
				}
			})
		}
	}
}

func TestParseAnthropicSSEField(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		line      string
		field     string
		wantValue string
		wantOK    bool
	}{
		{
			name:      "standard format with space",
			line:      "event: message_start",
			field:     "event",
			wantValue: "message_start",
			wantOK:    true,
		},
		{
			name:      "compact format without space",
			line:      "event:message_start",
			field:     "event",
			wantValue: "message_start",
			wantOK:    true,
		},
		{
			name:      "data field with space",
			line:      "data: {\"type\":\"message_start\"}",
			field:     "data",
			wantValue: "{\"type\":\"message_start\"}",
			wantOK:    true,
		},
		{
			name:      "data field without space",
			line:      "data:{\"type\":\"message_start\"}",
			field:     "data",
			wantValue: "{\"type\":\"message_start\"}",
			wantOK:    true,
		},
		{
			name:      "field with multiple spaces after colon",
			line:      "event:  message_delta",
			field:     "event",
			wantValue: "message_delta",
			wantOK:    true,
		},
		{
			name:      "wrong field name",
			line:      "event: message_start",
			field:     "data",
			wantValue: "",
			wantOK:    false,
		},
		{
			name:      "empty line",
			line:      "",
			field:     "event",
			wantValue: "",
			wantOK:    false,
		},
		{
			name:      "line without colon",
			line:      "invalid line",
			field:     "event",
			wantValue: "",
			wantOK:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotValue, gotOK := parseAnthropicSSEField(tt.line, tt.field)
			require.Equal(t, tt.wantOK, gotOK, "parseAnthropicSSEField() ok")
			require.Equal(t, tt.wantValue, gotValue, "parseAnthropicSSEField() value")
		})
	}
}

func TestHandleResponsesBufferedStreamingResponse_CompactSSEFormat(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	// Simulate compact SSE format without spaces after colons (e.g. Kimi API)
	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_compact"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event:message_start`,
			`data:{"type":"message_start","message":{"id":"msg_compact","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","stop_reason":"","usage":{"input_tokens":10}}}`,
			``,
			`event:content_block_start`,
			`data:{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"OK"}}`,
			``,
			`event:message_delta`,
			`data:{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			``,
		}, "\n"))),
	}

	svc := &GatewayService{}
	result, err := svc.handleResponsesBufferedStreamingResponse(resp, c, "claude-sonnet-4.5", "claude-sonnet-4.5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 10, result.Usage.InputTokens)
	require.Equal(t, 5, result.Usage.OutputTokens)
}

func TestHandleResponsesStreamingResponse_CompactSSEFormat(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	// Simulate compact SSE format without spaces after colons (e.g. Kimi API)
	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_compact_stream"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event:message_start`,
			`data:{"type":"message_start","message":{"id":"msg_compact_stream","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","stop_reason":"","usage":{"input_tokens":15}}}`,
			``,
			`event:content_block_start`,
			`data:{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"OK"}}`,
			``,
			`event:message_delta`,
			`data:{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":6}}`,
			``,
			`event:message_stop`,
			`data:{"type":"message_stop"}`,
			``,
		}, "\n"))),
	}

	svc := &GatewayService{}
	result, err := svc.handleResponsesStreamingResponse(resp, c, "claude-sonnet-4.5", "claude-sonnet-4.5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 15, result.Usage.InputTokens)
	require.Equal(t, 6, result.Usage.OutputTokens)
	require.Contains(t, rec.Body.String(), `response.completed`)
	require.Equal(t, 1, strings.Count(rec.Body.String(), `"delta":"OK"`))
	require.Contains(t, rec.Body.String(), `"text":"OK"`)
}

func TestClaude55ResponsesSignedThinkingBufferedAndStreamed(t *testing.T) {
	payload := strings.Join([]string{
		"event: message_start\n" + `data: {"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":10}}}`,
		"event: content_block_start\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"signed"}}`,
		"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":0}`,
		"event: content_block_start\n" + `data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`,
		"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":1}`,
		"event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		"event: message_stop\n" + `data: {"type":"message_stop"}`,
	}, "\n\n") + "\n\n"
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5"} {
		modelPayload := strings.ReplaceAll(payload, "claude-opus-5-5", model)
		for _, stream := range []bool{false, true} {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(modelPayload))}
			svc := &GatewayService{}
			var err error
			if stream {
				_, err = svc.handleResponsesStreamingResponse(resp, c, "public-claude", model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
			} else {
				_, err = svc.handleResponsesBufferedStreamingResponse(resp, c, "public-claude", model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
			}
			require.NoError(t, err)
			require.Contains(t, rec.Body.String(), "anthropic-thinking-v1:")
			require.Contains(t, rec.Body.String(), "public-claude")
			require.Contains(t, rec.Body.String(), `"text":"ok"`)
		}
	}
}

func TestClaude55BridgeUsesMappedModelBeforeThinkingConversion(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5"} {
		for _, chat := range []bool{false, true} {
			for _, forced := range []bool{false, true} {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				body := `{"model":"public-claude","input":"hello","reasoning":{"effort":"xhigh"}}`
				if chat {
					body = `{"model":"public-claude","messages":[{"role":"user","content":"hello"}],"reasoning_effort":"xhigh"}`
				}
				if forced {
					body = body[:len(body)-1] + `,"tool_choice":"required","tools":[{"type":"function","name":"lookup","function":{"name":"lookup"}}]}`
				}
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
				upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(namespaceToolAnthropicStream()))}}
				svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture-key", "model_mapping": map[string]any{"public-claude": model}}}
				var err error
				var result *ForwardResult
				if chat {
					result, err = svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body), nil)
				} else {
					result, err = svc.ForwardAsResponses(context.Background(), c, account, []byte(body), nil)
				}
				if forced {
					require.Error(t, err)
					require.Equal(t, 400, rec.Code)
					require.Nil(t, upstream.lastReq)
				} else {
					require.NoError(t, err)
					require.NotNil(t, result)
					require.NotNil(t, upstream.lastReq)
					require.Equal(t, model, gjson.GetBytes(upstream.lastBody, "model").String())
					require.Equal(t, "adaptive", gjson.GetBytes(upstream.lastBody, "thinking.type").String())
					require.Equal(t, "xhigh", gjson.GetBytes(upstream.lastBody, "output_config.effort").String())
					require.False(t, gjson.GetBytes(upstream.lastBody, "thinking.budget_tokens").Exists())
				}
			}
		}
	}
}

func TestHandleResponsesBufferedStreamingResponse_ThinkingTokensBecomeReasoningTokens(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_buffered_thinking"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_t","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","stop_reason":"","usage":{"input_tokens":12,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hello"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":120,"output_tokens_details":{"thinking_tokens":40}}}`,
			``,
		}, "\n"))),
	}

	result, err := (&GatewayService{}).handleResponsesBufferedStreamingResponse(resp, c, "claude-sonnet-4.5", "claude-sonnet-4.5", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	require.Equal(t, 120, result.Usage.OutputTokens)
	require.Equal(t, int64(120), gjson.Get(rec.Body.String(), "usage.output_tokens").Int())
	require.Equal(t, int64(40), gjson.Get(rec.Body.String(), "usage.output_tokens_details.reasoning_tokens").Int())
}

func TestHandleResponsesStreamingResponse_TruncatedFinalizeRestoresCustomNamespacedTool(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	// Upstream sends message_delta(stop_reason="tool_use") and closes EOF without
	// message_stop so FinalizeAnthropicResponsesStream generates the closing
	// output_item.done and response.completed frames.
	streamWithoutMessageStop := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_trunc","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_exec_1","name":"functions__exec","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"ls -la\"}"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":15}}`,
		``,
	}, "\n")

	mapping := apicompat.ResponsesClientToolMapping{
		CustomTools: map[string]bool{
			"functions__exec": true,
		},
		NamespaceTools: map[string]apicompat.ResponsesNamespaceName{
			"functions__exec": {Namespace: "functions", Name: "exec"},
		},
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_trunc_tool"}},
		Body:   io.NopCloser(strings.NewReader(streamWithoutMessageStop)),
	}

	_, err := (&GatewayService{}).handleResponsesStreamingResponse(resp, c, "gpt-6-astra", "gemini-4-neon-cc-format", nil, time.Now(), mapping)
	require.NoError(t, err)

	wire := rec.Body.String()
	require.NotContains(t, wire, "functions__exec")
	var completed, itemDone gjson.Result
	var seqs []int64
	for _, line := range strings.Split(wire, "\n") {
		if payload, ok := strings.CutPrefix(line, "data: "); ok {
			parsed := gjson.Parse(payload)
			seqs = append(seqs, parsed.Get("sequence_number").Int())
			switch parsed.Get("type").String() {
			case "response.output_item.done":
				itemDone = parsed.Get("item")
			case "response.completed":
				completed = parsed.Get("response")
			}
		}
	}
	require.True(t, itemDone.Exists(), "expected response.output_item.done event")
	require.Equal(t, "custom_tool_call", itemDone.Get("type").String())
	require.Equal(t, "functions", itemDone.Get("namespace").String())
	require.Equal(t, "exec", itemDone.Get("name").String())
	require.Equal(t, "ls -la", itemDone.Get("input").String())

	require.True(t, completed.Exists(), "expected response.completed event")
	call := completed.Get("output.0")
	require.Equal(t, "custom_tool_call", call.Get("type").String())
	require.Equal(t, "functions", call.Get("namespace").String())
	require.Equal(t, "exec", call.Get("name").String())
	require.Equal(t, "ls -la", call.Get("input").String())
	for i, seq := range seqs {
		require.Equal(t, int64(i), seq, "sequence_number must stay contiguous")
	}
}

func reasoningOnlyAnthropicSSE(stopReason string, includeMessageStop bool) string {
	lines := []string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_reason_only","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","stop_reason":null,"usage":{"input_tokens":500,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"planning next command"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-opaque"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"` + stopReason + `"},"usage":{"output_tokens":155,"output_tokens_details":{"thinking_tokens":155}}}`,
		``,
	}
	if includeMessageStop {
		lines = append(lines, `event: message_stop`, `data: {"type":"message_stop"}`, ``)
	}
	return strings.Join(lines, "\n")
}

func TestForwardAsResponses_ReasoningOnlyCompletionTriggersFailureOrFailover(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name               string
		stream             bool
		stopReason         string
		includeMessageStop bool
		wantFailover       bool
		wantIncomplete     bool
	}{
		{name: "stream_end_turn_zero_byte_failover", stream: true, stopReason: "end_turn", includeMessageStop: true, wantFailover: true},
		{name: "stream_refusal_stops_without_replay", stream: true, stopReason: "refusal", includeMessageStop: true},
		{name: "stream_truncated_no_message_stop_zero_byte_failover", stream: true, stopReason: "end_turn", includeMessageStop: false, wantFailover: true},
		{name: "buffered_end_turn_failover", stream: false, stopReason: "end_turn", includeMessageStop: true, wantFailover: true},
		{name: "stream_max_tokens_stays_incomplete", stream: true, stopReason: "max_tokens", includeMessageStop: true, wantIncomplete: true},
		{name: "buffered_max_tokens_stays_incomplete", stream: false, stopReason: "max_tokens", includeMessageStop: true, wantIncomplete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			reqBody := `{"model":"public-model","stream":false,"input":"continue"}`
			if tc.stream {
				reqBody = `{"model":"public-model","stream":true,"input":"continue"}`
			}
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))

			upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"x-request-id": []string{"rid_reason_only"}},
				Body:       io.NopCloser(strings.NewReader(reasoningOnlyAnthropicSSE(tc.stopReason, tc.includeMessageStop))),
			}}
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{ID: 1, Name: "anthropic-relay", Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
				"api_key": "fixture-key", "model_mapping": map[string]any{"public-model": "gemini-4-neon-cc-format"},
			}}

			result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(reqBody), nil)

			if tc.wantIncomplete {
				require.NoError(t, err)
				require.NotNil(t, result)
				if tc.stream {
					require.Contains(t, rec.Body.String(), `"type":"response.incomplete"`)
					require.NotContains(t, rec.Body.String(), `"type":"response.failed"`)
				} else {
					require.Equal(t, "incomplete", gjson.Get(rec.Body.String(), "status").String())
				}
				return
			}

			if tc.stopReason == "refusal" {
				var failure *UpstreamFailoverError
				require.Error(t, err)
				require.False(t, errors.As(err, &failure))
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.code").String())
				mark := GetOpsCyberPolicy(c)
				require.NotNil(t, mark)
				require.Equal(t, 155, mark.UpstreamOutTok)
				return
			}

			if tc.wantFailover {
				require.Error(t, err)
				require.Nil(t, result)
				var failoverErr *UpstreamFailoverError
				require.ErrorAs(t, err, &failoverErr)
				require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
				require.True(t, failoverErr.RequestScopedTransient)
				require.False(t, failoverErr.RetryableOnSameAccount)
				require.Empty(t, rec.Body.String(), "pre-visible failover must write 0 bytes and never leak orphaned reasoning")
				require.False(t, c.Writer.Written(), "pre-visible failover must not commit HTTP 200 headers")
				return
			}
		})
	}
}

func TestForwardAsResponses_ReasoningPlusWhitespaceOnlyTextTriggersZeroByteFailover(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_ws_only","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","stop_reason":null,"usage":{"input_tokens":100,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"planning"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"   \n\t"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := `{"model":"public-model","stream":true,"input":"continue"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))

	svc := &GatewayService{
		cfg: &config.Config{},
		httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"rid_ws_only"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}},
	}
	account := &Account{ID: 1, Name: "anthropic-relay", Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "fixture-key", "model_mapping": map[string]any{"public-model": "gemini-4-neon-cc-format"},
	}}

	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(reqBody), nil)
	require.Error(t, err)
	require.Nil(t, result)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
	require.Empty(t, rec.Body.String())
	require.False(t, c.Writer.Written())
}

func TestHandleResponsesStreamingResponse_BuffersReasoningUntilVisibleOutputAndMeasuresFirstTokenMs(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})

	go func() {
		defer func() { _ = pw.Close() }()
		_, _ = io.WriteString(pw, strings.Join([]string{
			`event: ping`,
			`data: {"type":"ping"}`,
			``,
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_buf_ok","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","stop_reason":null,"usage":{"input_tokens":80,"output_tokens":1}}}`,
			``,
			`event: ping`,
			`data: {"type":"ping"}`,
			``,
		}, "\n")+"\n")
		time.Sleep(60 * time.Millisecond)
		_, _ = io.WriteString(pw, strings.Join([]string{
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1"}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-ok"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"final answer"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":1}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":35}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")+"\n")
	}()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_buf_ok"}},
		Body:   pr,
	}

	result, err := (&GatewayService{}).handleResponsesStreamingResponse(resp, c, "gpt-6-astra", "gemini-4-neon-cc-format", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.FirstTokenMs)
	require.GreaterOrEqual(t, *result.FirstTokenMs, 45, "firstTokenMs must wait for real content, not ping or message_start")

	var types []string
	var seqs []int64
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if payload, ok := strings.CutPrefix(line, "data: "); ok {
			parsed := gjson.Parse(payload)
			types = append(types, parsed.Get("type").String())
			seqs = append(seqs, parsed.Get("sequence_number").Int())
		}
	}
	require.NotEmpty(t, types)
	require.Equal(t, "response.created", types[0])
	require.Equal(t, "response.completed", types[len(types)-1])
	require.Contains(t, types, "response.reasoning_summary_text.delta")
	require.Contains(t, types, "response.output_text.delta")
	for i, seq := range seqs {
		require.Equal(t, int64(i), seq, "sequence_number must stay contiguous after pre-visible flush")
	}
}

func TestForwardAsResponses_PreContentPingOnlyTimeoutFailsOverWithZeroBytes(t *testing.T) {
	// Not parallel: overrides package-level defaultStreamFirstContentTimeout.
	origTimeout := defaultStreamFirstContentTimeout
	defaultStreamFirstContentTimeout = 200 * time.Millisecond
	t.Cleanup(func() { defaultStreamFirstContentTimeout = origTimeout })

	gin.SetMode(gin.TestMode)
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	go func() {
		_, _ = io.WriteString(pw, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ping_hang\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"gemini-4-neon-cc-format\",\"usage\":{\"input_tokens\":50,\"output_tokens\":0}}}\n\n")
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if _, err := io.WriteString(pw, "event: ping\ndata: {\"type\":\"ping\"}\n\n"); err != nil {
				return
			}
		}
	}()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := `{"model":"public-model","stream":true,"input":"hello"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))

	repo := &errorPolicyRepoStub{}
	settings := NewSettingService(&settingRepoStub{values: map[string]string{
		SettingKeyStreamTimeoutSettings: `{"enabled":true,"action":"temp_unsched","temp_unsched_minutes":1,"threshold_count":1,"threshold_window_minutes":1}`,
	}}, nil)
	svc := &GatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{StreamDataIntervalTimeout: 5}},
		httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"rid_ping_hang"}},
			Body:       pr,
		}},
		rateLimitService: &RateLimitService{accountRepo: repo, settingService: settings},
	}
	account := &Account{ID: 8, Name: "anthropic-relay", Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "fixture-key", "model_mapping": map[string]any{"public-model": "gemini-4-neon-cc-format"},
	}}

	start := time.Now()
	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(reqBody), nil)
	require.Less(t, time.Since(start), 2*time.Second)
	require.Error(t, err)
	require.Nil(t, result)

	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusGatewayTimeout, failoverErr.StatusCode)
	require.Equal(t, GatewayFailureReason("stream_first_content_timeout"), failoverErr.Reason)
	require.True(t, failoverErr.RebindStickyOnSuccess)
	require.Empty(t, rec.Body.String(), "must write 0 bytes so gateway handler can seamlessly fail over")
	require.False(t, c.Writer.Written(), "must not write HTTP 200 headers before real visible content")
	require.Equal(t, 1, repo.tempCalls, "HandleStreamTimeout must be invoked")
}

func TestForwardAsResponses_PingDoesNotResetIdleTimeoutDuringBufferedThinking(t *testing.T) {
	// Not parallel: overrides package-level defaultStreamFirstContentTimeout.
	origTimeout := defaultStreamFirstContentTimeout
	defaultStreamFirstContentTimeout = 5 * time.Second
	t.Cleanup(func() { defaultStreamFirstContentTimeout = origTimeout })

	gin.SetMode(gin.TestMode)
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	go func() {
		_, _ = io.WriteString(pw, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_think_stall","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","usage":{"input_tokens":50,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"initial thought"}}`,
			``,
		}, "\n")+"\n")
		ticker := time.NewTicker(80 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if _, err := io.WriteString(pw, "event: ping\ndata: {\"type\":\"ping\"}\n\n"); err != nil {
				return
			}
		}
	}()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := `{"model":"public-model","stream":true,"input":"hello"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))

	repo := &errorPolicyRepoStub{}
	settings := NewSettingService(&settingRepoStub{values: map[string]string{
		SettingKeyStreamTimeoutSettings: `{"enabled":true,"action":"temp_unsched","temp_unsched_minutes":1,"threshold_count":1,"threshold_window_minutes":1}`,
	}}, nil)
	svc := &GatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{StreamDataIntervalTimeout: 1}},
		httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"rid_think_stall"}},
			Body:       pr,
		}},
		rateLimitService: &RateLimitService{accountRepo: repo, settingService: settings},
	}
	account := &Account{ID: 8, Name: "anthropic-relay", Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "fixture-key", "model_mapping": map[string]any{"public-model": "gemini-4-neon-cc-format"},
	}}

	start := time.Now()
	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(reqBody), nil)
	require.Less(t, time.Since(start), 3*time.Second)
	require.Error(t, err)
	require.Nil(t, result)

	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusGatewayTimeout, failoverErr.StatusCode)
	require.Equal(t, GatewayFailureReason("stream_data_interval_timeout"), failoverErr.Reason)
	require.True(t, failoverErr.RebindStickyOnSuccess)
	require.Empty(t, rec.Body.String())
	require.False(t, c.Writer.Written())
	require.Equal(t, 1, repo.tempCalls)
}

func TestHandleResponsesStreamingResponse_ClientDisconnectDuringPreVisibleBufferDrainsUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel before sending batch 2 so clientGone is already closed before any visible text enters the pipe.
	cancel()
	go func() {
		defer func() { _ = pw.Close() }()
		_, _ = io.WriteString(pw, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_previs_disc","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","usage":{"input_tokens":77,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"thinking before client leaves"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"late answer"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":63}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")+"\n")
	}()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)

	result, err := (&GatewayService{}).handleResponsesStreamingResponse(
		&http.Response{Header: http.Header{"x-request-id": []string{"rid_previs_disc"}}, Body: pr},
		c, "gpt-6-astra", "gemini-4-neon-cc-format", nil, time.Now(), apicompat.ResponsesClientToolMapping{},
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.ClientDisconnect)
	require.Equal(t, 77, result.Usage.InputTokens)
	require.Equal(t, 63, result.Usage.OutputTokens)
	require.NotContains(t, rec.Body.String(), "response.completed")
}

func TestForwardAsResponses_FirstContentTimeoutSurvivesBoundaryMessageStart(t *testing.T) {
	origTimeout := defaultStreamFirstContentTimeout
	defaultStreamFirstContentTimeout = 50 * time.Millisecond
	t.Cleanup(func() { defaultStreamFirstContentTimeout = origTimeout })

	gin.SetMode(gin.TestMode)
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	go func() {
		// Wait right around the first-content deadline, then send a lone
		// message_start data line (no blank line) and stall indefinitely.
		time.Sleep(50 * time.Millisecond)
		_, _ = io.WriteString(pw, `data: {"type":"message_start","message":{"id":"msg_boundary","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","usage":{"input_tokens":10,"output_tokens":0}}}`+"\n")
	}()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := `{"model":"public-model","stream":true,"input":"hello"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))

	svc := &GatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{StreamDataIntervalTimeout: 5}},
		httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"rid_boundary"}},
			Body:       pr,
		}},
	}
	account := &Account{ID: 8, Name: "anthropic-relay", Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "fixture-key", "model_mapping": map[string]any{"public-model": "gemini-4-neon-cc-format"},
	}}

	start := time.Now()
	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(reqBody), nil)
	require.Less(t, time.Since(start), 2*time.Second, "boundary message_start must not permanently disable firstContentTimer")
	require.Error(t, err)
	require.Nil(t, result)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusGatewayTimeout, failoverErr.StatusCode)
	require.Equal(t, GatewayFailureReason("stream_first_content_timeout"), failoverErr.Reason)
	require.Empty(t, rec.Body.String())
}

func TestForwardAsResponses_PostVisiblePingOnlyIdleTimeoutFailsStreamWithoutFailover(t *testing.T) {
	origTimeout := defaultStreamFirstContentTimeout
	defaultStreamFirstContentTimeout = 5 * time.Second
	t.Cleanup(func() { defaultStreamFirstContentTimeout = origTimeout })

	gin.SetMode(gin.TestMode)
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	go func() {
		_, _ = io.WriteString(pw, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_postvis_ping","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","usage":{"input_tokens":50,"output_tokens":5}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial visible"}}`,
			``,
		}, "\n")+"\n")
		ticker := time.NewTicker(80 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if _, err := io.WriteString(pw, "event: ping\ndata: {\"type\":\"ping\"}\n\n"); err != nil {
				return
			}
		}
	}()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := `{"model":"public-model","stream":true,"input":"hello"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))

	repo := &errorPolicyRepoStub{}
	settings := NewSettingService(&settingRepoStub{values: map[string]string{
		SettingKeyStreamTimeoutSettings: `{"enabled":true,"action":"temp_unsched","temp_unsched_minutes":1,"threshold_count":1,"threshold_window_minutes":1}`,
	}}, nil)
	svc := &GatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{StreamDataIntervalTimeout: 1}},
		httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"x-request-id": []string{"rid_postvis_ping"}},
			Body:       pr,
		}},
		rateLimitService: &RateLimitService{accountRepo: repo, settingService: settings},
	}
	account := &Account{ID: 8, Name: "anthropic-relay", Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "fixture-key", "model_mapping": map[string]any{"public-model": "gemini-4-neon-cc-format"},
	}}

	start := time.Now()
	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(reqBody), nil)
	require.Less(t, time.Since(start), 3*time.Second)
	require.ErrorIs(t, err, errAnthropicNativeStreamIdle)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "committed stream must not return UpstreamFailoverError")
	require.NotNil(t, result)
	require.Equal(t, 50, result.Usage.InputTokens)
	require.Equal(t, 1, repo.tempCalls)
	require.Contains(t, rec.Body.String(), `"delta":"partial visible"`)
	require.Contains(t, rec.Body.String(), "event: response.failed\n")
}

func TestHandleResponsesStreamingResponse_PreVisibleBufferCeilingFallsBackToStreaming(t *testing.T) {
	origBytes := maxResponsesPreVisibleBufferBytes
	maxResponsesPreVisibleBufferBytes = 512
	t.Cleanup(func() { maxResponsesPreVisibleBufferBytes = origBytes })

	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_huge_think","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","usage":{"input_tokens":50,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"` + strings.Repeat("a", 600) + `"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	result, err := (&GatewayService{}).handleResponsesStreamingResponse(
		&http.Response{Header: http.Header{"x-request-id": []string{"rid_huge_think"}}, Body: io.NopCloser(strings.NewReader(sse))},
		c, "gpt-6-astra", "gemini-4-neon-cc-format", nil, time.Now(), apicompat.ResponsesClientToolMapping{},
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	var seqs []int64
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if payload, ok := strings.CutPrefix(line, "data: "); ok {
			seqs = append(seqs, gjson.Parse(payload).Get("sequence_number").Int())
		}
	}
	require.NotEmpty(t, seqs)
	for i, seq := range seqs {
		require.Equal(t, int64(i), seq, "sequence_number must remain contiguous after buffer ceiling fallback")
	}
}

func TestHandleResponsesStreamingResponse_TruncatedOpenTextAfterThinkingStaysCompleted(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	// Thinking block closes, text block streams visible text, then upstream sends
	// message_delta + EOF without content_block_stop or message_stop.
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_open_text","type":"message","role":"assistant","content":[],"model":"gemini-4-neon-cc-format","stop_reason":null,"usage":{"input_tokens":100,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"thinking"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"visible answer"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":30}}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_open_text"}},
		Body:   io.NopCloser(strings.NewReader(sse)),
	}

	result, err := (&GatewayService{}).handleResponsesStreamingResponse(resp, c, "gpt-6-astra", "gemini-4-neon-cc-format", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	require.NotNil(t, result)

	wire := rec.Body.String()
	require.NotContains(t, wire, `"type":"response.failed"`)
	require.Contains(t, wire, `"type":"response.output_text.done"`)
	require.Contains(t, wire, `"type":"response.content_part.done"`)
	var completed gjson.Result
	for _, line := range strings.Split(wire, "\n") {
		if payload, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(payload, "type").String() == "response.completed" {
			completed = gjson.Get(payload, "response")
		}
	}
	require.True(t, completed.Exists(), "expected response.completed")
	require.Equal(t, "visible answer", completed.Get("output.1.content.0.text").String())
}

func TestForwardAsResponses_BufferedNonPreserveRedactedThinkingTriggersFailover(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_redacted","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","stop_reason":null,"usage":{"input_tokens":50,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"opaque-redacted"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqBody := `{"model":"claude-sonnet-4-5","stream":false,"input":"continue"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))

	upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"x-request-id": []string{"rid_redacted_only"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}}
	svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{ID: 14, Name: "claude-sonnet", Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "fixture-key",
	}}

	result, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(reqBody), nil)
	require.Error(t, err)
	require.Nil(t, result)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
	require.True(t, failoverErr.RequestScopedTransient)
	require.Empty(t, rec.Body.String())
}
