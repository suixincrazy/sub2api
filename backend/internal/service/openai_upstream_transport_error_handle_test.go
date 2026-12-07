//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// openaiTransportAccountRepoStub records SetTempUnschedulable calls. It embeds the
// (nil) AccountRepository interface so any other method call would panic — the
// helper under test must only touch SetTempUnschedulable. tempUnschedCall is shared
// with antigravity_internal500_penalty_test.go (same package).
type openaiTransportAccountRepoStub struct {
	AccountRepository
	tempUnschedCalls []tempUnschedCall
}

func (r *openaiTransportAccountRepoStub) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	r.tempUnschedCalls = append(r.tempUnschedCalls, tempUnschedCall{accountID: id, until: until, reason: reason})
	return nil
}

func newOpenAITransportErrTestContext() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	return c, rec
}

func TestHandleOpenAIUpstreamTransportError_DNSDoesNotEvictWithAnyConfig(t *testing.T) {
	transportErr := &url.Error{
		Op:  "Post",
		URL: "https://chatgpt.com/backend-api/codex/responses",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
			Err: "no such host", Name: "chatgpt.com", Server: "127.0.0.11:53", IsNotFound: true,
		}},
	}
	require.Equal(t, upstreamTransportReachability, classifyUpstreamTransportError(transportErr))
	for _, testCase := range []struct {
		name string
		cfg  *config.Config
	}{
		{name: "nil"},
		{name: "zero", cfg: &config.Config{}},
		{name: "enabled", cfg: &config.Config{Gateway: config.GatewayConfig{DisableOpenAITransportErrorCooldown: false}}},
		{name: "disabled", cfg: &config.Config{Gateway: config.GatewayConfig{DisableOpenAITransportErrorCooldown: true}}},
	} {
		for _, withRepo := range []bool{false, true} {
			for _, passthrough := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/repo=%t/passthrough=%t", testCase.name, withRepo, passthrough), func(t *testing.T) {
					repo := &openaiTransportAccountRepoStub{}
					svc := &OpenAIGatewayService{cfg: testCase.cfg}
					if withRepo {
						svc.accountRepo = repo
					}
					account := &Account{ID: 8541, Name: "shared-egress", Platform: PlatformOpenAI}
					c, rec := newOpenAITransportErrTestContext()
					retErr := svc.handleOpenAIUpstreamTransportError(context.Background(), c, account, transportErr, passthrough)

					var failover *UpstreamFailoverError
					require.ErrorAs(t, retErr, &failover)
					require.Equal(t, http.StatusBadGateway, failover.StatusCode)
					require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, string(failover.ResponseBody))
					require.False(t, rec.Flushed)
					require.False(t, c.Writer.Written())
					require.Empty(t, rec.Body.String())
					rawEvents, exists := c.Get(OpsUpstreamErrorsKey)
					require.True(t, exists)
					var events []*OpsUpstreamErrorEvent
					require.IsType(t, events, rawEvents)
					events = rawEvents.([]*OpsUpstreamErrorEvent)
					require.Len(t, events, 1)
					require.Equal(t, account.ID, events[0].AccountID)
					require.Equal(t, account.Name, events[0].AccountName)
					require.Equal(t, PlatformOpenAI, events[0].Platform)
					require.Equal(t, "request_error", events[0].Kind)
					require.Zero(t, events[0].UpstreamStatusCode)
					require.Equal(t, passthrough, events[0].Passthrough)
					require.Contains(t, events[0].Message, "no such host")
					require.Equal(t, 0, c.GetInt(OpsUpstreamStatusCodeKey))
					require.Equal(t, events[0].Message, c.GetString(OpsUpstreamErrorMessageKey))

					require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
					_, blocked := svc.openaiAccountRuntimeBlockUntil.Load(account.ID)
					require.False(t, blocked)
					require.Empty(t, repo.tempUnschedCalls)
				})
			}
		}
	}
}

func TestHandleOpenAIUpstreamTransportError_PreservesExistingState(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%t", paused), func(t *testing.T) {
			repo := &openaiTransportAccountRepoStub{}
			svc := &OpenAIGatewayService{accountRepo: repo, cfg: &config.Config{}}
			until := time.Now().Add(time.Minute)
			account := &Account{ID: 8541, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: !paused,
				TempUnschedulableUntil: &until, TempUnschedulableReason: "existing cooldown"}
			svc.BlockAccountScheduling(account, until, "existing cooldown")
			previousAccount := *account
			previousBlock, _ := svc.openaiAccountRuntimeBlockUntil.Load(account.ID)
			previousGeneration, _ := svc.openaiAccountRuntimeBlockGeneration.Load(account.ID)
			svc.cfg.Gateway.DisableOpenAITransportErrorCooldown = true
			c, _ := newOpenAITransportErrTestContext()
			err := svc.handleOpenAIUpstreamTransportError(context.Background(), c, account, errors.New("no such host"), false)
			require.Error(t, err)
			require.Empty(t, repo.tempUnschedCalls)
			require.Equal(t, previousAccount, *account)
			currentBlock, exists := svc.openaiAccountRuntimeBlockUntil.Load(account.ID)
			require.True(t, exists)
			require.Equal(t, previousBlock, currentBlock)
			currentGeneration, _ := svc.openaiAccountRuntimeBlockGeneration.Load(account.ID)
			require.Equal(t, previousGeneration, currentGeneration)
		})
	}
}

type failingOpenAIHTTPUpstream struct {
	err       error
	calls     int
	proxyURL  string
	proxyURLs []string
}

func (u *failingOpenAIHTTPUpstream) Do(_ *http.Request, proxyURL string, _ int64, _ int) (*http.Response, error) {
	u.calls++
	u.proxyURL = proxyURL
	u.proxyURLs = append(u.proxyURLs, proxyURL)
	return nil, u.err
}

func (u *failingOpenAIHTTPUpstream) DoWithTLS(_ *http.Request, proxyURL string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.calls++
	u.proxyURL = proxyURL
	u.proxyURLs = append(u.proxyURLs, proxyURL)
	return nil, u.err
}

// A durable proxy/credential failure must return a failover error so the handler
// switches to a healthy account instead of writing a hard 502 itself — and must
// NOT touch account scheduling state.
//
// 传输层故障（代理凭证过期、DNS 不通、TCP 被拒）说明的是这条出网路径坏了，不是账号
// 本身没额度。摘账号只留给额度耗尽这类确实指向账号自身的信号，否则一次代理抖动会连带
// 把一个健康账号关在池外 10 分钟，而 failover 本身已经把这一发救回来了。
func TestHandleOpenAIUpstreamTransportError_PersistentFailsOverWithoutEviction(t *testing.T) {
	repo := &openaiTransportAccountRepoStub{}
	svc := &OpenAIGatewayService{accountRepo: repo}
	proxyID := int64(10060)
	account := &Account{
		ID:       4627,
		Name:     "proxy-expired",
		Platform: PlatformOpenAI,
		ProxyID:  &proxyID,
		Proxy:    &Proxy{ID: proxyID, Name: "wldsg82-ipv6-10060"},
	}
	c, rec := newOpenAITransportErrTestContext()

	retErr := svc.handleOpenAIUpstreamTransportError(context.Background(), c, account,
		errors.New(`Post "https://chatgpt.com/backend-api/codex/responses": socks connect tcp 85.255.176.68:12324->chatgpt.com:443: username/password authentication failed`), false)

	// Failover error (handler will switch accounts), not a direct response.
	var fo *UpstreamFailoverError
	require.True(t, errors.As(retErr, &fo), "persistent error must return *UpstreamFailoverError")
	require.Equal(t, http.StatusBadGateway, fo.StatusCode)
	require.True(t, fo.ShouldRetryNextAccount())

	// Persistent transport fault → still no eviction, neither persisted nor in-memory.
	require.Empty(t, repo.tempUnschedCalls, "transport fault must not unschedule the account")
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account), "transport fault must not block the account in memory")

	// Must NOT write a response body — the handler owns the (failover) response.
	require.Equal(t, 0, rec.Body.Len())

	rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok)
	events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.NotNil(t, events[0].ProxyID)
	require.Equal(t, proxyID, *events[0].ProxyID)
	require.Equal(t, "wldsg82-ipv6-10060", events[0].ProxyName)
}

// A transient blip should fail over but must NOT evict the account.
func TestHandleOpenAIUpstreamTransportError_TransientFailsOverWithoutEviction(t *testing.T) {
	repo := &openaiTransportAccountRepoStub{}
	svc := &OpenAIGatewayService{accountRepo: repo}
	account := &Account{ID: 99, Name: "flaky", Platform: PlatformOpenAI}
	c, rec := newOpenAITransportErrTestContext()

	err := svc.handleOpenAIUpstreamTransportError(context.Background(), c, account,
		errors.New(`Post "https://chatgpt.com/...": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`), false)

	var fo *UpstreamFailoverError
	require.True(t, errors.As(err, &fo), "transient error must return *UpstreamFailoverError")
	require.Equal(t, http.StatusBadGateway, fo.StatusCode)

	// Transient → do NOT evict.
	require.Empty(t, repo.tempUnschedCalls)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
	require.Equal(t, 0, rec.Body.Len())
}

// context.Canceled means the client disconnected — do NOT fail over to another
// account and do NOT temporarily evict this one.
func TestHandleOpenAIUpstreamTransportError_ContextCanceled_NoFailoverNoEviction(t *testing.T) {
	repo := &openaiTransportAccountRepoStub{}
	svc := &OpenAIGatewayService{accountRepo: repo}
	account := &Account{ID: 77, Name: "healthy", Platform: PlatformOpenAI}
	c, rec := newOpenAITransportErrTestContext()

	err := svc.handleOpenAIUpstreamTransportError(context.Background(), c, account,
		context.Canceled, false)

	// Must NOT be a failover error.
	var fo *UpstreamFailoverError
	require.False(t, errors.As(err, &fo), "context.Canceled must NOT return *UpstreamFailoverError")
	require.NotNil(t, err, "must return a non-nil error")

	// Must NOT evict the account.
	require.Empty(t, repo.tempUnschedCalls, "context.Canceled must not trigger temp-unsched DB write")
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account), "context.Canceled must not block account in-memory")

	// Must NOT write a response body.
	require.Equal(t, 0, rec.Body.Len())
}

// context.Canceled wrapped inside another error must also avoid failover.
func TestHandleOpenAIUpstreamTransportError_WrappedContextCanceled_NoFailover(t *testing.T) {
	repo := &openaiTransportAccountRepoStub{}
	svc := &OpenAIGatewayService{accountRepo: repo}
	account := &Account{ID: 78, Name: "healthy2", Platform: PlatformOpenAI}
	c, _ := newOpenAITransportErrTestContext()

	wrapped := fmt.Errorf("http request failed: %w", context.Canceled)
	err := svc.handleOpenAIUpstreamTransportError(context.Background(), c, account, wrapped, false)

	var fo *UpstreamFailoverError
	require.False(t, errors.As(err, &fo), "wrapped context.Canceled must NOT return *UpstreamFailoverError")
	require.Empty(t, repo.tempUnschedCalls)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
}

// With no DB configured the transport path must still degrade to a plain
// failover and leave scheduling state alone — a nil accountRepo must not panic
// and must not produce an in-memory block either.
func TestHandleOpenAIUpstreamTransportError_NilAccountRepo_NoEviction(t *testing.T) {
	svc := &OpenAIGatewayService{accountRepo: nil}
	account := &Account{ID: 55, Name: "no-db", Platform: PlatformOpenAI}
	c, _ := newOpenAITransportErrTestContext()

	err := svc.handleOpenAIUpstreamTransportError(context.Background(), c, account,
		errors.New(`dial tcp 1.2.3.4:443: connect: connection refused`), false)

	var fo *UpstreamFailoverError
	require.True(t, errors.As(err, &fo), "must still fail over without a DB")
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account),
		"transport fault must not block the account in memory")
}

func openAITransportPoolModeAccount(id int64) *Account {
	return &Account{
		ID:          id,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"pool_mode": true},
	}
}

func TestHandleOpenAIUpstreamTransportError_PoolModeReachabilityFailsOverWithoutCooldown(t *testing.T) {
	repo := &openaiTransportAccountRepoStub{}
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: &config.Config{}}
	account := openAITransportPoolModeAccount(8542)
	c, _ := newOpenAITransportErrTestContext()
	transportErr := &url.Error{
		Op:  "Post",
		URL: "https://pool.example.test/v1/responses",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
	}

	var failover *UpstreamFailoverError
	require.ErrorAs(t, svc.handleOpenAIUpstreamTransportError(context.Background(), c, account, transportErr, false), &failover)
	require.Empty(t, repo.tempUnschedCalls)
	require.Nil(t, account.TempUnschedulableUntil)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
}

func TestHandleOpenAIUpstreamTransportError_PoolModeProxyAuthFailsOverWithoutEviction(t *testing.T) {
	repo := &openaiTransportAccountRepoStub{}
	svc := &OpenAIGatewayService{accountRepo: repo, cfg: &config.Config{}}
	account := openAITransportPoolModeAccount(8543)
	c, _ := newOpenAITransportErrTestContext()

	var failover *UpstreamFailoverError
	require.ErrorAs(t, svc.handleOpenAIUpstreamTransportError(context.Background(), c, account,
		errors.New(`Post "https://pool.example.test/v1/responses": socks connect tcp 10.0.0.1:1080->pool.example.test:443: username/password authentication failed`), false), &failover)
	require.Empty(t, repo.tempUnschedCalls, "transport fault must not unschedule pool-mode accounts")
	require.Nil(t, account.TempUnschedulableUntil)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
}

// context.DeadlineExceeded is NOT special-cased — a slow upstream is worth failing over.
func TestHandleOpenAIUpstreamTransportError_DeadlineExceeded_StillFailsOver(t *testing.T) {
	repo := &openaiTransportAccountRepoStub{}
	svc := &OpenAIGatewayService{accountRepo: repo}
	account := &Account{ID: 79, Name: "slow", Platform: PlatformOpenAI}
	c, _ := newOpenAITransportErrTestContext()

	err := svc.handleOpenAIUpstreamTransportError(context.Background(), c, account,
		context.DeadlineExceeded, false)

	var fo *UpstreamFailoverError
	require.True(t, errors.As(err, &fo), "context.DeadlineExceeded must still return *UpstreamFailoverError")
}

func TestForwardAsRawChatCompletions_TransportErrorFailsOver(t *testing.T) {
	repo := &openaiTransportAccountRepoStub{}
	upstream := &failingOpenAIHTTPUpstream{
		err: errors.New(`Post "https://opencode.ai/zen/v1/chat/completions": EOF`),
	}
	svc := &OpenAIGatewayService{
		accountRepo:  repo,
		httpUpstream: upstream,
		cfg: &config.Config{
			Security: config.SecurityConfig{
				URLAllowlist: config.URLAllowlistConfig{Enabled: false},
			},
		},
	}
	proxyID := int64(8001)
	proxy := &Proxy{
		ID:       proxyID,
		Name:     "oxylabs-uk-8001",
		Protocol: "http",
		Host:     "proxy.example",
		Port:     8080,
	}
	account := &Account{
		ID:          81,
		Name:        "oc-20053",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://opencode.ai/zen/v1"},
		ProxyID:     &proxyID,
		Proxy:       proxy,
	}
	c, rec := newOpenAITransportErrTestContext()
	body := []byte(`{"model":"deepseek-v4-flash-free","messages":[{"role":"user","content":"hello"}]}`)

	_, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")

	require.Equal(t, 1, upstream.calls)
	require.Equal(t, proxy.URL(), upstream.proxyURL)
	var fo *UpstreamFailoverError
	require.True(t, errors.As(err, &fo), "transport error must trigger account failover")
	require.Equal(t, http.StatusBadGateway, fo.StatusCode)
	require.Empty(t, repo.tempUnschedCalls, "plain EOF is transient: fail over but do not evict")
	require.Equal(t, 0, rec.Body.Len(), "service must not write a hard 502 before handler can fail over")

	rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok)
	events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.NotNil(t, events[0].ProxyID)
	require.Equal(t, proxyID, *events[0].ProxyID)
	require.Equal(t, proxy.Name, events[0].ProxyName)
}

func TestForwardAsRawChatCompletions_RecordsProxyPerAccountAttempt(t *testing.T) {
	upstream := &failingOpenAIHTTPUpstream{err: errors.New("EOF")}
	svc := &OpenAIGatewayService{
		accountRepo:  &openaiTransportAccountRepoStub{},
		httpUpstream: upstream,
		cfg: &config.Config{Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{Enabled: false},
		}},
	}
	proxyA := &Proxy{ID: 10060, Name: "proxy-a", Protocol: "http", Host: "proxy-a.example", Port: 8080}
	proxyB := &Proxy{ID: 8001, Name: "proxy-b", Protocol: "http", Host: "proxy-b.example", Port: 8080}
	fallbackOriginID := int64(10150)
	accounts := []*Account{
		{ID: 81, Name: "account-a", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "a", "base_url": "https://example.com/v1"}, ProxyID: &proxyA.ID, Proxy: proxyA},
		{ID: 82, Name: "account-b", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "b", "base_url": "https://example.com/v1"}, ProxyID: &proxyB.ID, Proxy: proxyB, ProxyFallbackOriginID: &fallbackOriginID},
		{ID: 83, Name: "account-direct", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "c", "base_url": "https://example.com/v1"}},
	}
	c, _ := newOpenAITransportErrTestContext()
	body := []byte(`{"model":"test","messages":[{"role":"user","content":"hello"}]}`)

	for _, account := range accounts {
		_, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, err, &failoverErr)
	}

	require.Equal(t, []string{proxyA.URL(), proxyB.URL(), ""}, upstream.proxyURLs)
	rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok)
	events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 3)
	for i, proxy := range []*Proxy{proxyA, proxyB} {
		require.NotNil(t, events[i].ProxyID)
		require.Equal(t, proxy.ID, *events[i].ProxyID)
		require.Equal(t, proxy.Name, events[i].ProxyName)
	}
	require.Nil(t, events[2].ProxyID)
	require.Equal(t, opsProxyNameDirect, events[2].ProxyName)
}

func TestHandleOpenAIUpstreamTransportError_RecordsOllamaActivityOnly(t *testing.T) {
	deferred := NewDeferredService(nil, nil, time.Second)
	svc := &OpenAIGatewayService{
		accountRepo:     &openaiTransportAccountRepoStub{},
		deferredService: deferred,
	}
	ollama := &Account{
		ID: 501, Name: "ollama-cloud", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "k-ollama", "base_url": "https://ollama.com"},
	}
	other := &Account{
		ID: 502, Name: "openai-official", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "k-openai", "base_url": "https://api.openai.com"},
	}
	c, _ := newOpenAITransportErrTestContext()

	_ = svc.handleOpenAIUpstreamTransportError(context.Background(), c, ollama, errors.New("connection reset"), false)
	_ = svc.handleOpenAIUpstreamTransportError(context.Background(), c, other, errors.New("connection reset"), false)

	_, ok := deferred.lastUsedUpdates.Load(int64(501))
	require.True(t, ok, "Ollama Cloud transport error must schedule last_used activity")
	_, ok = deferred.lastUsedUpdates.Load(int64(502))
	require.False(t, ok, "non-Ollama transport error must not schedule Ollama activity")
}

func TestHandleOpenAIUpstreamTransportError_ContextCanceledSkipsOllamaActivity(t *testing.T) {
	deferred := NewDeferredService(nil, nil, time.Second)
	svc := &OpenAIGatewayService{
		accountRepo:     &openaiTransportAccountRepoStub{},
		deferredService: deferred,
	}
	ollama := &Account{
		ID: 503, Name: "ollama-canceled", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "k-ollama", "base_url": "https://ollama.com"},
	}
	c, _ := newOpenAITransportErrTestContext()

	err := svc.handleOpenAIUpstreamTransportError(context.Background(), c, ollama, context.Canceled, false)

	require.ErrorIs(t, err, context.Canceled)
	_, ok := deferred.lastUsedUpdates.Load(int64(503))
	require.False(t, ok, "context.Canceled is client disconnect before a fault; do not count as Ollama activity")
}

func TestHandleOpenAIAccountUpstreamError_RecordsOllamaActivityOnly(t *testing.T) {
	deferred := NewDeferredService(nil, nil, time.Second)
	svc := &OpenAIGatewayService{deferredService: deferred}
	ollama := &Account{
		ID: 504, Name: "ollama-429", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "k-ollama", "base_url": "https://ollama.com"},
	}
	other := &Account{
		ID: 505, Name: "openai-429", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "k-openai", "base_url": "https://api.openai.com"},
	}

	_ = svc.handleOpenAIAccountUpstreamError(context.Background(), ollama, http.StatusTooManyRequests, http.Header{}, []byte(`{"error":{"message":"rate"}}`), "gpt-test")
	_ = svc.handleOpenAIAccountUpstreamError(context.Background(), other, http.StatusTooManyRequests, http.Header{}, []byte(`{"error":{"message":"rate"}}`), "gpt-test")

	_, ok := deferred.lastUsedUpdates.Load(int64(504))
	require.True(t, ok, "Ollama Cloud non-2xx must schedule last_used activity")
	_, ok = deferred.lastUsedUpdates.Load(int64(505))
	require.False(t, ok, "non-Ollama non-2xx must not schedule Ollama activity")
}
