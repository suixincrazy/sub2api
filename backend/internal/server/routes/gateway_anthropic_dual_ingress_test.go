//go:build unit

package routes

import (
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type dualIngressUpstream struct{ captureUpstream }

func (u *dualIngressUpstream) DoWithTLS(req *http.Request, _ string, accountID int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	body := u.capture(req, accountID)
	if !gjson.GetBytes(body, "stream").Bool() {
		return compositeDispatchResponse("application/json", `{"id":"msg_test","type":"message","role":"assistant","model":"upstream-model","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1}}`), nil
	}
	return compositeDispatchResponse("text/event-stream", `data: {"type":"message_start","message":{"type":"message","id":"msg_test","role":"assistant","content":[],"model":"upstream-model","usage":{"input_tokens":5}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

data: {"type":"message_stop"}

`), nil
}

func TestAnthropicDualIngress(t *testing.T) {
	for _, platform := range []string{service.PlatformAnthropic, service.PlatformComposite} {
		t.Run(platform, func(t *testing.T) {
			a := newPoolPolicyAccountWithMapping(42, service.PlatformAnthropic, 1, map[string]any{"claude-sonnet-4-6": "upstream-model"})
			a.Credentials["base_url"] = "https://messages.example.test"
			u := &dualIngressUpstream{}
			router, _ := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
				group:    newPoolPolicyGroup(func(g *service.Group) { g.Platform = platform }),
				accounts: []service.Account{a}, upstream: u,
			})
			w := postPoolPolicyRequest(t, router, "/v1/messages", `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"max_tokens":64}`)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Equal(t, "message", gjson.Get(w.Body.String(), "type").String())
			require.Equal(t, "ok", gjson.Get(w.Body.String(), "content.0.text").String())
			w = postPoolPolicyRequest(t, router, "/v1/responses", `{"model":"claude-sonnet-4-6","input":"hi","max_output_tokens":64}`)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Equal(t, "response", gjson.Get(w.Body.String(), "object").String())
			require.Equal(t, "ok", gjson.Get(w.Body.String(), "output.0.content.0.text").String())
			w = postPoolPolicyRequest(t, router, "/responses", `{"model":"claude-sonnet-4-6","input":"hi","stream":true}`)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "event: response.completed")
			require.Contains(t, w.Body.String(), `"delta":"ok"`)
			requests := u.capturedSnapshot()
			require.Len(t, requests, 3)
			for _, r := range requests {
				require.Equal(t, a.ID, r.accountID)
				require.Equal(t, "/v1/messages", r.path)
				require.Equal(t, "upstream-model", gjson.GetBytes(r.body, "model").String())
				require.Equal(t, "hi", gjson.GetBytes(r.body, "messages.0.content").String())
			}
		})
	}
}
