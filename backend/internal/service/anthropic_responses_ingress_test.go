//go:build unit

package service

import (
	"bytes"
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

func TestAccountTestAnthropicResponses(t *testing.T) {
	a := newAnthropicAPIKeyAccountForTest()
	a.Credentials["model_mapping"] = map[string]any{"alias": "claude-sonnet-4-6"}
	for _, valid := range []bool{true, false} {
		payload := anthropicStreamWithMidStreamText()
		if !valid {
			payload = anthropicStreamTruncatedBeforeMessageDelta()
		}
		up := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
			StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(payload)),
		}}
		s := &AccountTestService{
			accountRepo:    &mockAccountRepoForGemini{accountsByID: map[int64]*Account{a.ID: a}},
			gatewayService: &GatewayService{cfg: &config.Config{}, httpUpstream: up},
		}
		c, rec := newTestContext()
		c.Request.Header.Set("Authorization", "Bearer admin-fixture")
		err := s.TestAccountConnection(c, a.ID, "alias", "", "responses")
		require.Equal(t, "/v1/messages", up.lastReq.URL.Path)
		require.Empty(t, up.lastReq.Header.Get("Authorization"))
		require.Equal(t, "claude-sonnet-4-6", gjson.GetBytes(up.lastBody, "model").String())
		require.Equal(t, keepalivePrompt, gjson.GetBytes(up.lastBody, "messages.0.content").String())
		if valid {
			require.NoError(t, err)
			require.Contains(t, rec.Body.String(), `"text":"first"`)
			require.Contains(t, rec.Body.String(), `"success":true`)
		} else {
			require.Error(t, err)
			require.Contains(t, rec.Body.String(), `"type":"error"`)
			require.NotContains(t, rec.Body.String(), `"success":true`)
		}
	}
}

func TestAnthropicResponsesIngressRejectsInvalidInputBeforeForwarding(t *testing.T) {
	for _, body := range []string{
		`{"model":"claude-sonnet-4-6","input":null}`,
		`{"model":"claude-sonnet-4-6","input":{"text":"hi"}}`,
		`{"model":"claude-sonnet-4-6","input":"hi","previous_response_id":"resp_previous"}`,
	} {
		up := &anthropicHTTPUpstreamRecorder{}
		gateway := &GatewayService{cfg: &config.Config{}, httpUpstream: up}
		c, w := newTestContext()
		_, err := gateway.ForwardAsResponses(t.Context(), c, newAnthropicAPIKeyAccountForTest(), []byte(body), nil)
		require.Error(t, err)
		require.Nil(t, up.lastReq)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Equal(t, "invalid_request_error", gjson.Get(w.Body.String(), "error.code").String())
	}
}

func TestAnthropicResponsesIngress(t *testing.T) {
	var data, aws bytes.Buffer
	for _, line := range strings.Split(anthropicStreamWithMidStreamText(), "\n") {
		if raw, ok := strings.CutPrefix(line, "data: "); ok {
			fmt.Fprintf(&data, ": keep-alive\ndata:%s\n\n", raw)
			aws.Write(bedrockChunkFrame(raw))
		}
	}
	for _, tc := range []struct{ name, contentType, payload string }{
		{"data_only", "text/event-stream", data.String()},
		{"mislabeled", "application/json", anthropicStreamWithMidStreamText()},
		{"json", "application/json; charset=utf-8", `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"firstsecond"}],"stop_reason":"end_turn","usage":{"input_tokens":20,"cache_read_input_tokens":11,"output_tokens":42}}`},
		{"bedrock", "application/vnd.amazon.eventstream", aws.String()},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				a := newAnthropicAPIKeyAccountForTest()
				if tc.name == "bedrock" {
					a = newBedrockErrorTestAccount()
				}
				a.Credentials["model_mapping"] = map[string]any{"alias": "claude-sonnet-4-5"}
				up := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {tc.contentType}},
					Body: io.NopCloser(strings.NewReader(tc.payload)),
				}}
				gateway := &GatewayService{cfg: &config.Config{}, httpUpstream: up}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				body := fmt.Sprintf(`{"model":"alias","instructions":"be brief","input":"hello","max_output_tokens":64,"stream":%t}`, stream)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
				result, err := gateway.ForwardAsResponses(t.Context(), c, a, []byte(body), nil)
				require.NoError(t, err)
				require.Equal(t, 200, w.Code)
				require.Equal(t, stream, result.Stream)
				require.Equal(t, 20, result.Usage.InputTokens)
				require.Equal(t, 11, result.Usage.CacheReadInputTokens)
				require.Equal(t, 42, result.Usage.OutputTokens)
				require.Equal(t, "hello", gjson.GetBytes(up.lastBody, "messages.0.content").String())
				require.Equal(t, int64(64), gjson.GetBytes(up.lastBody, "max_tokens").Int())
				require.False(t, gjson.GetBytes(up.lastBody, "input").Exists())
				if a.IsBedrock() {
					require.Equal(t, "bedrock-runtime.us-east-1.amazonaws.com", up.lastReq.URL.Host)
					require.Contains(t, up.lastReq.URL.Path, "/invoke-with-response-stream")
					require.True(t, gjson.GetBytes(up.lastBody, "anthropic_version").Exists())
				} else {
					require.Equal(t, "/v1/messages", up.lastReq.URL.Path)
					require.Equal(t, "claude-sonnet-4-5", gjson.GetBytes(up.lastBody, "model").String())
				}
				response := gjson.Parse(w.Body.String())
				if stream {
					events := compatResponsesSSEEvents(t, w.Body.String())
					require.NotEmpty(t, events)
					require.Equal(t, "response.created", events[0].Get("type").String())
					require.Contains(t, w.Body.String(), "response.output_text.delta")
					require.Equal(t, "response.completed", events[len(events)-1].Get("type").String())
					response = events[len(events)-1].Get("response")
				}
				require.Equal(t, "alias", response.Get("model").String())
				require.Equal(t, "firstsecond", response.Get("output.0.content.0.text").String())
				require.Equal(t, int64(42), response.Get("usage.output_tokens").Int())
			})
		}
	}
}
