//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexhistory"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodexHistoryFilterSurvivesAccountTransformsAndRetries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, kind := range []string{AccountTypeAPIKey, AccountTypeOAuth, AccountTypeSetupToken} {
		for _, passthrough := range []bool{false, true} {
			name := kind + "/normal"
			if passthrough {
				name = kind + "/passthrough"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					repo := &anthropicWindowLimitRepo{}
					account := &Account{ID: 900, Platform: PlatformOpenAI, Type: kind, Status: StatusActive, Schedulable: true, Concurrency: 1,
						Credentials: map[string]any{"api_key": "test", "access_token": "test", "chatgpt_account_id": "test", "base_url": "https://api.example.invalid"},
						Extra:       map[string]any{"openai_passthrough": passthrough},
					}
					cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
					rl := NewRateLimitService(repo, nil, cfg, nil, nil)
					upstream := &retry429Upstream{t: t, repo: repo, accountID: account.ID}
					upstream.respond = func(attempt int, request *http.Request) *http.Response {
						require.NotEmpty(t, request.Header.Get("session-id"), "Codex session-id header must survive history filtering")
						require.NotEmpty(t, request.Header.Get("thread-id"), "Codex thread-id header must survive history filtering")
						require.NotEmpty(t, request.Header.Get("x-codex-window-id"), "Codex window header must survive history filtering")
						if kind == AccountTypeAPIKey {
							require.Equal(t, "11111111-2222-4333-8444-555555555555", request.Header.Get("session-id"))
							require.Equal(t, "66666666-7777-4888-8999-aaaaaaaaaaaa", request.Header.Get("thread-id"))
						}
						body, err := io.ReadAll(request.Body)
						require.NoError(t, err)
						require.Equal(t, gjson.False, gjson.GetBytes(body, "store").Type)
						require.Equal(t, "xhigh", gjson.GetBytes(body, "reasoning.effort").String())
						require.Contains(t, gjson.GetBytes(body, "include").String(), "reasoning.encrypted_content")
						require.NotContains(t, string(body), "foreign-ciphertext")
						var sawWebSearch, sawAgent, sawDeclaration bool
						for _, item := range gjson.GetBytes(body, "input").Array() {
							require.NotEqual(t, "reasoning", item.Get("type").String())
							require.False(t, item.Get("id").Exists())
							switch item.Get("type").String() {
							case "additional_tools":
								sawDeclaration = true
								require.Equal(t, "lookup", item.Get("tools.0.name").String())
							case "web_search_call":
								sawWebSearch = true
								require.Equal(t, "release notes", item.Get("action.query").String())
								require.Equal(t, "completed", item.Get("status").String())
							case "agent_message":
								sawAgent = true
								require.Equal(t, "/root/review", item.Get("author").String())
								require.Equal(t, "input_text", item.Get("content.1.type").String())
								require.Equal(t, "Portable agent result.", item.Get("content.1.text").String())
								require.False(t, item.Get("content.1.encrypted_content").Exists())
								require.Equal(t, "input_text", item.Get("content.2.type").String())
								require.Contains(t, item.Get("content.2.text").String(), "gAAAAAB-foreign-agent-ciphertext")
								require.Contains(t, item.Get("content.2.text").String(), "plaintext is unavailable")
								require.False(t, item.Get("content.2.encrypted_content").Exists())
							}
						}
						require.True(t, sawDeclaration, "tool declarations survive with portable IDs stripped")
						require.True(t, sawWebSearch, "search history must survive account transforms")
						require.True(t, sawAgent, "agent task/result history must survive account transforms")
						require.EqualValues(t, len(body), request.ContentLength)
						if attempt == 1 {
							return &http.Response{StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"rate_limit_error","message":"slow down"}}`))}
						}
						response := `{"id":"resp_ok","object":"response","status":"completed","model":"gpt-5.4","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`
						contentType := "application/json"
						if gjson.GetBytes(body, "stream").Bool() {
							contentType = "text/event-stream"
							response = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + response + "}\n\n"
						}
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(response))}
					}
					svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, rateLimitService: rl}
					rl.SetAccountRuntimeBlocker(svc)
					c, _ := newTransportFailoverTestContext(t)
					c.Request.Header.Set("originator", "Codex Desktop")
					c.Request.Header.Set("user-agent", "Codex Desktop/0.174.0 (Windows 10.0.19045; x86_64) dumb (codex_desktop; 26.1201.41126)")
					c.Request.Header.Set("session-id", "11111111-2222-4333-8444-555555555555")
					c.Request.Header.Set("thread-id", "66666666-7777-4888-8999-aaaaaaaaaaaa")
					c.Request.Header.Set("x-codex-window-id", "66666666-7777-4888-8999-aaaaaaaaaaaa:0")
					ctx := codexhistory.WithEnabled(context.Background())
					c.Request = c.Request.WithContext(ctx)
					body := []byte(`{"model":"gpt-5.4","instructions":"test","store":true,"stream":false,"reasoning":{"effort":"xhigh"},"include":["reasoning.encrypted_content"],"input":[{"type":"additional_tools","id":"at_00112233-4455-4677-8899-aabbccddeeff","role":"developer","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]},{"type":"message","id":"old-message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"reasoning","encrypted_content":"foreign-ciphertext"},{"type":"web_search_call","id":"ws_foreign","status":"completed","action":{"type":"search","query":"release notes"}},{"type":"agent_message","id":"amsg_foreign","author":"/root/review","recipient":"/root","content":[{"type":"input_text","text":"Result: "},{"type":"encrypted_content","encrypted_content":"Portable agent result."},{"type":"encrypted_content","encrypted_content":"gAAAAAB-foreign-agent-ciphertext"}]}]}`)
					_, err := svc.Forward(ctx, c, account, body)
					require.NoError(t, err)
					require.Equal(t, 2, upstream.calls, "retain the gateway's existing 429 retry policy")
					require.Zero(t, repo.rateLimitCalls)
				})
			})
		}
	}
}
