package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type precontentTestUpstream struct {
	mu       sync.Mutex
	requests [][]byte
	handler  func(attempt int, req *http.Request, body []byte) (*http.Response, error)
}

func (u *precontentTestUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	return u.DoWithTLS(req, proxyURL, accountID, accountConcurrency, nil)
}

func (u *precontentTestUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	u.mu.Lock()
	u.requests = append(u.requests, body)
	attempt := len(u.requests)
	u.mu.Unlock()
	return u.handler(attempt, req, body)
}

func TestIsSSEPingOrEmptyBlockAndMessageStartHelpers(t *testing.T) {
	t.Parallel()

	require.True(t, isSSEPingOrEmptyBlock(""))
	require.True(t, isSSEPingOrEmptyBlock("   \n\n"))
	require.True(t, isSSEPingOrEmptyBlock(": keep-alive\n\n"))
	require.True(t, isSSEPingOrEmptyBlock("event: ping\ndata: {\"type\": \"ping\"}\n\n"))
	require.True(t, isSSEPingOrEmptyBlock("data: {\"type\":\"ping\"}\n\n"))
	require.False(t, isSSEPingOrEmptyBlock("event: message_start\ndata: {\"type\":\"message_start\"}\n\n"))
	require.False(t, isSSEPingOrEmptyBlock("event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n"))
	require.False(t, isSSEPingOrEmptyBlock("data: [DONE]\n\n"))

	require.True(t, isSSEMessageStartBlock("event: message_start\ndata: {\"type\":\"message_start\"}\n\n"))
	require.True(t, isSSEMessageStartBlock("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n"))
	require.False(t, isSSEMessageStartBlock("event: ping\ndata: {\"type\":\"ping\"}\n\n"))
	require.False(t, isSSEMessageStartBlock("event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n"))
}

func TestHandleStreamingResponse_FivePingsThenError_ZeroBytesAndCompatibilityFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const thoughtSigErrJSON = `{"type":"error","error":{"type":"invalid_request_error","message":"Function call is missing a thought_signature in functionCall parts."}}`

	rl, repo, _ := newStreamDeliveryRateLimitService(t,
		`{"enabled":true,"action":"temp_unsched","temp_unsched_minutes":5,"threshold_count":1,"threshold_window_minutes":10}`)
	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				StreamDataIntervalTimeout: 0,
				StreamKeepaliveInterval:   1,
				MaxLineSize:               defaultMaxLineSize,
			},
		},
		rateLimitService: rl,
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	writerSizeBefore := c.Writer.Size()

	pr, pw := io.Pipe()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"x-request-id": []string{"req-precontent-err"}}, Body: pr}
	account := &Account{ID: 42, Name: "antigravity-1", Platform: PlatformAntigravity, Type: AccountTypeOAuth}

	go func() {
		defer func() { _ = pw.Close() }()
		for i := 0; i < 5; i++ {
			_, _ = pw.Write([]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n"))
		}
		_, _ = pw.Write([]byte(": upstream comment\n\n"))
		_, _ = pw.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12}}}\n\n"))
		_, _ = pw.Write([]byte("event: error\ndata: " + thoughtSigErrJSON + "\n\n"))
	}()

	result, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "claude-sonnet-4-5", "claude-sonnet-4-5", false)
	_ = pr.Close()

	require.Nil(t, result)
	require.Error(t, err)
	require.Equal(t, 0, rec.Body.Len(), "zero bytes must be written to ResponseRecorder before real content")
	require.Equal(t, writerSizeBefore, c.Writer.Size(), "gin writer size must remain unchanged so failover is allowed")

	var sseErr *sseStreamErrorEventError
	require.True(t, errors.As(err, &sseErr))
	require.Equal(t, thoughtSigErrJSON, sseErr.RawData)

	failoverErr := svc.sseStreamErrorEventFailover(context.Background(), c, account, resp, sseErr.RawData, "claude-sonnet-4-5", c.Writer.Size() != writerSizeBefore)
	require.NotNil(t, failoverErr)
	require.Equal(t, http.StatusBadRequest, failoverErr.StatusCode)
	require.Equal(t, GatewayFailureStageRequestCompatibility, failoverErr.Stage)
	require.Equal(t, PlatformAntigravity, failoverErr.ExcludePlatform)
	require.True(t, failoverErr.RebindStickyOnSuccess)
	require.False(t, failoverErr.ShouldReportAccountScheduleFailure(), "compatibility failure must not penalize account health")
	require.Equal(t, 0, repo.tempCalls)
	require.Equal(t, 0, repo.setErrCalls)
	require.Equal(t, 0, rec.Body.Len())
}

func TestHandleStreamingResponse_PingOnlyStreamHitsFirstContentTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origTimeout := defaultStreamFirstContentTimeout
	defaultStreamFirstContentTimeout = 250 * time.Millisecond
	t.Cleanup(func() { defaultStreamFirstContentTimeout = origTimeout })

	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				StreamDataIntervalTimeout: 5,
				StreamKeepaliveInterval:   1,
				MaxLineSize:               defaultMaxLineSize,
			},
		},
		rateLimitService: &RateLimitService{},
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	pr, pw := io.Pipe()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: pr}
	account := &Account{ID: 7, Name: "stalled-acct", Platform: PlatformAnthropic}

	stopPings := make(chan struct{})
	go func() {
		defer func() { _ = pw.Close() }()
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopPings:
				return
			case <-ticker.C:
				if _, werr := pw.Write([]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")); werr != nil {
					return
				}
			}
		}
	}()
	defer close(stopPings)

	result, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "claude-sonnet-4-5", "claude-sonnet-4-5", false)
	require.Nil(t, result)
	require.Error(t, err)
	require.Equal(t, 0, rec.Body.Len(), "zero bytes must be written on firstContentTimeout")
	require.False(t, c.Writer.Written())

	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "expected UpstreamFailoverError, got %v", err)
	require.Equal(t, http.StatusGatewayTimeout, failoverErr.StatusCode)
	require.Equal(t, GatewayFailureReason("stream_first_content_timeout"), failoverErr.Reason)
	require.True(t, failoverErr.RebindStickyOnSuccess)
	require.Contains(t, string(failoverErr.ResponseBody), "upstream stream timed out before first content")
}

func TestHandleStreamingResponse_PreContentBufferedFlushAndPostContentKeepalive(t *testing.T) {
	gin.SetMode(gin.TestMode)

	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				StreamDataIntervalTimeout: 0,
				StreamKeepaliveInterval:   1,
				MaxLineSize:               defaultMaxLineSize,
			},
		},
		rateLimitService: &RateLimitService{},
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	pr, pw := io.Pipe()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: pr}
	startTime := time.Now()

	go func() {
		defer func() { _ = pw.Close() }()
		// Send pings before any real content and wait 180ms so firstTokenMs clearly excludes ping arrival.
		_, _ = pw.Write([]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n"))
		_, _ = pw.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":21}}}\n\n"))
		time.Sleep(180 * time.Millisecond)
		// First real content event arrives now -> flushes message_start right before content_block_delta.
		_, _ = pw.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"))
		// Idle for >1s after real content started -> local keepalive ping must fire now.
		time.Sleep(1150 * time.Millisecond)
		_, _ = pw.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}\n\n"))
		_, _ = pw.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	}()

	result, err := svc.handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1}, startTime, "claude-sonnet-4-5", "claude-sonnet-4-5", false)
	_ = pr.Close()

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.firstTokenMs)
	require.GreaterOrEqual(t, *result.firstTokenMs, 150, "firstTokenMs must reflect real content arrival, not early ping/message_start")
	require.Equal(t, 21, result.usage.InputTokens)
	require.Equal(t, 9, result.usage.OutputTokens)

	body := rec.Body.String()
	msgStartIdx := strings.Index(body, `"type":"message_start"`)
	deltaIdx := strings.Index(body, `"type":"content_block_delta"`)
	pingIdx := strings.Index(body, "event: ping")
	stopIdx := strings.Index(body, `"type":"message_stop"`)

	require.GreaterOrEqual(t, msgStartIdx, 0, "message_start must be flushed")
	require.Greater(t, deltaIdx, msgStartIdx, "message_start must appear immediately before content_block_delta")
	require.Greater(t, pingIdx, deltaIdx, "keepalive ping must only appear after realContentStarted")
	require.Greater(t, stopIdx, pingIdx, "message_stop must follow post-content keepalive")
}

func TestForwardAndPassthrough_HTTP400MissingThoughtSignatureAndReactiveToolPrune(t *testing.T) {
	gin.SetMode(gin.TestMode)

	buildOversizedBody := func() []byte {
		tools := make([]any, 0, 520)
		for i := 0; i < 520; i++ {
			tools = append(tools, map[string]any{
				"name":         fmt.Sprintf("mcp__tool_%04d", i),
				"input_schema": map[string]any{"type": "object"},
			})
		}
		b, err := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-5",
			"max_tokens": 128,
			"stream":     false,
			"messages": []any{
				map[string]any{"role": "user", "content": "hi"},
			},
			"tools": tools,
		})
		require.NoError(t, err)
		return b
	}

	for _, passthrough := range []bool{false, true} {
		mode := "forward"
		if passthrough {
			mode = "passthrough"
		}

		t.Run(mode+"_missing_thought_signature_400_failover", func(t *testing.T) {
			upstream := &precontentTestUpstream{
				handler: func(_ int, _ *http.Request, _ []byte) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusBadRequest,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"invalid_request_error","message":"Function call is missing a thought_signature in functionCall parts."}}`)),
					}, nil
				},
			}
			rl, repo, _ := newStreamDeliveryRateLimitService(t, `{"enabled":true}`)
			svc := &GatewayService{
				cfg: &config.Config{
					Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
				},
				httpUpstream:     upstream,
				rateLimitService: rl,
			}

			extra := map[string]any{}
			if passthrough {
				extra["anthropic_passthrough"] = true
			}
			account := &Account{
				ID:          101,
				Name:        "relay-acct",
				Platform:    PlatformAnthropic,
				Type:        AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://relay.example.com"},
				Extra:       extra,
			}

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			rawBody := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(rawBody))
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(rawBody), PlatformAnthropic)
			require.NoError(t, err)

			res, err := svc.Forward(context.Background(), c, account, parsed)
			require.Nil(t, res)
			require.Error(t, err)

			var failoverErr *UpstreamFailoverError
			require.True(t, errors.As(err, &failoverErr), "expected UpstreamFailoverError, got %v", err)
			require.Equal(t, http.StatusBadRequest, failoverErr.StatusCode)
			require.Equal(t, GatewayFailureStageRequestCompatibility, failoverErr.Stage)
			require.Equal(t, PlatformAnthropic, failoverErr.ExcludePlatform)
			require.True(t, failoverErr.RebindStickyOnSuccess)
			require.False(t, failoverErr.ShouldReportAccountScheduleFailure())
			require.Equal(t, 0, repo.tempCalls)
			require.Equal(t, 0, repo.setErrCalls)
		})

		t.Run(mode+"_too_many_function_declarations_400_reactive_prune_retry", func(t *testing.T) {
			upstream := &precontentTestUpstream{
				handler: func(attempt int, _ *http.Request, reqBody []byte) (*http.Response, error) {
					var payload map[string]any
					require.NoError(t, json.Unmarshal(reqBody, &payload))
					tools := payload["tools"].([]any)
					if attempt == 1 {
						require.Len(t, tools, 520)
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"invalid_request_error","message":"Request can have at most 512 function declarations, got 520"}}`)),
						}, nil
					}
					require.Len(t, tools, MaxGeminiFunctionDeclarations)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}`)),
					}, nil
				},
			}
			svc := &GatewayService{
				cfg: &config.Config{
					Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
				},
				httpUpstream:     upstream,
				rateLimitService: &RateLimitService{},
			}

			extra := map[string]any{}
			if passthrough {
				extra["anthropic_passthrough"] = true
			}
			account := &Account{
				ID:          102,
				Name:        "relay-acct",
				Platform:    PlatformAnthropic,
				Type:        AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://relay.example.com"},
				Extra:       extra,
			}

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			rawBody := buildOversizedBody()
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(rawBody))
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(rawBody), PlatformAnthropic)
			require.NoError(t, err)

			res, err := svc.Forward(context.Background(), c, account, parsed)
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Equal(t, 2, len(upstream.requests), "must perform a single reactive prune-retry")
			require.Equal(t, "8", rec.Header().Get("X-Sub2api-Tools-Truncated"))
		})
	}
}

func TestForward_MissingThoughtSignature_ReactiveRepairOn400AndPreContentSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)

	unsignedHistoryBody := []byte(`{
		"model":"claude-opus-5-5",
		"max_tokens":64,
		"stream":true,
		"messages":[
			{"role":"user","content":"run ls"},
			{"role":"assistant","content":[{"type":"thinking","thinking":"checking","signature":""},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"cmd":"ls"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}
		]
	}`)

	t.Run("pre-content SSE missing thought_signature repairs once and succeeds on same account", func(t *testing.T) {
		upstream := &precontentTestUpstream{
			handler: func(attempt int, _ *http.Request, reqBody []byte) (*http.Response, error) {
				if attempt == 1 {
					require.NotContains(t, string(reqBody), geminiDummyThoughtSignature)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body: io.NopCloser(strings.NewReader(
							"event: ping\ndata: {\"type\":\"ping\"}\n\n" +
								"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"Upstream HTTP 400: Function call is missing a thought_signature in functionCall parts\"}}\n\n",
						)),
					}, nil
				}
				require.Contains(t, string(reqBody), geminiDummyThoughtSignature)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(
						"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ok\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"gemini-4-neon-cc-format\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
							"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
							"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"recovered\"}}\n\n" +
							"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
							"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n" +
							"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
					)),
				}, nil
			},
		}
		svc := &GatewayService{
			cfg:              &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
			httpUpstream:     upstream,
			rateLimitService: &RateLimitService{},
		}
		account := &Account{
			ID:          201,
			Name:        "anyrouter-anthropic",
			Platform:    PlatformAnthropic,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://relay.example.com", "model_mapping": map[string]any{"claude-opus-5-5": "gemini-4-neon-cc-format"}},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(unsignedHistoryBody))
		parsed, err := ParseGatewayRequest(NewRequestBodyRef(unsignedHistoryBody), PlatformAnthropic)
		require.NoError(t, err)

		res, err := svc.Forward(context.Background(), c, account, parsed)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 2, len(upstream.requests))
		require.Contains(t, rec.Body.String(), `"text":"recovered"`)
	})

	t.Run("second pre-content SSE missing thought_signature falls back to ExcludePlatform failover", func(t *testing.T) {
		upstream := &precontentTestUpstream{
			handler: func(_ int, _ *http.Request, _ []byte) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader(
						"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"Upstream HTTP 400: Function call is missing a thought_signature in functionCall parts\"}}\n\n",
					)),
				}, nil
			},
		}
		svc := &GatewayService{
			cfg:              &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
			httpUpstream:     upstream,
			rateLimitService: &RateLimitService{},
		}
		account := &Account{
			ID:          202,
			Name:        "anyrouter-anthropic",
			Platform:    PlatformAnthropic,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://relay.example.com", "model_mapping": map[string]any{"claude-opus-5-5": "gemini-4-neon-cc-format"}},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(unsignedHistoryBody))
		parsed, err := ParseGatewayRequest(NewRequestBodyRef(unsignedHistoryBody), PlatformAnthropic)
		require.NoError(t, err)

		res, err := svc.Forward(context.Background(), c, account, parsed)
		require.Nil(t, res)
		require.Error(t, err)
		var failoverErr *UpstreamFailoverError
		require.True(t, errors.As(err, &failoverErr))
		require.Equal(t, PlatformAnthropic, failoverErr.ExcludePlatform)
		require.Equal(t, 2, len(upstream.requests))
		require.Zero(t, rec.Body.Len())
	})
}
