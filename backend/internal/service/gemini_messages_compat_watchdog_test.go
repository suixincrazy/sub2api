//go:build unit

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
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGeminiHandleStreamingResponse_DefersHeadersAndFailsOverOnPreStartTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)

	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()

	svc := &GeminiMessagesCompatService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				StreamDataIntervalTimeout: 1,
				StreamKeepaliveInterval:   0,
			},
		},
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       pr,
	}

	start := time.Now()
	result, err := svc.handleStreamingResponse(c, resp, start, "claude-sonnet-4-5")
	require.Nil(t, result)
	require.Error(t, err)
	require.Less(t, time.Since(start), 3*time.Second)

	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "expected UpstreamFailoverError, got %T: %v", err, err)
	require.Equal(t, http.StatusGatewayTimeout, failoverErr.StatusCode)
	require.Equal(t, GatewayFailureReason("gemini_stream_first_content_timeout"), failoverErr.Reason)
	require.Equal(t, 0, rec.Body.Len(), "must not write any bytes before first valid Gemini SSE chunk")
	require.Empty(t, rec.Header().Get("Content-Type"), "must not set SSE headers before first valid Gemini SSE chunk")
}

func TestGeminiHandleStreamingResponse_DefersHeadersAndFailsOverOnEmptyEOFBeforeStart(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name string
		body string
	}{
		{name: "completely empty", body: ""},
		{name: "only done marker", body: "data: [DONE]\n\n"},
		{name: "only comments and blank lines", body: ": keepalive\n\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &GeminiMessagesCompatService{
				cfg: &config.Config{
					Gateway: config.GatewayConfig{
						StreamDataIntervalTimeout: 5,
						StreamKeepaliveInterval:   0,
					},
				},
			}

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}

			result, err := svc.handleStreamingResponse(c, resp, time.Now(), "claude-sonnet-4-5")
			require.Nil(t, result)
			require.Error(t, err)

			var failoverErr *UpstreamFailoverError
			require.True(t, errors.As(err, &failoverErr), "expected UpstreamFailoverError, got %T: %v", err, err)
			require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
			require.Equal(t, GatewayFailureReason("gemini_stream_empty_before_start"), failoverErr.Reason)
			require.Equal(t, 0, rec.Body.Len(), "must not write any bytes on empty EOF before start")
			require.Empty(t, rec.Header().Get("Content-Type"))
		})
	}
}

func TestGeminiHandleStreamingResponse_NormalStreamAndKeepalivePing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		_, _ = io.WriteString(pw, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hello "}]}}]}`+"\n\n")
		// Pause longer than the 1s keepalive interval so at least one ping is emitted.
		time.Sleep(1300 * time.Millisecond)
		_, _ = io.WriteString(pw, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"world"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":4}}`+"\n\n")
		_, _ = io.WriteString(pw, "data: [DONE]\n\n")
	}()

	svc := &GeminiMessagesCompatService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				StreamDataIntervalTimeout: 5,
				StreamKeepaliveInterval:   1,
			},
		},
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       pr,
	}

	result, err := svc.handleStreamingResponse(c, resp, time.Now(), "claude-sonnet-4-5")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 12, result.usage.InputTokens)
	require.Equal(t, 4, result.usage.OutputTokens)
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))

	body := rec.Body.String()
	require.Contains(t, body, "event: message_start\n")
	require.Contains(t, body, `"text":"hello "`)
	require.Contains(t, body, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
	require.Contains(t, body, `"text":"world"`)
	require.Contains(t, body, "event: message_stop\n")
}

func TestSleepGeminiBackoffWithContext_CancelsPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	ok := sleepGeminiBackoffWithContext(ctx, 4) // attempt 4 would normally sleep ~8s
	elapsed := time.Since(start)

	require.False(t, ok)
	require.Less(t, elapsed, 500*time.Millisecond)
}

func TestGeminiForward_APIKey429WithoutRetryAfterCapsToSingleRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)

	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{
		status: http.StatusTooManyRequests,
		body:   `{"error":{"code":429,"message":"rate limit exceeded"}}`,
	})
	svc.cfg.Gateway.MaxSameAccountRetriesGemini = 4

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gemini-2.5-flash","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))

	_, err := svc.Forward(context.Background(), c, geminiSameAccountRetryTestAccount(), body)
	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "expected UpstreamFailoverError, got %T: %v", err, err)
	require.Equal(t, http.StatusTooManyRequests, failoverErr.StatusCode)
	require.Equal(t, 2, upstream.calls, "API-key 429 without Retry-After should do at most 1 retry (2 total attempts)")
}

func TestGeminiEffectiveMaxAttempts_SensitiveWordsNoRetry(t *testing.T) {
	got := geminiEffectiveMaxAttempts(
		geminiSameAccountRetryTestAccount(),
		http.StatusInternalServerError,
		http.Header{},
		[]byte(`{"error":{"message":"sensitive words detected (request id: abc)"}}`),
		5,
	)
	require.Equal(t, 1, got)
}

func TestGeminiForward_SensitiveWordsImmediateCompatFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{
		status: http.StatusInternalServerError,
		body:   `{"error":{"code":500,"message":"sensitive words detected (request id: abc)"}}`,
	})
	svc.cfg.Gateway.MaxSameAccountRetriesGemini = 4

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gemini-2.5-flash","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))

	_, err := svc.Forward(context.Background(), c, geminiSameAccountRetryTestAccount(), body)
	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "expected UpstreamFailoverError, got %T: %v", err, err)
	require.Equal(t, http.StatusInternalServerError, failoverErr.StatusCode)
	require.Equal(t, GatewayFailureStageRequestCompatibility, failoverErr.Stage)
	require.True(t, failoverErr.RebindStickyOnSuccess)
	require.Empty(t, failoverErr.ExcludePlatform, "sensitive words is upstream-account specific and must not exclude sibling Gemini accounts")
	require.Equal(t, 1, upstream.calls, "sensitive words 500 must fail over immediately without same-account retries")
}

func TestConvertClaudeToolsToGeminiToolsWithContext_DeferLoadingAndCap512(t *testing.T) {
	t.Run("filters unrevealed deferred tools and keeps tool_reference revealed tools", func(t *testing.T) {
		tools := []any{
			map[string]any{"name": "always_on", "description": "Always on", "input_schema": map[string]any{"type": "object"}},
			map[string]any{"name": "deferred_hidden", "description": "Hidden", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
			map[string]any{"name": "deferred_revealed", "description": "Revealed", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
			map[string]any{"name": "deferred_forced", "description": "Forced", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
		}
		messages := []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "tu_search",
						"content": []any{
							map[string]any{"type": "tool_reference", "tool_name": "deferred_revealed"},
						},
					},
				},
			},
		}
		toolChoice := map[string]any{"type": "tool", "name": "deferred_forced"}

		converted, truncated := convertClaudeToolsToGeminiToolsWithContext(tools, messages, toolChoice)
		require.Equal(t, 0, truncated)
		require.Len(t, converted, 1)
		decls := converted[0].(map[string]any)["functionDeclarations"].([]any)

		names := make([]string, 0, len(decls))
		for _, d := range decls {
			names = append(names, d.(map[string]any)["name"].(string))
		}
		require.Equal(t, []string{"always_on", "deferred_revealed", "deferred_forced"}, names)
	})

	t.Run("caps more than 512 function tools to 512 and reports truncated count", func(t *testing.T) {
		tools := make([]any, 0, 520)
		for i := 0; i < 520; i++ {
			tools = append(tools, map[string]any{
				"name":         fmt.Sprintf("mcp__srv__tool_%03d", i),
				"description":  "MCP tool",
				"input_schema": map[string]any{"type": "object"},
			})
		}

		converted, truncated := convertClaudeToolsToGeminiToolsWithContext(tools, nil, nil)
		require.Equal(t, 8, truncated)
		require.Len(t, converted, 1)
		decls := converted[0].(map[string]any)["functionDeclarations"].([]any)
		require.Len(t, decls, MaxGeminiFunctionDeclarations)
	})

	t.Run("extractClaudeContentText renders tool_reference blocks", func(t *testing.T) {
		content := []any{
			map[string]any{"type": "text", "text": "Found tools:"},
			map[string]any{"type": "tool_reference", "tool_name": "mcp__gh__create_issue"},
			map[string]any{"type": "tool_reference", "name": "mcp__gh__list_prs"},
		}
		rendered := extractClaudeContentText(content)
		require.Equal(t, "Found tools:\n[tool_reference: mcp__gh__create_issue]\n[tool_reference: mcp__gh__list_prs]", rendered)
	})

	t.Run("Forward sets X-Sub2api-Tools-Truncated when tools exceed 512", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		svc, _ := newGeminiVertexAPIKeyTestService()
		tools := make([]map[string]any, 0, 515)
		for i := 0; i < 515; i++ {
			tools = append(tools, map[string]any{
				"name":         fmt.Sprintf("mcp__srv__tool_%03d", i),
				"description":  "MCP tool",
				"input_schema": map[string]any{"type": "object"},
			})
		}
		reqMap := map[string]any{
			"model":      "gemini-3-flash-preview",
			"max_tokens": 16,
			"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
			"tools":      tools,
		}
		reqBody, err := json.Marshal(reqMap)
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))

		result, err := svc.Forward(context.Background(), c, geminiSameAccountRetryTestAccount(), reqBody)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, "3", rec.Header().Get("X-Sub2api-Tools-Truncated"))
	})
}
