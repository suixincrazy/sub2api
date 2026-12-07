package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type geminiHeaderCaptureUpstream struct {
	headers  []http.Header
	urls     []string
	response func() *http.Response
}

func (u *geminiHeaderCaptureUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.headers = append(u.headers, req.Header.Clone())
	u.urls = append(u.urls, req.URL.String())
	if u.response != nil {
		return u.response(), nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`)),
	}, nil
}

func (u *geminiHeaderCaptureUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func geminiHeaderOverrideTestAccount() *Account {
	return &Account{
		ID:       777,
		Platform: PlatformGemini,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "real-gemini-key",
			"base_url": "https://example-gemini.invalid",
			credKeyHeaderOverrideEnabled: true,
			credKeyHeaderOverrides: map[string]any{
				"user-agent":                              "claude-cli/2.1.337 (external, claude-vscode, agent-sdk/0.3.337)",
				"x-app":                                   "cli",
				"accept":                                  "application/json",
				"anthropic-version":                       "2023-06-01",
				"anthropic-dangerous-direct-browser-access": "true",
				"x-goog-api-key":                          "hijacked-key-must-be-ignored",
				"x-user-scope":                            "u={{user_id}}",
			},
		},
		Concurrency: 1,
	}
}

func headerValueFold(h http.Header, name string) string {
	for k, vals := range h {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func assertGeminiStaticHeaderOverrides(t *testing.T, h http.Header) {
	t.Helper()
	require.Equal(t, "real-gemini-key", headerValueFold(h, "x-goog-api-key"))
	require.Equal(t, "claude-cli/2.1.337 (external, claude-vscode, agent-sdk/0.3.337)", headerValueFold(h, "user-agent"))
	require.Equal(t, "cli", headerValueFold(h, "x-app"))
	require.Equal(t, "application/json", headerValueFold(h, "accept"))
	require.Equal(t, "2023-06-01", headerValueFold(h, "anthropic-version"))
	require.Equal(t, "true", headerValueFold(h, "anthropic-dangerous-direct-browser-access"))
}

func TestGeminiAPIKeyHeaderOverrides_MessagesForward(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &geminiHeaderCaptureUpstream{}
	svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
	acc := geminiHeaderOverrideTestAccount()

	body := []byte(`{"model":"gemini-4-neon","max_tokens":64,"messages":[{"role":"user","content":"ping"}]}`)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	req = req.WithContext(WithHeaderOverrideRequestScope(req.Context(), 42, 99, nil))
	c.Request = req

	_, err := svc.Forward(req.Context(), c, acc, body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Len(t, upstream.headers, 1)
	assertGeminiStaticHeaderOverrides(t, upstream.headers[0])
	require.Equal(t, "u=42", headerValueFold(upstream.headers[0], "x-user-scope"))
	require.Equal(t, "https://example-gemini.invalid/v1beta/models/gemini-4-neon:generateContent", upstream.urls[0])
}

func TestGeminiAPIKeyHeaderOverrides_ForwardNativeAndChatCompletions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	acc := geminiHeaderOverrideTestAccount()

	t.Run("ForwardNative", func(t *testing.T) {
		upstream := &geminiHeaderCaptureUpstream{}
		svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
		body := []byte(`{"contents":[{"role":"user","parts":[{"text":"ping"}]}]}`)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-4-carbon:generateContent", bytes.NewReader(body))
		req = req.WithContext(WithHeaderOverrideRequestScope(req.Context(), 7, 8, nil))
		c.Request = req

		_, err := svc.ForwardNative(req.Context(), c, acc, "gemini-4-carbon", "generateContent", false, body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Len(t, upstream.headers, 1)
		assertGeminiStaticHeaderOverrides(t, upstream.headers[0])
		require.Equal(t, "u=7", headerValueFold(upstream.headers[0], "x-user-scope"))
	})

	t.Run("ForwardAsChatCompletions", func(t *testing.T) {
		upstream := &geminiHeaderCaptureUpstream{}
		svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
		body := []byte(`{"model":"gemini-4-carbon","messages":[{"role":"user","content":"ping"}]}`)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		req = req.WithContext(WithHeaderOverrideRequestScope(req.Context(), 11, 12, nil))
		c.Request = req

		_, err := svc.ForwardAsChatCompletions(req.Context(), c, acc, body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Len(t, upstream.headers, 1)
		assertGeminiStaticHeaderOverrides(t, upstream.headers[0])
		require.Equal(t, "u=11", headerValueFold(upstream.headers[0], "x-user-scope"))
	})
}

func TestGeminiAPIKeyHeaderOverrides_AccountTestAndModelListAndCachedContent(t *testing.T) {
	acc := geminiHeaderOverrideTestAccount()
	scopedCtx := WithHeaderOverrideRequestScope(context.Background(), 55, 66, nil)

	t.Run("buildGeminiAPIKeyRequest", func(t *testing.T) {
		svc := &AccountTestService{cfg: &config.Config{}}
		req, err := svc.buildGeminiAPIKeyRequest(scopedCtx, acc, "gemini-4-neon", []byte(`{}`))
		require.NoError(t, err)
		assertGeminiStaticHeaderOverrides(t, req.Header)
		require.Equal(t, "u=55", headerValueFold(req.Header, "x-user-scope"))
	})

	t.Run("buildGeminiUpstreamModelsRequest drops per-user variable headers", func(t *testing.T) {
		svc := &AccountTestService{cfg: &config.Config{}}
		req, err := svc.buildGeminiUpstreamModelsRequest(scopedCtx, acc)
		require.NoError(t, err)
		assertGeminiStaticHeaderOverrides(t, req.Header)
		require.Empty(t, headerValueFold(req.Header, "x-user-scope"))
	})

	t.Run("forwardGeminiModelsGET drops per-user variable headers", func(t *testing.T) {
		upstream := &geminiHeaderCaptureUpstream{
			response: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"models":[]}`)),
				}
			},
		}
		svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
		res, err := svc.forwardGeminiModelsGET(scopedCtx, acc, "/v1beta/models", nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, res.StatusCode)
		require.Len(t, upstream.headers, 1)
		assertGeminiStaticHeaderOverrides(t, upstream.headers[0])
		require.Empty(t, headerValueFold(upstream.headers[0], "x-user-scope"))
	})

	t.Run("geminiCachedContent doUpstream", func(t *testing.T) {
		upstream := &geminiHeaderCaptureUpstream{
			response: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"name":"cachedContents/1"}`)),
				}
			},
		}
		compat := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
		cacheSvc := &GeminiCachedContentService{compat: compat}
		_, err := cacheSvc.doUpstream(scopedCtx, acc, http.MethodPost, "https://example-gemini.invalid/v1beta/cachedContents", []byte(`{}`), time.Second)
		require.NoError(t, err)
		require.Len(t, upstream.headers, 1)
		assertGeminiStaticHeaderOverrides(t, upstream.headers[0])
		require.Equal(t, "u=55", headerValueFold(upstream.headers[0], "x-user-scope"))
	})
}
