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

func TestGeminiNonVertexCompat_PreservesThoughtSignatureStreamAndNonStream(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("streaming emits marked signature_delta for functionCall thoughtSignature and replays it", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"let me check","thought":true}]}}]}`,
			``,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"Bash","args":{"cmd":"ls"}},"thoughtSignature":"REAL_FC_SIG_1"},{"functionCall":{"name":"Bash","args":{"cmd":"pwd"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":8}}`,
			``,
		}, "\n")
		svc, _, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{
			status: http.StatusOK,
			body:   sse,
		})
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		reqBody := []byte(`{"model":"gemini-3-flash-preview","max_tokens":64,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"run"}]}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))

		res, err := svc.Forward(context.Background(), c, geminiSameAccountRetryTestAccount(), reqBody)
		require.NoError(t, err)
		require.NotNil(t, res)
		out := rec.Body.String()
		require.Contains(t, out, `"type":"signature_delta"`)
		require.Contains(t, out, geminiVertexThinkingSignatureMarker+"REAL_FC_SIG_1")
		require.Equal(t, 1, strings.Count(out, `"type":"signature_delta"`), "parallel second tool_use without signature must not emit extra signature_delta")
	})

	t.Run("streaming text then functionCall(thoughtSignature) emits synthetic empty thinking block and replays to tool_use", func(t *testing.T) {
		sse := strings.Join([]string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"checking now"}]}}]}`,
			``,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"Bash","args":{"cmd":"ls"}},"thoughtSignature":"REAL_FC_SIG_2"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`,
			``,
		}, "\n")
		svc, _, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{
			status: http.StatusOK,
			body:   sse,
		})
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		reqBody := []byte(`{"model":"gemini-3-flash-preview","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"run"}]}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))

		res, err := svc.Forward(context.Background(), c, geminiSameAccountRetryTestAccount(), reqBody)
		require.NoError(t, err)
		require.NotNil(t, res)
		out := rec.Body.String()
		require.Contains(t, out, `"type":"signature_delta"`)
		require.Contains(t, out, geminiVertexThinkingSignatureMarker+"REAL_FC_SIG_2")

		// Round-trip: text -> empty thinking(vertex-thought-v1:REAL_FC_SIG_2) -> tool_use must attach signature to functionCall, NOT trailing text.
		history := []any{
			map[string]any{"role": "user", "content": "run"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "checking now"},
					map[string]any{"type": "thinking", "thinking": "", "signature": geminiVertexThinkingSignatureMarker + "REAL_FC_SIG_2"},
					map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"cmd": "ls"}},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "ok"},
				},
			},
		}
		contents, _ := convertClaudeMessagesToGeminiContents(history, map[string]string{}, false, true)
		require.Len(t, contents, 3)
		asstParts := contents[1].(map[string]any)["parts"].([]any)
		require.Len(t, asstParts, 2)
		require.Nil(t, asstParts[0].(map[string]any)["thoughtSignature"], "trailing text must not steal tool_use signature")
		require.Equal(t, "REAL_FC_SIG_2", asstParts[1].(map[string]any)["thoughtSignature"])
	})

	t.Run("non-streaming preserves functionCall thoughtSignature for /v1/messages", func(t *testing.T) {
		raw := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"Bash","args":{"cmd":"ls"}},"thoughtSignature":"REAL_NONSTREAM_SIG"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3}}`)
		var geminiResp map[string]any
		require.NoError(t, json.Unmarshal(raw, &geminiResp))
		claudeResp, _ := convertGeminiToClaudeMessageWithOptions(geminiResp, "gemini-3-flash-preview", raw, false, true)
		content := claudeResp["content"].([]any)
		require.Len(t, content, 2)
		require.Equal(t, "thinking", content[0].(map[string]any)["type"])
		require.Equal(t, geminiVertexThinkingSignatureMarker+"REAL_NONSTREAM_SIG", content[0].(map[string]any)["signature"])
		require.Equal(t, "tool_use", content[1].(map[string]any)["type"])
	})
}
