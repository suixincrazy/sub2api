//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type geminiParityHTTPStub struct {
	doFunc func(req *http.Request) (*http.Response, error)
}

func (s *geminiParityHTTPStub) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return s.doFunc(req)
}

func (s *geminiParityHTTPStub) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return s.doFunc(req)
}

func TestGeminiToolChoiceMapsToToolConfig(t *testing.T) {
	baseTools := []map[string]any{
		{
			"name":        "get_weather",
			"description": "Fetch weather",
			"input_schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"city": map[string]any{"type": "string"},
				},
			},
		},
	}

	cases := []struct {
		name           string
		tools          any
		toolChoice     any
		wantMode       string
		wantAllowed    []string
		wantToolConfig bool
	}{
		{
			name:           "auto",
			tools:          baseTools,
			toolChoice:     map[string]any{"type": "auto"},
			wantMode:       "AUTO",
			wantToolConfig: true,
		},
		{
			name:           "none",
			tools:          baseTools,
			toolChoice:     map[string]any{"type": "none"},
			wantMode:       "NONE",
			wantToolConfig: true,
		},
		{
			name:           "any",
			tools:          baseTools,
			toolChoice:     map[string]any{"type": "any"},
			wantMode:       "ANY",
			wantToolConfig: true,
		},
		{
			name:           "specific_tool",
			tools:          baseTools,
			toolChoice:     map[string]any{"type": "tool", "name": "get_weather"},
			wantMode:       "ANY",
			wantAllowed:    []string{"get_weather"},
			wantToolConfig: true,
		},
		{
			name:           "undeclared_tool_ignored",
			tools:          baseTools,
			toolChoice:     map[string]any{"type": "tool", "name": "missing_tool"},
			wantToolConfig: false,
		},
		{
			name:           "no_function_tools_omitted",
			tools:          []map[string]any{{"type": "web_search_20250305", "name": "web_search"}},
			toolChoice:     map[string]any{"type": "any"},
			wantToolConfig: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqBody, err := json.Marshal(map[string]any{
				"model":       "gemini-4-neon",
				"messages":    []map[string]any{{"role": "user", "content": "hi"}},
				"tools":       tc.tools,
				"tool_choice": tc.toolChoice,
			})
			require.NoError(t, err)

			out, err := convertClaudeMessagesToGeminiRequest(reqBody, "gemini-4-neon", true)
			require.NoError(t, err)

			tcNode := gjson.GetBytes(out, "toolConfig.functionCallingConfig")
			if !tc.wantToolConfig {
				require.False(t, tcNode.Exists(), "unexpected toolConfig: %s", string(out))
				return
			}
			require.True(t, tcNode.Exists(), "expected toolConfig in %s", string(out))
			require.Equal(t, tc.wantMode, tcNode.Get("mode").String())
			if len(tc.wantAllowed) > 0 {
				var gotAllowed []string
				for _, item := range tcNode.Get("allowedFunctionNames").Array() {
					gotAllowed = append(gotAllowed, item.String())
				}
				require.Equal(t, tc.wantAllowed, gotAllowed)
			}
		})
	}
}

func TestGeminiResponsesPreVisibleBufferingAndEmptyFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("streaming_reasoning_only_triggers_0byte_failover", func(t *testing.T) {
		upstream := &geminiParityHTTPStub{
			doFunc: func(req *http.Request) (*http.Response, error) {
				sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"silently thinking\"}]}}]}\n\n" +
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":5,\"thoughtsTokenCount\":5}}\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream: upstream,
			cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}}},
		}
		account := &Account{
			ID:       19,
			Name:     "gemini-test",
			Platform: PlatformGemini,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":  "test-key",
				"base_url": "https://generativelanguage.googleapis.com",
				"model_mapping": map[string]any{
					"gpt-6-astra": "gemini-4-neon",
				},
			},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		_, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(`{"model":"gpt-6-astra","stream":true,"input":"hi"}`))
		require.Error(t, err)
		var failoverErr *UpstreamFailoverError
		require.True(t, errors.As(err, &failoverErr), "expected UpstreamFailoverError, got %T: %v", err, err)
		require.Equal(t, GatewayFailureReasonResponsesEmpty, failoverErr.Reason)
		require.True(t, failoverErr.RebindStickyOnSuccess)
		require.Empty(t, rec.Body.String(), "0 bytes should be written to client before failover")
	})

	t.Run("streaming_reasoning_then_visible_text_flushes_in_order", func(t *testing.T) {
		upstream := &geminiParityHTTPStub{
			doFunc: func(req *http.Request) (*http.Response, error) {
				sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"plan\",\"thoughtSignature\":\"sig_stream_1\"}]}}]}\n\n" +
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello world\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":12,\"candidatesTokenCount\":8}}\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream: upstream,
			cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}}},
		}
		account := &Account{
			ID:       19,
			Name:     "gemini-test",
			Platform: PlatformGemini,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":  "test-key",
				"base_url": "https://generativelanguage.googleapis.com",
				"model_mapping": map[string]any{
					"gpt-6-astra": "gemini-4-neon",
				},
			},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		res, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(`{"model":"gpt-6-astra","stream":true,"input":"hi"}`))
		require.NoError(t, err)
		require.NotNil(t, res)
		body := rec.Body.String()
		require.Contains(t, body, "event: response.created")
		require.Contains(t, body, "event: response.output_text.delta")
		require.Contains(t, body, "event: response.completed")
		require.Contains(t, body, "gemini-messages-v1:")
		require.Contains(t, body, `"model":"gpt-6-astra"`)
	})

	t.Run("nonstream_malformed_function_call_empty_triggers_failover", func(t *testing.T) {
		upstream := &geminiParityHTTPStub{
			doFunc: func(req *http.Request) (*http.Response, error) {
				payload := `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":0}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(payload)),
				}, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream: upstream,
			cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}}},
		}
		account := &Account{
			ID:       19,
			Name:     "gemini-test",
			Platform: PlatformGemini,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":  "test-key",
				"base_url": "https://generativelanguage.googleapis.com",
			},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		_, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(`{"model":"gemini-4-neon","stream":false,"input":"hi"}`))
		require.Error(t, err)
		var failoverErr *UpstreamFailoverError
		require.True(t, errors.As(err, &failoverErr))
		require.Equal(t, GatewayFailureReasonResponsesEmpty, failoverErr.Reason)
		require.Empty(t, rec.Body.String())
	})
}

func TestGeminiResponsesContentFilterFinishReasonAndTrailingFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("streaming_safety_maps_to_incomplete_content_filter", func(t *testing.T) {
		upstream := &geminiParityHTTPStub{
			doFunc: func(req *http.Request) (*http.Response, error) {
				sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]},\"finishReason\":\"SAFETY\"}],\"usageMetadata\":{\"promptTokenCount\":5,\"candidatesTokenCount\":2}}\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		svc := &GeminiMessagesCompatService{
			httpUpstream: upstream,
			cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}}},
		}
		account := &Account{
			ID:       19,
			Name:     "gemini-test",
			Platform: PlatformGemini,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":  "test-key",
				"base_url": "https://generativelanguage.googleapis.com",
			},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		_, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(`{"model":"gemini-4-neon","stream":true,"input":"hi"}`))
		require.NoError(t, err)
		body := rec.Body.String()
		require.Contains(t, body, "event: response.incomplete")
		require.Contains(t, body, `"reason":"content_filter"`)
	})

	t.Run("collect_sse_preserves_trailing_finish_reason", func(t *testing.T) {
		sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]}}]}\n\n" +
			"data: {\"candidates\":[{\"finishReason\":\"PROHIBITED_CONTENT\"}]}\n\n"
		collected, _, err := collectGeminiSSE(nil, strings.NewReader(sse), false)
		require.NoError(t, err)
		require.Equal(t, "PROHIBITED_CONTENT", extractGeminiFinishReason(collected))

		resp, _, err := geminiResponseToResponsesWithOptions(collected, "gemini-4-neon", "gemini-4-neon", nil, nil, true)
		require.NoError(t, err)
		require.Equal(t, "incomplete", resp.Status)
		require.NotNil(t, resp.IncompleteDetails)
		require.Equal(t, "content_filter", resp.IncompleteDetails.Reason)
	})
}

func TestGeminiResponsesThoughtSignatureRoundTrip(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var capturedBodies [][]byte
	callCount := 0
	upstream := &geminiParityHTTPStub{
		doFunc: func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			capturedBodies = append(capturedBodies, raw)
			callCount++
			if callCount == 1 {
				payload := `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"thinking step","thoughtSignature":"RAW_GEMINI_SIG_XYZ"},{"functionCall":{"name":"get_weather","args":{"city":"Shanghai"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":12}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(payload)),
				}, nil
			}
			payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Sunny"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":5}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(payload)),
			}, nil
		},
	}
	svc := &GeminiMessagesCompatService{
		httpUpstream: upstream,
		cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}}},
	}
	account := &Account{
		ID:       19,
		Name:     "gemini-test",
		Platform: PlatformGemini,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "test-key",
			"base_url": "https://generativelanguage.googleapis.com",
			"model_mapping": map[string]any{
				"gpt-6-astra": "gemini-4-neon",
			},
		},
	}

	// Turn 1: capture encrypted_content from Gemini response
	rec1 := httptest.NewRecorder()
	c1, _ := gin.CreateTestContext(rec1)
	c1.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	turn1Req := `{"model":"gpt-6-astra","stream":false,"input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]}`
	_, err := svc.ForwardAsResponses(context.Background(), c1, account, []byte(turn1Req))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec1.Code)

	var resp1 apicompat.ResponsesResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
	require.Equal(t, "gpt-6-astra", resp1.Model)

	var reasoningEncrypted string
	var callID string
	for _, item := range resp1.Output {
		if item.Type == "reasoning" {
			reasoningEncrypted = item.EncryptedContent
		}
		if item.Type == "function_call" {
			callID = item.CallID
		}
	}
	require.True(t, strings.HasPrefix(reasoningEncrypted, "gemini-messages-v1:"), "expected gemini-messages-v1 envelope, got %q", reasoningEncrypted)
	require.NotEmpty(t, callID)

	// Turn 2: replay reasoning.encrypted_content + function_call + function_call_output
	turn2Payload, err := json.Marshal(map[string]any{
		"model":  "gpt-6-astra",
		"stream": false,
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "weather?"},
			map[string]any{"type": "reasoning", "encrypted_content": reasoningEncrypted},
			map[string]any{"type": "function_call", "call_id": callID, "name": "get_weather", "arguments": `{"city":"Shanghai"}`},
			map[string]any{"type": "function_call_output", "call_id": callID, "output": "22C sunny"},
		},
		"tools": []any{
			map[string]any{"type": "function", "name": "get_weather", "parameters": map[string]any{"type": "object"}},
		},
	})
	require.NoError(t, err)

	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	_, err = svc.ForwardAsResponses(context.Background(), c2, account, turn2Payload)
	require.NoError(t, err)
	require.Len(t, capturedBodies, 2)

	turn2Upstream := string(capturedBodies[1])
	require.Contains(t, turn2Upstream, `"thoughtSignature":"RAW_GEMINI_SIG_XYZ"`)
	require.NotContains(t, turn2Upstream, geminiVertexThinkingSignatureMarker)

	t.Run("streaming_trailing_signature_only_part_preserved", func(t *testing.T) {
		streamUpstream := &geminiParityHTTPStub{
			doFunc: func(req *http.Request) (*http.Response, error) {
				sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Answer.\"}]}}]}\n\n" +
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"\",\"thoughtSignature\":\"SIG_TAIL_ONLY\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":5,\"candidatesTokenCount\":3}}\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			},
		}
		streamSvc := &GeminiMessagesCompatService{
			httpUpstream: streamUpstream,
			cfg:          &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}}},
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		_, err := streamSvc.ForwardAsResponses(context.Background(), c, account, []byte(`{"model":"gpt-6-astra","stream":true,"input":"hi"}`))
		require.NoError(t, err)
		require.Contains(t, rec.Body.String(), "gemini-messages-v1:")
	})
}

func TestAntigravityResponsesClientToolBridging(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Verify streaming adapter restores lowered custom + namespace tool calls
	reqBody := []byte(`{
		"model": "gemini-3-pro",
		"stream": true,
		"input": "spawn agent",
		"tools": [
			{"type": "custom", "name": "apply_patch", "description": "patch"},
			{"type": "namespace", "name": "collaboration", "tools": [{"type": "function", "name": "spawn_agent", "parameters": {"type": "object", "properties": {"task": {"type": "string"}}}}]}
		]
	}`)
	adaptedBody, mapping, err := adaptResponsesClientToolsForAnthropic(reqBody)
	require.NoError(t, err)
	require.NotEqual(t, string(reqBody), string(adaptedBody))

	// Also verify null tool schema repair covers PlatformAntigravity
	nullSchemaReq := []byte(`{"model":"gemini-3-pro","input":"hi","tools":[{"type":"function","name":"noop","parameters":{"type":null,"properties":{}}}]}`)
	sanitized, changed, err := sanitizeOpenAIResponsesToolSchemasForPlatform(nullSchemaReq, PlatformAntigravity)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "object", gjson.GetBytes(sanitized, "tools.0.parameters.type").String())

	// Find lowered namespace tool name
	var loweredSpawnName string
	gjson.GetBytes(adaptedBody, "tools").ForEach(func(_, v gjson.Result) bool {
		name := v.Get("name").String()
		if strings.Contains(name, "spawn_agent") {
			loweredSpawnName = name
		}
		return true
	})
	require.NotEmpty(t, loweredSpawnName)

	// Run streaming adapter with lowered tool call and verify namespace restoration
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	writer := newAntigravityClientWriter(c.Writer, c.Writer, "test")
	adapter := newAntigravityResponsesStreamAdapterWithTools("gemini-3-pro", mapping)
	idx := 0
	adapter.Emit(&apicompat.AnthropicStreamEvent{
		Type:    "message_start",
		Message: &apicompat.AnthropicResponse{ID: "msg_ag_1", Type: "message", Role: "assistant", Model: "gemini-3-pro"},
	}, writer)
	adapter.Emit(&apicompat.AnthropicStreamEvent{
		Type:         "content_block_start",
		Index:        &idx,
		ContentBlock: &apicompat.AnthropicContentBlock{Type: "tool_use", ID: "call_ag_1", Name: loweredSpawnName, Input: json.RawMessage(`{}`)},
	}, writer)
	adapter.Emit(&apicompat.AnthropicStreamEvent{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &apicompat.AnthropicDelta{Type: "input_json_delta", PartialJSON: `{"task":"ping"}`},
	}, writer)
	adapter.Emit(&apicompat.AnthropicStreamEvent{Type: "content_block_stop", Index: &idx}, writer)
	adapter.Emit(&apicompat.AnthropicStreamEvent{
		Type:  "message_delta",
		Delta: &apicompat.AnthropicDelta{Type: "message_delta", StopReason: "tool_use"},
	}, writer)
	adapter.Emit(&apicompat.AnthropicStreamEvent{Type: "message_stop"}, writer)
	adapter.Finalize(writer)

	streamOut := rec.Body.String()
	require.Contains(t, streamOut, `"namespace":"collaboration"`)
	require.Contains(t, streamOut, `"name":"spawn_agent"`)
	require.Contains(t, streamOut, "event: response.completed")
	_ = time.Now()
}
