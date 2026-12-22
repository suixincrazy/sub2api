//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestNormalizeModelNameForPricing_GeminiCCFormatSuffix(t *testing.T) {
	require.Equal(t, "gemini-4-neon", normalizeModelNameForPricing("gemini-4-neon-cc-format"))
	require.Equal(t, "gemini-3.6-flash", normalizeModelNameForPricing("gemini-3.6-flash-cc-format"))
	require.Equal(t, "claude-opus-5-6", normalizeModelNameForPricing("claude-opus-5-6"))
}

func TestHandleUpstreamError_AnthropicAPIKeyWrapped5xx403DoesNotPermanentlyDisable(t *testing.T) {
	repo := &rateLimitAccountRepoStub{}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	account := &Account{ID: 8, Platform: PlatformAnthropic, Type: AccountTypeAPIKey}

	shouldDisable := svc.HandleUpstreamError(
		context.Background(),
		account,
		http.StatusForbidden,
		http.Header{},
		[]byte(`{"type":"error","error":{"type":"new_api_error","message":"Upstream HTTP 502 Bad Gateway"}}`),
	)
	require.True(t, shouldDisable, "wrapped 5xx 403 should still trigger failover")
	require.Equal(t, 0, repo.setErrorCalls, "wrapped transient 5xx 403 must not permanently SetError the account")
}

func TestResolveDefaultAnthropicTestModel_PicksMappedModelWhenDefaultUnsupported(t *testing.T) {
	acc := &Account{
		Platform: PlatformAnthropic,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"model_mapping": map[string]any{
				"gpt-6-astra": "gemini-4-neon-cc-format",
			},
		},
	}
	require.Equal(t, "gpt-6-astra", resolveDefaultAnthropicTestModel(acc))
}

func TestNormalizeResponsesMessageBody_WrapsJSONErrorEnvelopeAsSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)),
	}
	svc := &GatewayService{cfg: &config.Config{}}
	err := svc.normalizeResponsesMessageBody(c, resp)
	require.NoError(t, err)

	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, readErr)
	require.Contains(t, string(body), `data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
}

func TestAppendRawJSON_ReplacesEmptyObjectPlaceholderInLinearTime(t *testing.T) {
	require.Equal(t, `{"a":`, string(appendRawJSON([]byte(`{}`), `{"a":`)))
	require.Equal(t, `{"a":1}`, string(appendRawJSON([]byte(`{"a":`), `1}`)))
}
