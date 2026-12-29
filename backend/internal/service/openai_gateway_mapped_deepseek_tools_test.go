package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMappedDeepSeekCodexToolRoundTrip(t *testing.T) {
	const input = `{"model":"gpt-6.2-sol","stream":true,"store":false,"tools":[],
		"input":[{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","tools":[
			{"type":"custom","name":"exec","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}},
			{"type":"function","name":"wait","parameters":{"type":"object","properties":{}}}]}]},
			{"type":"message","role":"user","content":"ask the tool"},
			{"type":"custom_tool_call","namespace":"functions","name":"exec","call_id":"call_old","input":"prev()"},
			{"type":"custom_tool_call_output","call_id":"call_old","output":"ok"}]}`
	const events = `data: {"type":"response.created","response":{"id":"resp_t","model":"deepseek-v4.1-flash","output":[]}}

data: {"type":"response.output_item.added","item":{"type":"function_call","id":"item_1","name":"functions__exec","call_id":"call_t","status":"in_progress"}}

data: {"type":"response.function_call_arguments.delta","item_id":"item_1","delta":"{\"input\":\"CHECK_17\"}"}

data: {"type":"response.function_call_arguments.done","item_id":"item_1","arguments":"{\"input\":\"CHECK_17\"}"}

data: {"type":"response.output_item.done","item":{"type":"function_call","id":"item_1","name":"functions__exec","call_id":"call_t","status":"completed","arguments":"{\"input\":\"CHECK_17\"}"}}

data: {"type":"response.completed","response":{"id":"resp_t","model":"deepseek-v4.1-flash","status":"completed","usage":{"input_tokens":4,"output_tokens":5}}}

`
	for _, model := range []string{"gpt-6.3-astra", "gpt-6.2-sol", "custom-route", "deepseek-v4.1-flash"} {
		account := openaiMappedDeepSeekResponsesImageAccount()
		account.Credentials["model_mapping"] = map[string]any{"gpt-6.2-sol": "deepseek-v4.1-flash", "custom-*": "deepseek/DeepSeek-V4-Pro", "gpt-6.3-astra": "gpt-6.3-astra", "deepseek-v4.1-flash": "deepseek-v4.1-flash"}
		body := strings.Replace(input, "gpt-6.2-sol", model, 1)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body))
		c.Request.Header.Set(responsesLiteHeader, "true")
		up := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(events))}}
		svc := &OpenAIGatewayService{cfg: deepSeekChatFallbackTestConfig(), httpUpstream: up}
		_, err := svc.Forward(context.Background(), c, account, []byte(body))
		require.NoError(t, err)
		require.Equal(t, account.GetMappedModel(model), gjson.GetBytes(up.lastBody, "model").String())
		if model == "gpt-6.3-astra" {
			require.Equal(t, "additional_tools", gjson.GetBytes(up.lastBody, "input.0.type").String())
			require.Contains(t, rec.Body.String(), "functions__exec")
			continue
		}
		require.Equal(t, "functions__exec", gjson.GetBytes(up.lastBody, "tools.0.name").String())
		require.Equal(t, "function", gjson.GetBytes(up.lastBody, "tools.0.type").String())
		require.Equal(t, "string", gjson.GetBytes(up.lastBody, "tools.0.parameters.properties.input.type").String())
		require.Equal(t, "functions__wait", gjson.GetBytes(up.lastBody, "tools.1.name").String())
		require.Equal(t, "function_call", gjson.GetBytes(up.lastBody, "input.1.type").String())
		require.Equal(t, "functions__exec", gjson.GetBytes(up.lastBody, "input.1.name").String())
		require.JSONEq(t, `{"input":"prev()"}`, gjson.GetBytes(up.lastBody, "input.1.arguments").String())
		require.Equal(t, "function_call_output", gjson.GetBytes(up.lastBody, "input.2.type").String())
		require.NotContains(t, rec.Body.String(), "functions__exec")
		require.Contains(t, rec.Body.String(), "response.custom_tool_call_input.delta")
		var done, terminal bool
		for _, line := range bytes.Split(rec.Body.Bytes(), []byte("\n")) {
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			event := gjson.ParseBytes(line[5:])
			var item gjson.Result
			switch event.Get("type").String() {
			case "response.output_item.done":
				done = true
				item = event.Get("item")
			case "response.completed":
				terminal = true
				item = event.Get("response.output.0")
			default:
				continue
			}
			require.Equal(t, "custom_tool_call", item.Get("type").String())
			require.Equal(t, "functions", item.Get("namespace").String())
			require.Equal(t, "exec", item.Get("name").String())
			require.Equal(t, "call_t", item.Get("call_id").String())
			require.Equal(t, "CHECK_17", item.Get("input").String())
		}
		require.True(t, done && terminal)
	}
}

func TestMappedDeepSeekCodexTools_LaterAdditionalToolsSupersedesUpdatedNamespace(t *testing.T) {
	const input = `{"model":"gpt-6.2-sol","stream":true,"store":false,"tools":[],
		"input":[
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"functions","tools":[
					{"type":"custom","name":"exec","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}
				]},
				{"type":"namespace","name":"mcp__cua_repl","description":"UI automation","tools":[
					{"type":"function","name":"js","description":"v1","parameters":{"type":"object","properties":{"code":{"type":"string"}}}},
					{"type":"function","name":"js_reset","description":"reset","parameters":{"type":"object","properties":{}}}
				]}
			]},
			{"type":"message","role":"user","content":"first turn"},
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"mcp__cua_repl","description":"UI automation","tools":[
					{"type":"function","name":"js","description":"v2","parameters":{"type":"object","properties":{"code":{"type":"string"}}}}
				]}
			]},
			{"type":"message","role":"user","content":"second turn"}
		]}`
	const events = `data: {"type":"response.created","response":{"id":"resp_t","model":"deepseek-v4.1-flash","output":[]}}

data: {"type":"response.completed","response":{"id":"resp_t","model":"deepseek-v4.1-flash","status":"completed","usage":{"input_tokens":4,"output_tokens":5}}}

`
	account := openaiMappedDeepSeekResponsesImageAccount()
	account.Credentials["model_mapping"] = map[string]any{"gpt-6.2-sol": "deepseek-v4.1-flash"}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(input))
	c.Request.Header.Set(responsesLiteHeader, "true")
	up := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(events))}}
	svc := &OpenAIGatewayService{cfg: deepSeekChatFallbackTestConfig(), httpUpstream: up}

	_, err := svc.Forward(context.Background(), c, account, []byte(input))
	require.NoError(t, err)
	require.Equal(t, 200, rec.Code)
	require.Equal(t, int64(2), gjson.GetBytes(up.lastBody, "tools.#").Int())
	require.Equal(t, "functions__exec", gjson.GetBytes(up.lastBody, "tools.0.name").String())
	require.Equal(t, "mcp__cua_repl__js", gjson.GetBytes(up.lastBody, "tools.1.name").String())
	require.Equal(t, "v2", gjson.GetBytes(up.lastBody, "tools.1.description").String())
	require.False(t, gjson.GetBytes(up.lastBody, `tools.#(name=="mcp__cua_repl__js_reset")`).Exists())
}

func TestMappedDeepSeekCodexTools_SupersededNamespaceChildHistoryStillFlattened(t *testing.T) {
	const input = `{"model":"gpt-6.2-sol","stream":true,"store":false,"tools":[],
		"input":[
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"mcp__cua_repl","tools":[
					{"type":"function","name":"js","description":"v1","parameters":{"type":"object"}},
					{"type":"function","name":"js_reset","description":"reset","parameters":{"type":"object"}}
				]}
			]},
			{"type":"function_call","id":"fc_1","namespace":"mcp__cua_repl","name":"js_reset","call_id":"call_reset","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_reset","output":"ok"},
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"mcp__cua_repl","tools":[
					{"type":"function","name":"js","description":"v2","parameters":{"type":"object"}}
				]}
			]},
			{"type":"message","role":"user","content":"continue"}
		]}`
	adapted, _, err := adaptDeepSeekCodexTools([]byte(input))
	require.NoError(t, err)
	require.Equal(t, int64(1), gjson.GetBytes(adapted, "tools.#").Int())
	require.Equal(t, "mcp__cua_repl__js", gjson.GetBytes(adapted, "tools.0.name").String())
	require.Equal(t, "mcp__cua_repl__js_reset", gjson.GetBytes(adapted, "input.0.name").String())
	require.False(t, gjson.GetBytes(adapted, "input.0.namespace").Exists())
}

func TestMappedDeepSeekCodexTools_WSContinuationWithAdditionalToolsPreservesInheritedTools(t *testing.T) {
	firstTurn := []byte(`{"model":"gpt-6.2-sol","stream":true,"store":false,"tools":[],
		"input":[
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"functions","tools":[
					{"type":"custom","name":"exec","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}
				]},
				{"type":"namespace","name":"mcp__cua_repl","tools":[
					{"type":"function","name":"js","description":"v1","parameters":{"type":"object"}}
				]}
			]},
			{"type":"message","role":"user","content":"turn 1"}
		]}`)
	adapted1, mapping1, err := adaptDeepSeekCodexTools(firstTurn)
	require.NoError(t, err)
	var req1 map[string]any
	require.NoError(t, decodeOpenAIJSONUseNumber(adapted1, &req1))
	inheritedTools, _ := req1["tools"].([]any)

	secondTurn := []byte(`{"model":"gpt-6.2-sol","stream":true,"store":false,
		"input":[
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"mcp__cua_repl","tools":[
					{"type":"function","name":"js","description":"v2","parameters":{"type":"object"}}
				]}
			]},
			{"type":"message","role":"user","content":"turn 2"}
		]}`)
	adapted2, mapping2, err := adaptDeepSeekCodexToolsWithHistory(secondTurn, mapping1, inheritedTools)
	require.NoError(t, err)
	require.Equal(t, int64(2), gjson.GetBytes(adapted2, "tools.#").Int())
	require.Equal(t, "functions__exec", gjson.GetBytes(adapted2, "tools.0.name").String())
	require.Equal(t, "mcp__cua_repl__js", gjson.GetBytes(adapted2, "tools.1.name").String())
	require.Equal(t, "v2", gjson.GetBytes(adapted2, "tools.1.description").String())
	require.True(t, mapping2.CustomTools["functions__exec"])
}

func TestMappedDeepSeekToolImageDetail(t *testing.T) {
	for _, kind := range []string{"function", "custom_tool"} {
		t.Run(kind, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6.2-sol","stream":false,"store":false,"input":[
				{"role":"user","content":[{"type":"input_text","text":"inspect"}]},
				{"type":"` + kind + `_call_output","call_id":"call_img","output":[
					{"type":"input_image","image_url":"data:image/png;base64,AQID"},
					{"type":"input_image","image_url":"data:image/png;base64,BAUG","detail":"original"},
					{"type":"input_text","text":"done"}]}]}`)
			account := openaiMappedDeepSeekResponsesImageAccount()
			account.Credentials["base_url"] = "https://relay.example.com"
			account.Credentials["model_mapping"] = map[string]any{"gpt-6.2-sol": "deepseek-ai/DeepSeek-V4.1-Flash-1214"}
			up := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"id":"resp_img","object":"response","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}`)),
			}}
			svc := &OpenAIGatewayService{cfg: deepSeekChatFallbackTestConfig(), httpUpstream: up}
			_, err := svc.Forward(context.Background(), newDeepSeekChatFallbackContext(t, body), account, body)
			require.NoError(t, err)
			output := gjson.GetBytes(up.lastBody, "input.1.output")
			require.Equal(t, "auto", output.Get("0.detail").String())
			require.Equal(t, deepSeekInputImageDataURI, output.Get("0.image_url").String())
			require.Equal(t, "original", output.Get("1.detail").String())
			require.False(t, output.Get("2.detail").Exists())
		})
	}
}
