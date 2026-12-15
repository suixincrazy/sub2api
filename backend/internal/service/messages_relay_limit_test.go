package service

import (
	"bytes"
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

func TestMessagesRelayStreamRateLimit(t *testing.T) {
	for _, event := range []string{
		`{"type":"error","error":{"type":"api_error","message":"Upstream HTTP 429: {\"error\":{\"message\":\"Resource exhausted. Please try again later.\"}}"}}`,
		`{"type":"error","error":{"type":"rate_limit_error","message":"Too many requests"}}`,
	} {
		t.Run(event, func(t *testing.T) {
			upstream := &precontentTestUpstream{handler: func(_ int, _ *http.Request, _ []byte) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader("event: ping\ndata: {}\n\nevent: error\ndata: " + event + "\n\n")),
				}, nil
			}}
			repo := &compatStreamSideEffectsRepo{}
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream, rateLimitService: &RateLimitService{accountRepo: repo}}
			account := &Account{ID: 14, Platform: PlatformAnthropic, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "test", "base_url": "https://relay.example"}}
			body := []byte(`{"model":"claude-opus-5-5","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
			require.NoError(t, err)
			_, err = svc.Forward(context.Background(), c, account, parsed)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
			require.True(t, failure.RebindStickyOnSuccess)
			require.Len(t, upstream.requests, 1)
			require.Len(t, repo.rateLimitCalls, 1)
			require.Empty(t, repo.errorCalls)
			require.False(t, c.Writer.Written())
		})
	}
}

func TestGeminiForward_MessagesDeadlineIncludesPreviousAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &precontentTestUpstream{handler: func(_ int, req *http.Request, _ []byte) (*http.Response, error) {
			select {
			case <-time.After(122 * time.Second):
				return nil, context.DeadlineExceeded
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}}
		svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		body := []byte(`{"model":"gemini-2.5-flash","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
		c.Request.Header.Set("X-Stainless-Timeout", "300.0")
		start := time.Now()
		SetMessagesFirstContentDeadline(c, start)
		for _, id := range []int64{35, 34, 36, 19} {
			account := &Account{ID: id, Platform: PlatformGemini, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "test", "base_url": "https://relay.example"}}
			_, err := svc.Forward(context.Background(), c, account, body)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			if !failure.ShouldRetryNextAccount() {
				require.Equal(t, http.StatusGatewayTimeout, failure.StatusCode)
				break
			}
		}
		require.Len(t, upstream.requests, 3)
		require.Equal(t, 295*time.Second, time.Since(start))
		require.False(t, c.Writer.Written())
	})
}
