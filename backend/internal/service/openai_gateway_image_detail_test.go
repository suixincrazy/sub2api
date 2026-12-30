package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestForwardResponsesImageDetail(t *testing.T) {
	const kimi = "moonshotai/Kimi-K3.1-Pro"
	const input = `[
		{"role":"user","content":[{"type":"input_text","text":"inspect"},{"type":"input_image","image_url":"data:image/png;base64,AQID"}]},
		{"type":"message","role":"user","content":[{"type":"input_image","file_id":"file-a","detail":"original"}]},
		{"type":"function_call","call_id":"call_a","name":"preview","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_a","output":[{"type":"input_image","image_url":"https://example.org/a.jpg"},{"type":"input_image","file_id":"file-b","detail":"high"}]},
		{"type":"custom_tool_call","call_id":"call_b","name":"exec","input":"preview"},
		{"type":"custom_tool_call_output","call_id":"call_b","output":[{"type":"input_text","text":"result"},{"type":"input_image","image_url":"data:image/jpeg;base64,BAUG"}]}
	]`
	for _, tc := range []struct {
		name, requested, upstream, want string
	}{
		{"mapped_kimi", "gpt-6.2-sol", kimi, "auto"},
		{"direct_kimi", kimi, kimi, "auto"},
		{"mapped_deepseek", "gpt-6.2-sol", "deepseek-ai/DeepSeek-V4.1-Flash-1214", "auto"},
		{"direct_deepseek", "Deepseek-V4.1-Flash-1214", "Deepseek-V4.1-Flash-1214", "auto"},
		{"mapped_away", kimi, "gpt-6.2-sol", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := openaiMappedDeepSeekResponsesImageAccount()
			account.Credentials["base_url"] = "https://relay.example.com"
			account.Credentials["model_mapping"] = map[string]any{tc.requested: tc.upstream}
			account.Extra["codex_history_filter_enabled"] = true
			body := []byte(`{"model":"` + tc.requested + `","stream":false,"store":false,"input":` + input + `}`)
			c := newDeepSeekChatFallbackContext(t, body)
			c.Request.Header.Set(responsesLiteHeader, "true")
			up := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"id":"resp_img","object":"response","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}`)),
			}}
			svc := &OpenAIGatewayService{cfg: deepSeekChatFallbackTestConfig(), httpUpstream: up}
			_, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.Equal(t, tc.upstream, gjson.GetBytes(up.lastBody, "model").String())
			got := gjson.GetBytes(up.lastBody, "input")
			for _, path := range []string{"0.content.1", "3.output.0", "5.output.1"} {
				require.Equal(t, tc.want, got.Get(path+".detail").String(), path)
			}
			require.Equal(t, "original", got.Get("1.content.0.detail").String())
			require.Equal(t, "high", got.Get("3.output.1.detail").String())
			require.Equal(t, "data:image/jpeg;base64,BAUG", got.Get("5.output.1.image_url").String())
			require.False(t, got.Get("5.output.0.detail").Exists())
		})
	}
}

func TestNativeResponsesLiftedImageDetail(t *testing.T) {
	for _, platform := range []string{PlatformKimi, PlatformDeepseek, PlatformOllamaCloud} {
		t.Run(platform, func(t *testing.T) {
			account := &Account{Platform: platform, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_protocol": APIProtocolResponses}}
			body := []byte(`{"input":[{"type":"function_call_output","call_id":"call_a","output":[
				{"type":"input_image","image_url":"data:image/png;base64,AQID","detail":"original"},
				{"type":"input_image","image_url":"data:image/png;base64,BAUG"}]}]}`)
			got, err := normalizeDeepSeekResponsesRequestBody(account, body)
			require.NoError(t, err)
			parts := gjson.GetBytes(got, "input.1.content")
			require.Equal(t, "input_image", parts.Get("1.type").String())
			if platform == PlatformOllamaCloud {
				require.False(t, parts.Get("1.detail").Exists())
				require.False(t, parts.Get("2.detail").Exists())
				return
			}
			require.Equal(t, "original", parts.Get("1.detail").String())
			require.Equal(t, "auto", parts.Get("2.detail").String())
		})
	}
}
