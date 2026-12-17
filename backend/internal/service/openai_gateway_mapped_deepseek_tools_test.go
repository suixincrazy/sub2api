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
