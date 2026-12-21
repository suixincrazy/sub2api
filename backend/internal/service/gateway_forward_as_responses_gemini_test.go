//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const geminiRelayStream = `data: {"type":"message_start","message":{"id":"msg_test","model":"relay-alias","role":"assistant","content":[]}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"opaque-"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"fixture"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"checking"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_sample","name":"mcp__test__lookup","input":{}}}

data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{}"}}

data: {"type":"content_block_stop","index":2}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}

data: {"type":"message_stop"}

`

func forwardGeminiRelay(t *testing.T, body []byte) (string, []byte, *ForwardResult) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(geminiRelayStream)),
	}}
	svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "fixture-key", "model_mapping": map[string]any{"public-model": "gemini-4-neon-cc-format"},
	}}
	result, err := svc.ForwardAsResponses(context.Background(), c, account, body, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String(), upstream.lastBody, result
}

const codexCustomToolRequest = `{"model":"public-model","input":[
		{"type":"additional_tools","tools":[
			{"type":"namespace","name":"functions","tools":[
				{"type":"custom","name":"exec","description":"Run JavaScript","format":{"type":"grammar"}},
				{"type":"function","name":"wait","parameters":{"type":"object"}}]},
			{"type":"namespace","name":"mcp__cua_repl","tools":[
				{"type":"function","name":"js","parameters":{"type":"object"}}]}]},
		{"role":"user","content":"Read the fixture"}]}`

func TestResponsesNamespacedCustomToolDeclaration(t *testing.T) {
	_, sent, _ := forwardGeminiRelay(t, []byte(codexCustomToolRequest))
	require.ElementsMatch(t, []string{"functions__exec", "functions__wait", "mcp__cua_repl__js"},
		gjson.GetBytes(sent, "tools.#.name").Value())
	require.Equal(t, "string", gjson.GetBytes(sent, "tools.0.input_schema.properties.input.type").Str)
}

func TestGeminiResponsesNamespacedCustomTool(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			upstream := &gemini5MDFixUpstreamStub{respond: func(idx int, _ *http.Request, _ []byte) *http.Response {
				body := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"functions__exec","args":{"input":"text(42)"}}}]},"finishReason":"STOP"}]}`
				contentType := "application/json"
				if idx != 0 {
					body = `{"candidates":[{"content":{"role":"model","parts":[{"text":"42"}]},"finishReason":"STOP"}]}`
				} else if stream {
					body, contentType = "data: "+body+"\n\n", "text/event-stream"
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}
			}}
			svc := newGemini5MDTestService(upstream, &geminiResponsesStateMemoryCache{})
			account := newGemini5MDTestAccount()
			account.Credentials["model_mapping"] = map[string]any{"public-model": "gemini-4-neon"}
			send := func(body string) string {
				c, rec := newAntigravityCompatContext(http.MethodPost, "/v1/responses", []byte(body))
				SetOpenAIHTTPResponseOwner(c, 70, 700)
				_, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(body))
				require.NoError(t, err)
				return rec.Body.String()
			}
			wire := send(fmt.Sprintf(`{"stream":%t,`, stream) + codexCustomToolRequest[1:])
			require.Contains(t, gjson.GetBytes(upstream.capturedBody[0], "tools.0.functionDeclarations.#.name").Value(), "functions__exec")
			response := gjson.Parse(wire)
			if stream {
				require.Contains(t, wire, "response.custom_tool_call_input.done")
				for _, line := range strings.Split(wire, "\n") {
					if payload, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(payload, "type").Str == "response.completed" {
						response = gjson.Get(payload, "response")
					}
				}
			}
			call := response.Get("output.0")
			require.Equal(t, "custom_tool_call", call.Get("type").Str)
			require.Equal(t, "functions", call.Get("namespace").Str)
			require.Equal(t, "exec", call.Get("name").Str)
			require.Equal(t, "text(42)", call.Get("input").Str)
			next := fmt.Sprintf(`{"model":"public-model","previous_response_id":%q,"input":[{"type":"custom_tool_call_output","call_id":%q,"output":"42"}]}`,
				response.Get("id").Str, call.Get("call_id").Str)
			require.Equal(t, "42", gjson.Get(send(next), "output.0.content.0.text").Str)
			history := gjson.GetBytes(upstream.capturedBody[1], "contents")
			require.Equal(t, "functions__exec", history.Get("1.parts.0.functionCall.name").Str)
			require.Equal(t, "text(42)", history.Get("1.parts.0.functionCall.args.input").Str)
			require.Equal(t, "functions__exec", history.Get("2.parts.0.functionResponse.name").Str)
		})
	}
}

func TestGeminiResponsesMappedEffort(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"reasoning":{"effort":"xhigh"},"input":"hello"`, "xhigh"},
		{`"reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"medium"}},{"role":"user","content":"hello"}]`, "medium"},
		{`"reasoning_effort":"max","input":"hello"`, "max"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)),
			}}}
			account := newGemini5MDTestAccount()
			account.Credentials["model_mapping"] = map[string]any{"public-model": "gemini-4-neon", "gemini-4-neon": "unexpected-second-mapping"}
			body := []byte(`{"model":"public-model","max_output_tokens":2048,` + tc.fields + "}")
			c, rec := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			result, err := newGemini5MDTestService(upstream, nil).ForwardAsResponses(context.Background(), c, account, body)
			require.NoError(t, err)
			require.Equal(t, "public-model", gjson.Get(rec.Body.String(), "model").Str)
			require.Equal(t, "gemini-4-neon", result.UpstreamModel)
			cfg := gjson.GetBytes(upstream.requestBodies[0], "generationConfig")
			require.Equal(t, tc.want, cfg.Get("thinkingConfig.thinkingLevel").Str)
			require.Equal(t, tc.want, optionalStringValue(result.ReasoningEffort))
			require.Equal(t, int64(2048), cfg.Get("maxOutputTokens").Int())
		})
	}
}

func TestGeminiMessagesResponsesToolContinuation(t *testing.T) {
	const body = `{"model":"public-model","stream":%t,"input":[
		{"type":"additional_tools","tools":[{"type":"namespace","name":"mcp__test","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}]},
		{"role":"user","content":"get sample"}%s]}`
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			wire, _, _ := forwardGeminiRelay(t, []byte(fmt.Sprintf(body, stream, "")))
			require.NotContains(t, wire, "opaque-fixture")
			items := gjson.Get(wire, "output").Array()
			if stream {
				items = nil
				for _, line := range strings.Split(wire, "\n") {
					if data, ok := strings.CutPrefix(line, "data: "); ok {
						switch gjson.Get(data, "type").Str {
						case "response.output_item.done":
							items = append(items, gjson.Get(data, "item"))
						case "response.completed":
							require.NotEmpty(t, gjson.Get(data, "response.output.0.encrypted_content").Str)
						}
					}
				}
			}
			require.Len(t, items, 3)
			require.NotEmpty(t, items[0].Get("encrypted_content").Str)
			require.True(t, items[0].Get("summary").IsArray())
			require.Equal(t, "checking", items[1].Get("content.0.text").Str)
			require.Equal(t, "mcp__test", items[2].Get("namespace").Str)
			history := "," + items[0].Raw + "," + items[1].Raw + "," + items[2].Raw +
				`,{"type":"function_call_output","call_id":"call_sample","output":[{"type":"input_text","text":"sample"}]}`
			_, sent, _ := forwardGeminiRelay(t, []byte(fmt.Sprintf(body, stream, history)))
			require.JSONEq(t, `[
				{"type":"thinking","thinking":"","signature":"opaque-fixture"},
				{"type":"text","text":"checking"},
				{"type":"tool_use","id":"call_sample","name":"mcp__test__lookup","input":{}}
			]`, gjson.GetBytes(sent, "messages.1.content").Raw)
			require.Equal(t, "call_sample", gjson.GetBytes(sent, "messages.2.content.0.tool_use_id").Str)
			require.Equal(t, "sample", gjson.GetBytes(sent, "messages.2.content.0.content.0.text").Str)
		})
	}
}

func TestGeminiMessagesResponsesEffort(t *testing.T) {
	for _, tc := range []struct{ effort, update, want string }{
		{"xhigh", "", "xhigh"}, {"max", "", "max"}, {"high", "", "high"}, {"low", "", "low"},
		{"xhigh", "medium", "medium"}, {"low", "xhigh", "xhigh"},
	} {
		t.Run(tc.effort+"_"+tc.update, func(t *testing.T) {
			var history []any
			if tc.update != "" {
				history = append(history, map[string]any{"type": "configuration_update", "reasoning": map[string]string{"effort": tc.update}})
			}
			history = append(history, map[string]string{"role": "user", "content": "hello"})
			body, err := json.Marshal(map[string]any{
				"model": "public-model", "input": history, "max_output_tokens": 2048, "reasoning": map[string]string{"effort": tc.effort},
			})
			require.NoError(t, err)
			_, sent, result := forwardGeminiRelay(t, body)
			require.Equal(t, tc.want, gjson.GetBytes(sent, "output_config.effort").Str)
			require.Equal(t, &tc.want, result.ReasoningEffort)
			require.Equal(t, "adaptive", gjson.GetBytes(sent, "thinking.type").Str)
			require.False(t, gjson.GetBytes(sent, "thinking.budget_tokens").Exists())
			require.Equal(t, int64(2048), gjson.GetBytes(sent, "max_tokens").Int())
		})
	}
}

func TestGeminiMessagesResponsesActiveEffortAfterPolicy(t *testing.T) {
	body := []byte(`{"model":"public-model","reasoning":{"effort":"low"},"input":[
		{"type":"configuration_update","reasoning":{"effort":"medium"}},
		{"type":"configuration_update","reasoning":{"effort":"xhigh"}},
		{"type":"configuration_update","reasoning":{"effort":"unknown"}},
		{"role":"user","content":"hello"}
	]}`)
	adjusted, changed, err := ApplyReasoningEffortPolicy(body, "high", nil, ReasoningEffortOverLimitDowngrade)
	require.NoError(t, err)
	require.True(t, changed)
	_, sent, result := forwardGeminiRelay(t, adjusted)
	require.Equal(t, "high", gjson.GetBytes(sent, "output_config.effort").Str)
	require.Equal(t, "high", *result.ReasoningEffort)
}

func TestGeminiMessagesResponsesUnsignedHistoryRetry(t *testing.T) {
	const history = `{"model":"public-model","input":[
		{"role":"user","content":"look up the sample"},
		{"type":"reasoning","encrypted_content":null,"summary":[]},
		{"type":"function_call","call_id":"call_old","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_old","output":[{"type":"input_text","text":"sample"},{"type":"input_image","image_url":"data:image/png;base64,YWJj"}]}
	],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"reasoning":{"effort":"xhigh"}}`
	const rejected = `{"error":{"message":"Function call is missing a thought_signature in functionCall parts."}}`
	for _, success := range []bool{true, false} {
		t.Run(fmt.Sprintf("retry_success=%t", success), func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			bad := func() *http.Response {
				return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(rejected))}
			}
			next := bad()
			if success {
				next = &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(geminiRelayStream))}
			}
			upstream := &httpUpstreamSequenceRecorder{responses: []*http.Response{bad(), next}}
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{
				"api_key": "fixture-key", "model_mapping": map[string]any{"public-model": "gemini-4-neon-cc-format"},
			}}
			_, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(history), nil)
			require.Len(t, upstream.bodies, 2)
			require.Equal(t, "tool_use", gjson.GetBytes(upstream.bodies[0], "messages.1.content.0.type").Str)
			retry := gjson.ParseBytes(upstream.bodies[1])
			require.Equal(t, "xhigh", retry.Get("output_config.effort").Str)
			require.Equal(t, "lookup", retry.Get("tools.0.name").Str)
			require.Equal(t, "text", retry.Get("messages.1.content.0.type").Str)
			require.Contains(t, retry.Get("messages.1.content.0.text").Str, "lookup")
			require.Contains(t, retry.Get("messages.2.content.0.text").Str, "call_old")
			require.Contains(t, retry.Get("messages.2.content").Raw, "sample")
			require.Contains(t, retry.Get("messages.2.content").Raw, "YWJj")
			if success {
				require.NoError(t, err)
				require.Equal(t, 200, rec.Code)
			} else {
				require.Error(t, err)
				require.Equal(t, 400, rec.Code)
				require.Contains(t, rec.Body.String(), "thought_signature")
				var failover *UpstreamFailoverError
				require.NotErrorAs(t, err, &failover)
			}
		})
	}
}
