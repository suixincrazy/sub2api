//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const emptyMessagesStream = `data: {"type":"message_start","message":{"id":"empty","type":"message","role":"assistant","content":[],"usage":{"input_tokens":19861,"cache_read_input_tokens":65478,"output_tokens":0}}}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}

data: {"type":"message_stop"}

`

func TestResponsesBridgeEmptyTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, wire        string
		buffered, refused bool
	}{
		{"no blocks", emptyMessagesStream, false, false},
		{"buffered", emptyMessagesStream, true, false},
		{"blank text", strings.Replace(emptyMessagesStream, "data: {\"type\":\"message_delta\"", `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" \n"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta"`, 1), false, false},
		{"done only", "data: [DONE]\n\n", false, false},
		{"empty EOF", "", false, false},
		{"cut off after metadata", strings.Split(emptyMessagesStream, "\n\n")[0] + "\n\n", false, false},
		{"cut off before buffered output", strings.Split(emptyMessagesStream, "\n\n")[0] + "\n\n", true, false},
		{"explicit refusal", reasoningOnlyAnthropicSSE("refusal", true), false, true},
		{"explicit refusal buffered", reasoningOnlyAnthropicSSE("refusal", true), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := `{"model":"gemini-4-neon-cc-format","input":"hello","stream":true}`
			if tc.buffered {
				body = strings.Replace(body, "true", "false", 1)
			}
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.wire)),
			}}}
			_, err := svc.ForwardAsResponses(context.Background(), c, newAnthropicAPIKeyAccountForTest(), []byte(body), nil)
			require.Error(t, err, "a client must never receive a silent success")
			require.NotContains(t, rec.Body.String(), "response.completed")
			var failover *UpstreamFailoverError
			if tc.refused {
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.NotNil(t, GetOpsCyberPolicy(c))
				require.Contains(t, rec.Body.String(), "refusal")
				return
			}
			require.ErrorAs(t, err, &failover)
			require.Equal(t, GatewayFailureReason("responses_empty_completion"), failover.Reason)
			require.False(t, c.Writer.Written())
			require.Empty(t, rec.Body.String())
		})
	}
}

func TestResponsesBridgeDeadline(t *testing.T) {
	for _, phase := range []string{"headers", "invisible deltas", "terminal without EOF", "visible then slow", "buffered thinking", "buffered terminal"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				upstream := &precontentTestUpstream{handler: func(_ int, req *http.Request, _ []byte) (*http.Response, error) {
					if phase == "headers" {
						select {
						case <-time.After(40 * time.Second):
							return nil, context.DeadlineExceeded
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						if phase == "terminal without EOF" || phase == "buffered terminal" {
							wire := emptyMessagesStream
							if phase == "buffered terminal" {
								wire, _, _ = strings.Cut(wire, "data: {\"type\":\"message_stop\"}")
							}
							_, _ = io.WriteString(pw, wire)
						} else if phase == "visible then slow" {
							_, _ = io.WriteString(pw, `data: {"type":"message_start","message":{"id":"a","type":"message","role":"assistant","content":[]}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

`)
							time.Sleep(15 * time.Second)
							_, _ = io.WriteString(pw, "data: {\"type\":\"message_stop\"}\n\n")
							return
						} else {
							_, _ = io.WriteString(pw, `data: {"type":"message_start","message":{"id":"a","type":"message","role":"assistant","content":[]}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

`)
						}
						for i := 0; i < 8; i++ {
							select {
							case <-req.Context().Done():
								return
							case <-time.After(3 * time.Second):
							}
							if _, err := io.WriteString(pw, "data: {\"type\":\"ping\"}\n\n"); err != nil {
								return
							}
						}
					}()
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: pr}, nil
				}}
				svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				body := []byte(`{"model":"gemini-4-neon-cc-format","input":"hello","stream":true}`)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				if strings.HasPrefix(phase, "buffered") {
					body = []byte(strings.Replace(string(body), "true", "false", 1))
				}
				c.Set(messagesFirstContentDeadlineKey, start.Add(10*time.Second))
				_, err := svc.ForwardAsResponses(context.Background(), c, newAnthropicAPIKeyAccountForTest(), body, nil)
				if phase == "visible then slow" {
					require.NoError(t, err)
					require.Equal(t, 15*time.Second, time.Since(start))
					require.True(t, c.Writer.Written())
					return
				}
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.False(t, c.Writer.Written())
				if phase == "terminal without EOF" || phase == "buffered terminal" {
					require.Less(t, time.Since(start), time.Second)
				} else {
					require.Equal(t, 10*time.Second, time.Since(start))
					require.Equal(t, http.StatusGatewayTimeout, failure.StatusCode)
					require.False(t, failure.ShouldRetryNextAccount())
				}
			})
		})
	}
}

func TestResponsesBridgeSharedBudget(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{
		{"", 120 * time.Second}, {"300", 120 * time.Second}, {"20", 18 * time.Second},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Header.Set("X-Stainless-Timeout", tc.header)
		start := time.Now().Add(-10 * time.Second)
		SetResponsesFirstContentDeadline(c, start)
		require.Equal(t, start.Add(tc.want), c.GetTime(messagesFirstContentDeadlineKey))
	}
}
