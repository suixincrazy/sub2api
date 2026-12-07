//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type compositeMessagesHandlerSnapshot struct{ *fakeSchedulerCache }

func (s *compositeMessagesHandlerSnapshot) GetSnapshot(_ context.Context, bucket service.SchedulerBucket) ([]*service.Account, bool, error) {
	var accounts []*service.Account
	for _, a := range s.accounts {
		if a.Platform == bucket.Platform {
			accounts = append(accounts, a)
		}
	}
	return accounts, true, nil
}

type compositeMessagesUpstream struct {
	service.HTTPUpstream
	failPrimary bool
	stream      bool
	seen        []int64
	paths       []string
	bodies      []string
}

func (u *compositeMessagesUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	u.seen = append(u.seen, id)
	u.paths = append(u.paths, req.URL.Path)
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.bodies = append(u.bodies, string(body))
	status, contentType := http.StatusOK, "application/json"
	response := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	if id == 11 && u.failPrimary {
		status = http.StatusNotImplemented
		response = `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`
	} else if id == 19 {
		response = `{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`
		if u.stream {
			contentType = "text/event-stream"
			response = "data: " + response + "\n\n"
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(response))}, nil
}

func (u *compositeMessagesUpstream) DoWithTLS(req *http.Request, proxy string, id int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, id, concurrency)
}

func TestCompositeMessagesHandlerSelectsPriorityAndForwardsNativeProtocols(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name                string
		failPrimary, stream bool
	}{
		{name: "primary"}, {name: "fallback", failPrimary: true}, {name: "streaming fallback", failPrimary: true, stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &service.Group{ID: 6, Platform: service.PlatformComposite, Hydrated: true, Status: service.StatusActive, RateMultiplier: 1}
			accounts := []*service.Account{}
			for _, id := range []int64{11, 19} {
				platform, mapped, priority := service.PlatformAnthropic, "claude-opus-5-5", 0
				if id == 19 {
					platform, mapped, priority = service.PlatformGemini, "gemini-4-carbon", 1
				}
				accounts = append(accounts, &service.Account{ID: id, Platform: platform, Priority: priority,
					Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 10,
					Credentials: map[string]any{"api_key": "test-key", "base_url": "https://example.com", "model_mapping": map[string]any{"claude-opus-5-5": mapped}},
					Extra:       map[string]any{"anthropic_passthrough": true}, AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: group.ID}},
				})
			}
			snapshot := service.NewSchedulerSnapshotService(&compositeMessagesHandlerSnapshot{&fakeSchedulerCache{accounts: accounts}}, nil, nil, nil, nil)
			cfg := &config.Config{RunMode: config.RunModeSimple}
			upstream := &compositeMessagesUpstream{failPrimary: tc.failPrimary, stream: tc.stream}
			usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 2)}
			gw := service.NewGatewayService(nil, &fakeGroupRepo{group: group}, usageRepo, nil, nil, nil, nil, nil, cfg,
				snapshot, nil, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
				&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			h := &GatewayHandler{gatewayService: gw, billingCacheService: billing, cfg: cfg, maxAccountSwitches: 2,
				geminiCompatService: service.NewGeminiMessagesCompatService(nil, nil, nil, snapshot, nil, nil, upstream, nil, cfg),
				concurrencyHelper:   NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0)}
			ctx := service.WithCompositeRouteDecision(context.Background(), service.CompositeRouteDecision{Matched: true,
				GroupID: group.ID, Source: service.CompositeRouteSourceAccountPool,
				CandidatePlatforms:    []string{service.PlatformAnthropic, service.PlatformGemini},
				PublicModel:           "claude-opus-5-5", Endpoint: service.CompositeRouteEndpointMessages,
				RequiredClaimStrength: service.CompositeClaimExplicit})
			body := fmt.Sprintf(`{"model":"claude-opus-5-5","max_tokens":64,"stream":%t,"messages":[{"role":"user","content":"Say OK"}]}`, tc.stream)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
			c.Request.Header.Set("Content-Type", "application/json")
			key := &service.APIKey{ID: 19, UserID: 1, GroupID: &group.ID, Group: group, User: &service.User{ID: 1, Balance: 100}}
			c.Set(string(middleware.ContextKeyAPIKey), key)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1})
			h.Messages(c)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "OK")
			require.Equal(t, "/v1/messages", upstream.paths[0])
			if tc.failPrimary {
				require.Equal(t, []int64{11, 19}, upstream.seen)
				require.Contains(t, upstream.paths[1], "/models/gemini-4-carbon:")
				require.Contains(t, upstream.bodies[1], "contents")
				if tc.stream {
					require.Contains(t, rec.Body.String(), "message_stop")
				}
			} else {
				require.Equal(t, []int64{11}, upstream.seen)
			}
			require.Len(t, usageRepo.created, 1, "failover must record only the serving account")
			usage := <-usageRepo.created
			require.Equal(t, upstream.seen[len(upstream.seen)-1], usage.AccountID)
			require.Equal(t, "claude-opus-5-5", usage.Model)
			if tc.failPrimary {
				require.Equal(t, "gemini-4-carbon", *usage.UpstreamModel)
			}
		})
	}
}
