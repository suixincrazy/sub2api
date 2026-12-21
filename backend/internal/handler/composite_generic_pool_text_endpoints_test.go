//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ---- composite generic Responses / ChatCompletions 池化（B2）测试 ----
//
// 复用 composite_generic_pool_messages_test.go（B1）的假上游 / usage 捕获 / harness
// 组装手法：池候选 ctx + composite 分组身份 + RunModeSimple 跳过计费，委派链与
// generic 转换链分别挂 openAIUpstream / gwUpstream 假上游。

func poolResponsesBody() string {
	return `{"model":"my-model","stream":false,"input":"hello","max_output_tokens":64}`
}

func poolChatCompletionsBody() string {
	return `{"model":"my-model","stream":false,"messages":[{"role":"user","content":"hello"}]}`
}

// poolKimiResponsesAccount 固定 responses 协议的 kimi 账号（UsesNativeCNResponses）：
// Responses 入站按原生 Responses 端点委派。
func poolKimiResponsesAccount(id int64, groupID int64, priority int) *service.Account {
	return &service.Account{
		ID: id, Name: fmt.Sprintf("kimi-resp-%d", id), Platform: service.PlatformKimi,
		Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
		Concurrency: 1, Priority: priority,
		AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: groupID}},
		Credentials: map[string]any{
			"api_key":       "kimi-resp-key",
			"base_url":      "https://kimi.example/v1",
			"api_protocol":  service.APIProtocolResponses,
			"model_mapping": map[string]any{"my-model": "kimi-k3"},
		},
	}
}

// poolZhipuAdaptiveAccount 无原生 Responses 端点的 adaptive 国产账号（GLM 平台）：
// Responses 入站不委派（走既有 generic 转换链）。
func poolZhipuAdaptiveAccount(id int64, groupID int64, priority int) *service.Account {
	return &service.Account{
		ID: id, Name: fmt.Sprintf("zhipu-adaptive-%d", id), Platform: service.PlatformZhipu,
		Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
		Concurrency: 1, Priority: priority,
		AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: groupID}},
		Credentials: map[string]any{
			"api_key":       "zhipu-adaptive-key",
			"api_protocol":  service.APIProtocolAdaptive,
			"api_base_urls": map[string]any{"anthropic": "https://zhipu-adaptive.example"},
			"model_mapping": map[string]any{"my-model": "glm-4.7"},
		},
	}
}

// anthropicMessagesSSEStreamResponse 返回一段完整的 Anthropic Messages SSE 流。
// generic Responses/CC → Anthropic 转换链强制上游流式（clientStream 无关），假上游
// 必须以 SSE 回包，缓冲转换链聚合成入站协议格式写回。
func anthropicMessagesSSEStreamResponse() *http.Response {
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_pool_sse","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":12,"output_tokens":1}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi from anthropic"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req-native-pool-sse"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
}

// 池选中纯 OpenAI 族账号（国产 CC 固定）：Responses 入站委派 OpenAI 网关
// Responses 链（链内降级 Responses→CC 直转原生 CC 端点），响应以 Responses 格式
// 写回，usage 适配进既有 RecordUsage 流（token 计数与模型映射链不丢）。
func TestCompositePoolResponsesDelegatesPureOpenAIFamilyAccount(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolKimiAccount(42101, 41011, 0)})
	h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return chatCompletionsOKResponse("kimi-k3", 11, 7)
	}

	c, rec := h.newRequest(t, "/v1/responses", poolResponsesBody(), service.PlatformAnthropic, service.PlatformKimi)
	h.handler.Responses(c)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "response", gjson.GetBytes(rec.Body.Bytes(), "object").String(),
		"委派链响应必须是 OpenAI Responses 格式")
	require.Equal(t, int64(11), gjson.GetBytes(rec.Body.Bytes(), "usage.input_tokens").Int())
	require.Equal(t, int64(7), gjson.GetBytes(rec.Body.Bytes(), "usage.output_tokens").Int())

	// 假上游收到的是 Responses→CC 降级转换后的 Chat Completions 请求（链内分流生效）。
	calls := h.openAIUpstream.snapshot()
	require.Len(t, calls, 1)
	require.True(t, strings.HasSuffix(calls[0].Path, "/chat/completions"), "upstream path=%s", calls[0].Path)
	require.Contains(t, string(calls[0].Body), `"model":"kimi-k3"`, "账号级 model_mapping 必须生效")
	require.Contains(t, calls[0].Authorization, "kimi-key")
	require.Empty(t, h.gwUpstream.snapshot(), "纯 OpenAI 族账号不得走 generic 转换链")

	// usage 适配记录已提交：token 计数与模型映射链进入 usage 行。
	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.Equal(t, 11, logs[0].InputTokens)
	require.Equal(t, 7, logs[0].OutputTokens)
	require.EqualValues(t, 42101, logs[0].AccountID)
	require.Equal(t, "my-model", logs[0].Model, "公开请求模型作为计费/展示模型记录")
	require.NotNil(t, logs[0].UpstreamModel)
	require.Equal(t, "kimi-k3", *logs[0].UpstreamModel)
}

// 池选中固定 responses 协议的国产账号（UsesNativeCNResponses）：Responses 入站
// 委派 OpenAI 链直连原生 Responses 端点（零转换）。
func TestCompositePoolResponsesDelegatesNativeCNResponsesAccount(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolKimiResponsesAccount(42151, 41011, 0)})
	h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return openAIResponsesOKResponse("my-model", 13, 8)
	}

	c, rec := h.newRequest(t, "/v1/responses", poolResponsesBody(), service.PlatformAnthropic, service.PlatformKimi)
	h.handler.Responses(c)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int64(13), gjson.GetBytes(rec.Body.Bytes(), "usage.input_tokens").Int())
	require.Equal(t, int64(8), gjson.GetBytes(rec.Body.Bytes(), "usage.output_tokens").Int())

	calls := h.openAIUpstream.snapshot()
	require.Len(t, calls, 1)
	require.True(t, strings.HasSuffix(calls[0].Path, "/responses"), "upstream path=%s", calls[0].Path)
	require.False(t, strings.HasSuffix(calls[0].Path, "/chat/completions"), "原生 Responses 账号不得降级 CC")
	require.Empty(t, h.gwUpstream.snapshot())

	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.Equal(t, 13, logs[0].InputTokens)
	require.Equal(t, 8, logs[0].OutputTokens)
	require.EqualValues(t, 42151, logs[0].AccountID)
}

// 池选中 anthropic 原生账号：走既有 generic Responses→Anthropic 转换链（假上游
// 收到 {base}/v1/messages），不委派 OpenAI 链。
func TestCompositePoolResponsesAnthropicAccountUsesGenericConversion(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolAnthropicAccount(42201, 41011, 0)})
	h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return anthropicMessagesSSEStreamResponse()
	}

	c, rec := h.newRequest(t, "/v1/responses", poolResponsesBody(), service.PlatformAnthropic, service.PlatformKimi)
	h.handler.Responses(c)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int64(12), gjson.GetBytes(rec.Body.Bytes(), "usage.input_tokens").Int())
	require.Equal(t, int64(5), gjson.GetBytes(rec.Body.Bytes(), "usage.output_tokens").Int())
	require.Equal(t, "hi from anthropic", gjson.GetBytes(rec.Body.Bytes(), "output.0.content.0.text").String())

	calls := h.gwUpstream.snapshot()
	require.Len(t, calls, 1)
	require.True(t, strings.HasSuffix(calls[0].Path, "/v1/messages"), "upstream path=%s", calls[0].Path)
	require.Equal(t, "anthropic-key", calls[0].APIKeyHeader)
	require.Empty(t, h.openAIUpstream.snapshot(), "anthropic 账号不得委派 OpenAI 链")

	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.Equal(t, 12, logs[0].InputTokens)
	require.Equal(t, 5, logs[0].OutputTokens)
}

func TestCompositePoolResponsesAutomationRunAfterSignedReasoning(t *testing.T) {
	const model = "gemini-4-neon-cc-format"
	account := poolAnthropicAccount(42201, 41011, 0)
	account.Credentials["model_mapping"] = map[string]any{"my-model": model}
	h := newCompositePoolMessagesHarness(t, []*service.Account{account})
	h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return anthropicMessagesSSEStreamResponse()
	}
	signed := apicompat.AnthropicToResponsesResponse(&apicompat.AnthropicResponse{
		Model: model, Content: []apicompat.AnthropicContentBlock{{Type: "thinking", Thinking: "sample", Signature: "test-signature"}},
	})
	body := `{"model":"my-model","stream":true,"reasoning":{"effort":"xhigh"},"input":[
		{"role":"user","content":"start"},
		{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"sample result"},
		{"type":"reasoning","encrypted_content":` + mustJSON(t, signed.Output[0].EncryptedContent) + `},
		{"type":"function_call_output","namespace":"agent","name":"automation_run","output":` + mustJSON(t, agentHeartbeat) + `},
		{"role":"developer","content":"heartbeat rules"}
	]}`
	c, rec := h.newRequest(t, "/v1/responses", body, service.PlatformAnthropic, service.PlatformKimi)
	h.handler.Responses(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	calls := h.gwUpstream.snapshot()
	require.Len(t, calls, 1)
	msgs := gjson.GetBytes(calls[0].Body, "messages").Array()
	require.NotEmpty(t, msgs)
	last := msgs[len(msgs)-1]
	require.Equal(t, "user", last.Get("role").String())
	require.Contains(t, last.Get("content").String(), "Report sample A")
	require.Contains(t, last.Get("content").String(), "heartbeat rules")
	require.Empty(t, gjson.GetBytes(calls[0].Body, "system").String())
	require.Contains(t, string(calls[0].Body), "sample result")
	require.Contains(t, string(calls[0].Body), "test-signature")
	require.Equal(t, "xhigh", gjson.GetBytes(calls[0].Body, "output_config.effort").String())
}

func TestCompositePoolResponsesGeminiModelTurnError(t *testing.T) {
	const msg = "Requests ending with a model turn are not supported."
	const raw = `{"error":{"message":"` + msg + `","code":400,"status":"INVALID_ARGUMENT"}}`
	event := "event: error\ndata: " + `{"type":"error","error":{"type":"api_error","message":` + mustJSON(t, "Upstream HTTP 400: "+raw) + "}}\n\n"
	for _, tc := range []struct {
		name                             string
		stream, direct, started, visible bool
	}{
		{name: "stream", stream: true},
		{name: "buffered"},
		{name: "direct", direct: true},
		{name: "metadata only", stream: true, started: true},
		{name: "visible output", stream: true, started: true, visible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := []*service.Account{poolAnthropicAccount(42201, 41011, 0), poolAnthropicAccount(42202, 41011, 1)}
			for _, a := range accounts {
				a.Credentials["model_mapping"] = map[string]any{"my-model": "gemini-4-neon-cc-format"}
			}
			h := newCompositePoolMessagesHarness(t, accounts)
			h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
				status, media, data := http.StatusOK, "text/event-stream", event
				if tc.direct {
					status, media, data = http.StatusBadRequest, "application/json", raw
				} else if tc.started {
					if tc.visible {
						data = `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}

` + data
					}
					data = `data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[]}}` + "\n\n" + data
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(data))}
			}
			body := fmt.Sprintf(`{"model":"my-model","stream":%t,"input":"sample"}`, tc.stream)
			c, rec := h.newRequest(t, "/v1/responses", body, service.PlatformAnthropic, service.PlatformKimi)
			h.handler.Responses(c)
			if tc.visible {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed"))
				require.Contains(t, rec.Body.String(), "invalid_request_error")
				require.NotContains(t, rec.Body.String(), "response.completed")
			} else {
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
				require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.code").String())
			}
			require.Contains(t, rec.Body.String(), msg)
			require.NotContains(t, rec.Body.String(), "Upstream HTTP")
			require.Len(t, h.gwUpstream.snapshot(), 1)
		})
	}
}

// Responses 委派链返回 failover 错误：走既有 failover 语义换号重选，改用
// anthropic 原生账号的 generic 转换链完成请求。
func TestCompositePoolResponsesEmptyTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, stop         string
		recover, heartbeat bool
		status, attempts   int
	}{
		{"recover on backup", "end_turn", true, false, 200, 2},
		{"exhaust once", "end_turn", false, false, 502, 2},
		{"explicit refusal", "refusal", false, false, 400, 1},
		{"recover after heartbeat", "end_turn", true, true, 200, 2},
		{"exhaust after heartbeat", "end_turn", false, true, 200, 2},
		{"refusal after heartbeat", "refusal", false, true, 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{poolAnthropicAccount(42201, 41011, 0), poolAnthropicAccount(42202, 41011, 1)})
			if tc.heartbeat {
				h.handler.cfg.Gateway.StreamKeepaliveInterval = 1
			}
			h.gwUpstream.respond = func(_ compositePoolUpstreamCall, index int) *http.Response {
				if tc.heartbeat && index == 0 {
					time.Sleep(1250 * time.Millisecond)
				}
				if tc.recover && index > 0 {
					return anthropicMessagesSSEStreamResponse()
				}
				data := fmt.Sprintf(`data: {"type":"message_start","message":{"id":"empty","type":"message","role":"assistant","content":[],"usage":{"input_tokens":33}}}

data: {"type":"message_delta","delta":{"stop_reason":"%s"},"usage":{"output_tokens":0}}

data: {"type":"message_stop"}

`, tc.stop)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}
			}
			c, rec := h.newRequest(t, "/v1/responses", `{"model":"my-model","stream":true,"input":"hello"}`, service.PlatformAnthropic, service.PlatformKimi)
			h.handler.Responses(c)
			calls := h.gwUpstream.snapshot()
			require.Len(t, calls, tc.attempts)
			if len(calls) == 2 {
				require.NotEqual(t, calls[0].AccountID, calls[1].AccountID)
			}
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.heartbeat {
				require.Contains(t, rec.Body.String(), ": keepalive\n\n")
				require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
			}
			if tc.recover {
				require.NotContains(t, rec.Body.String(), "response.failed")
				require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.completed"))
				require.NotContains(t, rec.Body.String(), "empty")
				logs := h.usageRepo.snapshot()
				require.Len(t, logs, 1)
				require.Equal(t, 12, logs[0].InputTokens)
				require.Equal(t, calls[1].AccountID, logs[0].AccountID)
			} else {
				require.NotContains(t, rec.Body.String(), "response.completed")
				if tc.heartbeat {
					require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed"))
					if tc.stop == "refusal" {
						require.Contains(t, rec.Body.String(), "refusal")
					}
				} else {
					require.NotEmpty(t, gjson.Get(rec.Body.String(), "error.message").String())
				}
			}
		})
	}
}

func TestCompositePoolResponsesDelegationFailoverSwitchesAccount(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{
		poolKimiAccount(42301, 41011, 0),
		poolAnthropicAccount(42302, 41011, 5),
	})
	h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return anthropicMessagesSSEStreamResponse()
	}
	// kimi 假上游默认回 500（respond 为 nil 时的兜底响应即 500）。

	c, rec := h.newRequest(t, "/v1/responses", poolResponsesBody(), service.PlatformAnthropic, service.PlatformKimi)
	h.handler.Responses(c)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int64(12), gjson.GetBytes(rec.Body.Bytes(), "usage.input_tokens").Int(),
		"failover 后应由 anthropic 账号的 generic 转换链完成请求")

	// 第一次委派失败（CC 上游 500），第二次走 generic 转换链。
	require.Len(t, h.openAIUpstream.snapshot(), 1)
	require.Len(t, h.gwUpstream.snapshot(), 1)
	require.True(t, strings.HasSuffix(h.gwUpstream.snapshot()[0].Path, "/v1/messages"))

	selected, ok := c.Get(opsAccountIDKey)
	require.True(t, ok)
	require.EqualValues(t, 42302, selected, "ops 记录最终选中的 anthropic 账号")

	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.EqualValues(t, 42302, logs[0].AccountID)
}

// 池选中纯 OpenAI 族账号（国产 CC 固定）：CC 入站委派 OpenAI 网关 CC 链，同族
// 零转换直转原生 CC 端点，响应与 usage 走既有链路。
func TestCompositePoolChatCompletionsDelegatesPureOpenAIFamilyAccount(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolKimiAccount(42401, 41011, 0)})
	h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return chatCompletionsOKResponse("kimi-k3", 11, 7)
	}

	c, rec := h.newRequest(t, "/v1/chat/completions", poolChatCompletionsBody(), service.PlatformAnthropic, service.PlatformKimi)
	h.handler.ChatCompletions(c)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "hi from kimi-k3", gjson.GetBytes(rec.Body.Bytes(), "choices.0.message.content").String(),
		"同族 CC 入站零转换，响应为 Chat Completions 格式")
	require.Equal(t, int64(11), gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens").Int())

	calls := h.openAIUpstream.snapshot()
	require.Len(t, calls, 1)
	require.True(t, strings.HasSuffix(calls[0].Path, "/chat/completions"), "upstream path=%s", calls[0].Path)
	require.Contains(t, string(calls[0].Body), `"model":"kimi-k3"`, "账号级 model_mapping 必须生效")
	require.Contains(t, calls[0].Authorization, "kimi-key")
	require.Empty(t, h.gwUpstream.snapshot(), "纯 OpenAI 族账号不得走 generic 转换链")

	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.Equal(t, 11, logs[0].InputTokens)
	require.Equal(t, 7, logs[0].OutputTokens)
	require.EqualValues(t, 42401, logs[0].AccountID)
	require.Equal(t, "my-model", logs[0].Model)
	require.NotNil(t, logs[0].UpstreamModel)
	require.Equal(t, "kimi-k3", *logs[0].UpstreamModel)
}

// 委派链流中断（已向客户端写出内容、无法 failover）：与 OpenAI handler 同语义，
// 上游已计量的部分 usage 照常入账（#5148），不得静默漏记。
func TestCompositePoolChatCompletionsDelegatedStreamTruncationRecordsPartialUsage(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolKimiAccount(42405, 41011, 0)})
	h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		stream := "data: {\"id\":\"chatcmpl-cut\",\"object\":\"chat.completion.chunk\",\"model\":\"kimi-k3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(io.MultiReader(strings.NewReader(stream), iotest.ErrReader(io.ErrUnexpectedEOF))),
		}
	}

	body := `{"model":"my-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	c, _ := h.newRequest(t, "/v1/chat/completions", body, service.PlatformAnthropic, service.PlatformKimi)
	h.handler.ChatCompletions(c)

	require.Len(t, h.openAIUpstream.snapshot(), 1)
	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1, "流中断的委派结果必须入账")
	require.EqualValues(t, 42405, logs[0].AccountID)
}

// 池选中 adaptive 多协议账号：CC 入站由 OpenAI CC 链直转供应商原生 CC 端点
// （入站同族优先，零转换；与其在纯 OpenAI 族池中的行为一致），不走 CC→Anthropic
// 既有转换链。
func TestCompositePoolChatCompletionsAdaptiveAccountDelegatesNativeCC(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolAdaptiveKimiAccount(42451, 41011, 0)})
	h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return chatCompletionsOKResponse("claude-sonnet-4-5", 9, 4)
	}

	c, rec := h.newRequest(t, "/v1/chat/completions", poolChatCompletionsBody(), service.PlatformAnthropic, service.PlatformKimi)
	h.handler.ChatCompletions(c)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int64(9), gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens").Int())

	calls := h.openAIUpstream.snapshot()
	require.Len(t, calls, 1)
	require.True(t, strings.HasSuffix(calls[0].Path, "/chat/completions"), "upstream path=%s", calls[0].Path)
	require.Empty(t, h.gwUpstream.snapshot(), "adaptive 账号 CC 入站走原生 CC，不经 generic 转换链")

	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.Equal(t, 9, logs[0].InputTokens)
	require.Equal(t, 4, logs[0].OutputTokens)
	require.EqualValues(t, 42451, logs[0].AccountID)
}

// 池选中 anthropic 原生账号：CC 入站走既有 generic CC→Anthropic 转换链（假上游
// 收到 {base}/v1/messages），不委派 OpenAI 链。
func TestCompositePoolChatCompletionsAnthropicAccountUsesGenericConversion(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolAnthropicAccount(42501, 41011, 0)})
	h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return anthropicMessagesSSEStreamResponse()
	}

	c, rec := h.newRequest(t, "/v1/chat/completions", poolChatCompletionsBody(), service.PlatformAnthropic, service.PlatformKimi)
	h.handler.ChatCompletions(c)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, int64(12), gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens").Int())

	calls := h.gwUpstream.snapshot()
	require.Len(t, calls, 1)
	require.True(t, strings.HasSuffix(calls[0].Path, "/v1/messages"), "upstream path=%s", calls[0].Path)
	require.Empty(t, h.openAIUpstream.snapshot(), "anthropic 账号不得委派 OpenAI 链")

	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.Equal(t, 12, logs[0].InputTokens)
	require.Equal(t, 5, logs[0].OutputTokens)
}

// CC 委派链返回 failover 错误：走既有 failover 语义换号重选，改用 anthropic
// 原生账号的 generic 转换链完成请求。
func TestCompositePoolChatCompletionsDelegationFailoverSwitchesAccount(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{
		poolKimiAccount(42601, 41011, 0),
		poolAnthropicAccount(42602, 41011, 5),
	})
	h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return anthropicMessagesSSEStreamResponse()
	}
	// kimi 假上游默认回 500（respond 为 nil 时的兜底响应即 500）。

	c, rec := h.newRequest(t, "/v1/chat/completions", poolChatCompletionsBody(), service.PlatformAnthropic, service.PlatformKimi)
	h.handler.ChatCompletions(c)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int64(12), gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens").Int(),
		"failover 后应由 anthropic 账号的 generic 转换链完成请求")

	require.Len(t, h.openAIUpstream.snapshot(), 1)
	require.Len(t, h.gwUpstream.snapshot(), 1)
	require.True(t, strings.HasSuffix(h.gwUpstream.snapshot()[0].Path, "/v1/messages"))

	selected, ok := c.Get(opsAccountIDKey)
	require.True(t, ok)
	require.EqualValues(t, 42602, selected, "ops 记录最终选中的 anthropic 账号")

	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.EqualValues(t, 42602, logs[0].AccountID)
}

// B2 端点委派分发谓词与结果适配器（图片计费字段）的纯函数契约。
func TestCompositePoolTextEndpointDelegationPredicates(t *testing.T) {
	// Responses 入站：纯 OpenAI 族与原生 Responses 账号 → 委派。
	require.True(t, compositePoolAccountDelegatesResponsesToOpenAI(poolKimiAccount(1, 1, 0)))
	require.True(t, compositePoolAccountDelegatesResponsesToOpenAI(&service.Account{Platform: service.PlatformOpenAI}))
	require.True(t, compositePoolAccountDelegatesResponsesToOpenAI(&service.Account{Platform: service.PlatformGrok}))
	require.True(t, compositePoolAccountDelegatesResponsesToOpenAI(poolKimiResponsesAccount(2, 1, 0)))
	// 有原生 Responses 端点的 adaptive 账号同样委派（入站同族零转换）。
	require.True(t, compositePoolAccountDelegatesResponsesToOpenAI(poolAdaptiveKimiAccount(3, 1, 0)))

	// anthropic 原生 / gemini / antigravity / 无原生 Responses 的 adaptive → 既有转换。
	require.False(t, compositePoolAccountDelegatesResponsesToOpenAI(poolAnthropicAccount(4, 1, 0)))
	require.False(t, compositePoolAccountDelegatesResponsesToOpenAI(&service.Account{Platform: service.PlatformGemini}))
	require.False(t, compositePoolAccountDelegatesResponsesToOpenAI(&service.Account{Platform: service.PlatformAntigravity}))
	require.False(t, compositePoolAccountDelegatesResponsesToOpenAI(poolZhipuAdaptiveAccount(5, 1, 0)))
	require.False(t, compositePoolAccountDelegatesResponsesToOpenAI(nil))

	// CC 入站：OpenAI 兼容族（含 adaptive，链内直转原生 CC）→ 委派。
	require.True(t, compositePoolAccountDelegatesChatCompletionsToOpenAI(poolKimiAccount(6, 1, 0)))
	require.True(t, compositePoolAccountDelegatesChatCompletionsToOpenAI(poolAdaptiveKimiAccount(7, 1, 0)))
	require.True(t, compositePoolAccountDelegatesChatCompletionsToOpenAI(poolZhipuAdaptiveAccount(8, 1, 0)))
	require.True(t, compositePoolAccountDelegatesChatCompletionsToOpenAI(&service.Account{Platform: service.PlatformGrok}))

	// anthropic-协议 / gemini / antigravity → 既有转换。
	require.False(t, compositePoolAccountDelegatesChatCompletionsToOpenAI(poolAnthropicAccount(9, 1, 0)))
	require.False(t, compositePoolAccountDelegatesChatCompletionsToOpenAI(&service.Account{Platform: service.PlatformGemini}))
	require.False(t, compositePoolAccountDelegatesChatCompletionsToOpenAI(&service.Account{Platform: service.PlatformAntigravity}))
	require.False(t, compositePoolAccountDelegatesChatCompletionsToOpenAI(nil))

	// 结果适配：图片/搜索计费字段逐字段映射，nil 安全。
	require.Nil(t, adaptOpenAIForwardResultToForwardResult(nil))
	adapted := adaptOpenAIForwardResultToForwardResult(&service.OpenAIForwardResult{
		ImageCount:         2,
		ImageSize:          "2K",
		ImageInputSize:     "1K",
		ImageOutputSize:    "2K",
		ImageOutputSizes:   []string{"2K", "2K"},
		ImageSizeSource:    "response",
		ImageSizeBreakdown: map[string]int{"2K": 2},
		SearchCount:        3,
	})
	require.Equal(t, 2, adapted.ImageCount)
	require.Equal(t, "2K", adapted.ImageSize)
	require.Equal(t, "1K", adapted.ImageInputSize)
	require.Equal(t, "2K", adapted.ImageOutputSize)
	require.Equal(t, []string{"2K", "2K"}, adapted.ImageOutputSizes)
	require.Equal(t, "response", adapted.ImageSizeSource)
	require.Equal(t, map[string]int{"2K": 2}, adapted.ImageSizeBreakdown)
	require.Equal(t, 3, adapted.SearchCount)
}

// openAIResponsesOKResponse 返回一份带 usage 的非流式 Responses 成功响应。
func openAIResponsesOKResponse(model string, inputTokens, outputTokens int) *http.Response {
	body := fmt.Sprintf(
		`{"id":"resp_pool","object":"response","created_at":1,"status":"completed","model":%q,"output":[],"usage":{"input_tokens":%d,"output_tokens":%d}}`,
		model, inputTokens, outputTokens)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"req-resp-pool"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
