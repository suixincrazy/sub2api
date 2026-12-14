package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"go.uber.org/zap"
)

// TempUnscheduler 用于 HandleFailoverError 中同账号重试耗尽后的临时封禁。
// GatewayService 隐式实现此接口。
type TempUnscheduler interface {
	TempUnscheduleRetryableError(ctx context.Context, accountID int64, failoverErr *service.UpstreamFailoverError)
}

// FailoverAction 表示 failover 错误处理后的下一步动作
type FailoverAction int

const (
	// FailoverContinue 继续循环（同账号重试或切换账号，调用方统一 continue）
	FailoverContinue FailoverAction = iota
	// FailoverExhausted 切换次数耗尽（调用方应返回错误响应）
	FailoverExhausted
	// FailoverCanceled context 已取消（调用方应直接 return）
	FailoverCanceled
)

const (
	// maxSameAccountRetries 同账号重试次数默认上限（针对 RetryableOnSameAccount 错误）。
	// 生产调用方通常传入账号级配置 account.GetPoolModeRetryCount()，该常量仅作兜底/测试默认值。
	maxSameAccountRetries = 3
	// sameAccountRetryDelay 同账号重试间隔
	sameAccountRetryDelay = 500 * time.Millisecond
	// maxRequestScopedRetryDelay 限制请求级瞬时错误的指数退避上限，避免高重试配置
	// 将单次请求拖入分钟级等待。
	maxRequestScopedRetryDelay = 8 * time.Second
	// singleAccountBackoffDelay 单账号分组 503 退避重试固定延时。
	// Service 层在 SingleAccountRetry 模式下已做充分原地重试（最多 3 次、总等待 30s），
	// Handler 层只需短暂间隔后重新进入 Service 层即可。
	singleAccountBackoffDelay = 2 * time.Second
	// maxProfitVetoAttempts 单次请求内允许的分组利润门终检否决次数上限。
	// 利润否决不产生上游请求，因此不会推进 SwitchCount；没有独立上限的话，
	// 「选号 → 终检否决 → 重选」在候选池与账号快照短暂不一致时可以空转很久。
	// 取值与 maxAccountSwitches 默认值一致：混合定价的大分组仍有充分重选机会，
	// 同时把整池越线时的无谓选号开销限制在常数级。
	maxProfitVetoAttempts = 10
	// maxSelectionExhaustedRetries 单次请求内允许的「整档试完 → 退避 → 重选」轮数上限。
	//
	// 必须有这个独立上限：退避分支清空排除列表后，如果账号已在本次请求里被临时封禁，
	// 选号会继续失败，而这条路径根本走不到 HandleFailoverError，SwitchCount 不前进
	// ——退避条件于是永远成立，形成 2 秒一轮的活锁（#4925 就是同一类）。
	// 取值与 maxAccountSwitches / maxProfitVetoAttempts 一致，最坏客户端多等
	// maxSelectionExhaustedRetries × singleAccountBackoffDelay。
	maxSelectionExhaustedRetries = 10
	// stickyAccountRetryMax / stickyAccountRetryBudget 粘性绑定号上瞬时 5xx 的原地退避上限。
	// 上游提示缓存按账号隔离：换号等于把整段前缀在新号上重写一遍（实测 10~14 万 token、
	// 约 $1/次，且备用中转号首字更慢），而绑定号的 "No available accounts" 这类 503
	// 实测多在数秒到数十秒内自愈。所以先在绑定号上退避重试，预算用完才换号。
	stickyAccountRetryMax      = 6
	stickyAccountRetryBudget   = 45 * time.Second
	stickyAccountRetryBaseWait = 1 * time.Second
	stickyAccountRetryMaxWait  = 8 * time.Second
	// stickySameAccountRetryMaxAttemptElapsed 单次上游尝试已耗时 >= 25s 才失败报 5xx 时，
	// 不再在粘性绑定号上继续原地退避重试，避免长耗时超时后叠加 200s+ 重复等待。
	stickySameAccountRetryMaxAttemptElapsed = 25 * time.Second
)

// profitVetoExhaustedMessage 是利润否决次数耗尽时返回给客户端的文案。
// 语义上等同于「无可用账号」：候选账号都不满足分组的利润约束。
const profitVetoExhaustedMessage = "No available accounts: all candidates rejected by group profit control"

func appendUpstreamRetryAfterField(fields []zap.Field, failoverErr *service.UpstreamFailoverError) []zap.Field {
	if failoverErr != nil && failoverErr.UpstreamRetryAfter > 0 {
		return append(fields, zap.Duration("upstream_retry_after", failoverErr.UpstreamRetryAfter))
	}
	return fields
}

func sameAccountRetryDelayFor(failoverErr *service.UpstreamFailoverError, retryCount int) time.Duration {
	if failoverErr == nil {
		return sameAccountRetryDelay
	}
	if failoverErr.SameAccountRetryDelay > 0 {
		return failoverErr.SameAccountRetryDelay
	}
	if !failoverErr.RequestScopedTransient || retryCount <= 1 {
		return sameAccountRetryDelay
	}

	delay := sameAccountRetryDelay
	for i := 1; i < retryCount; i++ {
		if delay >= maxRequestScopedRetryDelay/2 {
			return maxRequestScopedRetryDelay
		}
		delay *= 2
	}
	return delay
}

// wsSameAccountRetryAllowed preserves the WebSocket retry contract: an OAuth
// 429 deadline or a request-scoped transient failure may use the existing
// retry budget. The caller checks that the current turn can be replayed.
func wsSameAccountRetryAllowed(account *service.Account, failoverErr *service.UpstreamFailoverError, retryCount int) bool {
	if account == nil || failoverErr == nil {
		return false
	}
	if (failoverErr.StatusCode != http.StatusTooManyRequests || failoverErr.SameAccountRetryDeadline.IsZero()) && !failoverErr.RequestScopedTransient {
		return false
	}
	return sameAccountRetryAllowed(failoverErr, retryCount, effectiveSameAccountRetryLimit(failoverErr, account))
}

func sameAccountRetryAllowed(failoverErr *service.UpstreamFailoverError, retryCount, retryLimit int) bool {
	if failoverErr == nil || !failoverErr.RetryableOnSameAccount {
		return false
	}
	if !sameAccountRetryDeadlineAllows(failoverErr) {
		return false
	}
	// Error-specific caps (Grok capacity/stream-idle) remain hard limits even
	// when the error also carries a freshly reconstructed deadline.
	if failoverErr.SameAccountRetryMax > 0 {
		if retryLimit <= 0 {
			return false
		}
		if failoverErr.SameAccountRetryMax < retryLimit {
			retryLimit = failoverErr.SameAccountRetryMax
		}
		return retryCount < retryLimit
	}
	// OAuth 429 explicitly opts into a deadline window. It is intentionally not
	// bounded by the ordinary/default pool retry count.
	if !failoverErr.SameAccountRetryDeadline.IsZero() {
		return true
	}
	return retryLimit > 0 && retryCount < retryLimit
}

// sameAccountRetryDeadlineAllows prevents a retry from starting after the
// service-provided same-account retry window has elapsed.
func sameAccountRetryDeadlineAllows(failoverErr *service.UpstreamFailoverError) bool {
	return failoverErr == nil || failoverErr.SameAccountRetryDeadline.IsZero() || time.Now().Before(failoverErr.SameAccountRetryDeadline)
}

// sameAccountRetryDeadlineBound reports whether the same-account retry budget is
// bounded by the OAuth 429 deadline window rather than the pool-mode retry
// count. sameAccountRetryAllowed ignores the count in that case on purpose: the
// window, not a counter, decides how many attempts fit.
//
// Like sameAccountRetryLogLimit it describes the budget shape only: it is meant
// to be called once sameAccountRetryAllowed has accepted the attempt, so it does
// not re-check RetryableOnSameAccount or an already elapsed deadline.
func sameAccountRetryDeadlineBound(failoverErr *service.UpstreamFailoverError) bool {
	return failoverErr != nil &&
		failoverErr.SameAccountRetryMax <= 0 &&
		!failoverErr.SameAccountRetryDeadline.IsZero()
}

// sameAccountRetryLogLimit reports the retry cap that actually applies, so the
// structured retry logs never print a retry_count above the retry_limit they
// report (see #9245). A deadline-bound budget has no count cap: it is logged as
// -1 (0 already means same-account retries are disabled) and the remaining
// window is carried by sameAccountRetryBudgetRemaining.
func sameAccountRetryLogLimit(failoverErr *service.UpstreamFailoverError, retryLimit int) int {
	if sameAccountRetryDeadlineBound(failoverErr) {
		return -1
	}
	if failoverErr == nil || failoverErr.SameAccountRetryMax <= 0 {
		return retryLimit
	}
	if retryLimit <= 0 {
		return retryLimit
	}
	if failoverErr.SameAccountRetryMax < retryLimit {
		return failoverErr.SameAccountRetryMax
	}
	return retryLimit
}

// sameAccountRetryBudgetRemaining reports how much of the deadline-bound
// same-account retry budget is left. It is zero for count-bound budgets and for
// windows that already elapsed, matching sameAccountRetryDeadlineAllows.
//
// The log field is emitted unconditionally so the event schema stays fixed for
// log pipelines; read 0 together with retry_limit=-1 as "window already spent"
// and with a positive retry_limit as "count-bound budget".
func sameAccountRetryBudgetRemaining(failoverErr *service.UpstreamFailoverError) time.Duration {
	if !sameAccountRetryDeadlineBound(failoverErr) {
		return 0
	}
	remaining := time.Until(failoverErr.SameAccountRetryDeadline)
	if remaining <= 0 {
		return 0
	}
	return remaining
}

// effectiveSameAccountRetryLimit applies an error-specific cap without
// overriding an explicit account setting of zero (which disables retries).
func effectiveSameAccountRetryLimit(failoverErr *service.UpstreamFailoverError, account *service.Account) int {
	if account == nil {
		return 0
	}
	limit := account.GetPoolModeRetryCount()
	if limit > 0 && failoverErr != nil && failoverErr.SameAccountRetryMax > 0 && failoverErr.SameAccountRetryMax < limit {
		return failoverErr.SameAccountRetryMax
	}
	return limit
}

// FailoverState 跨循环迭代共享的 failover 状态
type FailoverState struct {
	SwitchCount           int
	MaxSwitches           int
	FailedAccountIDs      map[int64]struct{}
	ExcludedPlatforms     map[string]struct{}
	RebindStickyOnSuccess bool
	LastAttemptElapsed    time.Duration
	SameAccountRetryCount map[int64]int
	LastFailoverErr       *service.UpstreamFailoverError
	ForceCacheBilling     bool
	hasBoundSession       bool

	// profitVetoedAccountIDs 记录被分组利润门终检否决的账号，是 FailedAccountIDs
	// 的子集。之所以单独维护：HandleSelectionExhausted 的 503 退避分支会清空
	// FailedAccountIDs，而利润否决在同一请求内的判定不会改变（下游倍率 D 已在
	// 请求开始冻结），被清空的账号会被立即重选并再次否决，形成没有任何上游请求、
	// SwitchCount 也不前进的活锁。清空后必须把它们放回排除集。
	profitVetoedAccountIDs map[int64]struct{}
	// platformExcludedAccountIDs 记录因跨平台兼容性排除而被跳过的账号，同样需要在
	// HandleSelectionExhausted 清空 FailedAccountIDs 后保留，避免非池分组反复重选已排除平台。
	platformExcludedAccountIDs map[int64]struct{}
	// LastFailedAccountPlatform 记录最近一次失败尝试对应的账号平台，供复合池耗尽时
	// 按真实上游平台匹配错误透传规则。
	LastFailedAccountPlatform string
	// profitVetoCount 本次请求累计的利润否决次数，用于 maxProfitVetoAttempts 上限。
	profitVetoCount int
	// selectionExhaustedRetries 本次请求累计的「整档试完 → 退避 → 重选」轮数，
	// 用于 maxSelectionExhaustedRetries 上限（防活锁，见该常量注释）。
	selectionExhaustedRetries int
	// backoffDelay 整档重选前的退避时长；零值使用 singleAccountBackoffDelay。
	// 存在这个字段只为了让测试把退避压到纳秒级——否则钉活锁上限的测试要跑
	// maxSelectionExhaustedRetries × 2s。生产路径不设置它。
	backoffDelay time.Duration

	// stickyAccountID 本请求粘性会话绑定的账号（0 = 无绑定），见 stickyAccountRetryMax。
	stickyAccountID    int64
	stickyRetryCount   int
	stickyRetryStarted time.Time
	// stickyRetryBaseWait 仅供测试压缩退避时长；零值使用 stickyAccountRetryBaseWait。
	stickyRetryBaseWait time.Duration
}

// SetStickyAccount 登记本请求粘性会话绑定的账号，使其瞬时 5xx 先原地退避重试再换号。
func (s *FailoverState) SetStickyAccount(accountID int64) {
	s.stickyAccountID = accountID
}

// IsPlatformExcluded 返回指定平台是否已在本请求内因兼容性失败被整平台排除。
func (s *FailoverState) IsPlatformExcluded(platform string) bool {
	if s == nil || platform == "" || len(s.ExcludedPlatforms) == 0 {
		return false
	}
	_, ok := s.ExcludedPlatforms[platform]
	return ok
}

// RecordAttemptElapsed 记录最近一次上游转发尝试的耗时，供粘性同号重试门控使用。
func (s *FailoverState) RecordAttemptElapsed(d time.Duration) {
	if s == nil {
		return
	}
	s.LastAttemptElapsed = d
}

// stickyAccountRetryEligible 只放行与账号凭证无关、可能自愈的上游 5xx。
// 429 不在内：服务层已有同号 429 重发（retryUpstream429），再叠一层只会成倍拖长。
func stickyAccountRetryEligible(failoverErr *service.UpstreamFailoverError) bool {
	if failoverErr == nil || failoverErr.IsCredentialFailure() || failoverErr.BoundUpstreamPassthrough ||
		failoverErr.Stage == service.GatewayFailureStageRequestCompatibility {
		return false
	}
	switch failoverErr.StatusCode {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (s *FailoverState) stickyAccountRetryAllowed(accountID int64, failoverErr *service.UpstreamFailoverError) bool {
	if s.stickyAccountID == 0 || accountID != s.stickyAccountID || !stickyAccountRetryEligible(failoverErr) {
		return false
	}
	if s.LastAttemptElapsed >= stickySameAccountRetryMaxAttemptElapsed {
		return false
	}
	if s.stickyRetryCount >= stickyAccountRetryMax {
		return false
	}
	return s.stickyRetryCount == 0 || time.Since(s.stickyRetryStarted) < stickyAccountRetryBudget
}

// stickyRetryDelay 返回第 n 次（从 1 起）粘性原地重试前的等待：1s,2s,4s,8s,8s...
func (s *FailoverState) stickyRetryDelay(n int) time.Duration {
	base := s.stickyRetryBaseWait
	if base <= 0 {
		base = stickyAccountRetryBaseWait
	}
	// 上限与基数成比例，测试压缩基数时上限同比缩小。
	maxWait := base * (stickyAccountRetryMaxWait / stickyAccountRetryBaseWait)
	delay := base
	for i := 1; i < n && delay < maxWait; i++ {
		delay *= 2
	}
	if delay > maxWait {
		delay = maxWait
	}
	return delay
}

// selectionBackoff 返回整档重选前的退避时长。
func (s *FailoverState) selectionBackoff() time.Duration {
	if s.backoffDelay > 0 {
		return s.backoffDelay
	}
	return singleAccountBackoffDelay
}

// NewFailoverState 创建 failover 状态
func NewFailoverState(maxSwitches int, hasBoundSession bool) *FailoverState {
	return &FailoverState{
		MaxSwitches:            maxSwitches,
		FailedAccountIDs:       make(map[int64]struct{}),
		SameAccountRetryCount:  make(map[int64]int),
		hasBoundSession:        hasBoundSession,
		profitVetoedAccountIDs: make(map[int64]struct{}),
	}
}

// RecordProfitVeto 记录一次分组利润门终检否决：把账号加入排除列表（同时登记到
// 利润否决集，使其不被 503 退避分支清掉）并递增否决计数。
//
// 返回 FailoverContinue 表示调用方可以继续重选下一个账号；返回 FailoverExhausted
// 表示本次请求的利润否决次数已达上限，调用方应按「无可用账号」终止，
// 不得继续 continue。
func (s *FailoverState) RecordProfitVeto(accountID int64) FailoverAction {
	s.FailedAccountIDs[accountID] = struct{}{}
	if s.profitVetoedAccountIDs == nil {
		s.profitVetoedAccountIDs = make(map[int64]struct{})
	}
	s.profitVetoedAccountIDs[accountID] = struct{}{}
	s.profitVetoCount++
	if s.profitVetoCount >= maxProfitVetoAttempts {
		return FailoverExhausted
	}
	return FailoverContinue
}

// ProfitVetoCount 返回本次请求累计的利润否决次数（供日志使用）。
func (s *FailoverState) ProfitVetoCount() int { return s.profitVetoCount }

// allExclusionsAreProfitVetoed 判断排除列表是否已全部由利润门否决贡献。
// 此时清空 FailedAccountIDs 会被原样恢复，退避重试不会带来任何新候选。
func (s *FailoverState) allExclusionsAreProfitVetoed() bool {
	if len(s.profitVetoedAccountIDs) == 0 || len(s.FailedAccountIDs) == 0 {
		return false
	}
	for id := range s.FailedAccountIDs {
		if _, ok := s.profitVetoedAccountIDs[id]; !ok {
			return false
		}
	}
	return true
}

// HandleFailoverError 处理 UpstreamFailoverError，返回下一步动作。
// 包含：缓存计费判断、同账号重试、临时封禁、切换计数、Antigravity 延时。
func (s *FailoverState) HandleFailoverError(
	ctx context.Context,
	gatewayService TempUnscheduler,
	accountID int64,
	platform string,
	retryLimit int,
	failoverErr *service.UpstreamFailoverError,
) FailoverAction {
	// 客户端已断开：failover 只会用已取消的 context 重新选号并必然失败，
	// 不应再被当成账号耗尽处理（误报 502）。
	if ctx != nil && ctx.Err() != nil {
		return FailoverCanceled
	}
	s.LastFailoverErr = failoverErr
	if platform != "" {
		s.LastFailedAccountPlatform = platform
	}
	if failoverErr == nil || !failoverErr.ShouldRetryNextAccount() {
		return FailoverExhausted
	}

	if failoverErr.ExcludePlatform != "" {
		if s.ExcludedPlatforms == nil {
			s.ExcludedPlatforms = make(map[string]struct{})
		}
		s.ExcludedPlatforms[failoverErr.ExcludePlatform] = struct{}{}
		if failoverErr.ExcludePlatform == platform {
			s.ExcludePlatformAccount(accountID)
		}
	}
	if failoverErr.RebindStickyOnSuccess {
		s.RebindStickyOnSuccess = true
	}

	isCompatFailure := failoverErr.Stage == service.GatewayFailureStageRequestCompatibility
	skipSameAccountRetry := isCompatFailure || (failoverErr.ExcludePlatform != "" && failoverErr.ExcludePlatform == platform)

	// 同账号重试不算切换账号，粘性会话仅在实际切换时强制缓存计费。
	retryCount := s.SameAccountRetryCount[accountID]
	sameAccountRetry := !skipSameAccountRetry && sameAccountRetryAllowed(failoverErr, retryCount, retryLimit)
	stickyRetry := !skipSameAccountRetry && !sameAccountRetry && s.stickyAccountRetryAllowed(accountID, failoverErr)
	if needForceCacheBilling(s.hasBoundSession, failoverErr, sameAccountRetry || stickyRetry) {
		s.ForceCacheBilling = true
	}

	// 粘性绑定号的瞬时 5xx：原地退避重试，保住该号上的提示缓存（不进失败列表、不计切换）。
	if stickyRetry {
		if s.stickyRetryCount == 0 {
			s.stickyRetryStarted = time.Now()
		}
		s.stickyRetryCount++
		retryDelay := s.stickyRetryDelay(s.stickyRetryCount)
		logger.FromContext(ctx).Warn("gateway.failover_sticky_account_retry",
			zap.Int64("account_id", accountID),
			zap.Int("upstream_status", failoverErr.StatusCode),
			zap.Int("sticky_retry_count", s.stickyRetryCount),
			zap.Int("sticky_retry_max", stickyAccountRetryMax),
			zap.Duration("retry_delay", retryDelay),
		)
		if !sleepWithContext(ctx, retryDelay) {
			return FailoverCanceled
		}
		return FailoverContinue
	}

	// 同账号重试：对 RetryableOnSameAccount 的临时性错误，先在同一账号上重试。
	// 重试次数上限 retryLimit 由调用方传入（账号级 pool_mode_retry_count 配置）。
	if sameAccountRetry {
		s.SameAccountRetryCount[accountID]++
		retryDelay := sameAccountRetryDelayFor(failoverErr, s.SameAccountRetryCount[accountID])
		retryFields := appendUpstreamRetryAfterField([]zap.Field{
			zap.Int64("account_id", accountID),
			zap.Int("upstream_status", failoverErr.StatusCode),
			zap.Int("same_account_retry_count", s.SameAccountRetryCount[accountID]),
			zap.Int("same_account_retry_max", sameAccountRetryLogLimit(failoverErr, retryLimit)),
			zap.Duration("retry_delay", retryDelay),
			zap.Duration("retry_budget_remaining", sameAccountRetryBudgetRemaining(failoverErr)),
		}, failoverErr)
		logger.FromContext(ctx).Warn("gateway.failover_same_account_retry", retryFields...)
		if !sleepWithContext(ctx, retryDelay) {
			return FailoverCanceled
		}
		return FailoverContinue
	}

	// 同账号重试用尽，执行临时封禁（请求兼容性失败不归责于账号健康）
	if !isCompatFailure && failoverErr.RetryableOnSameAccount {
		gatewayService.TempUnscheduleRetryableError(ctx, accountID, failoverErr)
	}

	// 加入失败列表
	if s.FailedAccountIDs == nil {
		s.FailedAccountIDs = make(map[int64]struct{})
	}
	s.FailedAccountIDs[accountID] = struct{}{}

	// 检查是否耗尽
	if s.SwitchCount >= s.MaxSwitches {
		return FailoverExhausted
	}

	// 递增切换计数
	s.SwitchCount++
	switchFields := appendUpstreamRetryAfterField([]zap.Field{
		zap.Int64("account_id", accountID),
		zap.Int("upstream_status", failoverErr.StatusCode),
		zap.Int("switch_count", s.SwitchCount),
		zap.Int("max_switches", s.MaxSwitches),
	}, failoverErr)
	if failoverErr.ExcludePlatform != "" {
		switchFields = append(switchFields, zap.String("exclude_platform", failoverErr.ExcludePlatform))
	}
	logger.FromContext(ctx).Warn("gateway.failover_switch_account", switchFields...)

	// Antigravity 平台换号线性递增延时（请求兼容性失败不休眠，立即切换平台）
	if !isCompatFailure && platform == service.PlatformAntigravity {
		delay := time.Duration(s.SwitchCount-1) * time.Second
		if !sleepWithContext(ctx, delay) {
			return FailoverCanceled
		}
	}

	return FailoverContinue
}

// shouldRetryAfterSelectionExhausted 判断「本档账号都试过一遍还是没成」之后，
// 是否值得退避一下再来一轮。
//
// 值得重来的是**瞬时**不可用：5xx（含提交前断流那种 502）、429，以及上游明确标成
// 可重试 / 请求级瞬时的错误。这些账号下一秒可能就恢复，直接给客户端报错等于
// 放弃了一个本来能成功的请求——「碰到不可用就换号、换不到就继续循环」要的正是这个。
//
// 不值得重来的是**确定性**失败：400 参数错、凭证失效。它们在每个账号上都会以同样的
// 方式失败，重来一轮只是把同一个错误推迟十几秒才告诉客户端。
func shouldRetryAfterSelectionExhausted(failoverErr *service.UpstreamFailoverError) bool {
	if failoverErr == nil {
		return false
	}
	if failoverErr.IsCredentialFailure() || failoverErr.Stage == service.GatewayFailureStageRequestCompatibility {
		return false
	}
	if failoverErr.RetryableOnSameAccount || failoverErr.RequestScopedTransient {
		return true
	}
	return failoverErr.StatusCode >= http.StatusInternalServerError ||
		failoverErr.StatusCode == http.StatusTooManyRequests
}

// HandleSelectionExhausted 处理选号失败（所有候选账号都在排除列表中）时的退避重试决策。
//
// 语义：本档账号已经轮询完一遍都不可用，退避 2s 后清空排除列表再来一轮，
// 直到轮到能用的号、或者撞上轮数/切换次数上限。调度器保证重选时仍然先高优先级档
// （filterByMinPriority 取最小优先级那一档，试完才会落到低档），所以这里不需要
// 自己管分档顺序。
//
// 返回 FailoverContinue 时，调用方应设置 SingleAccountRetry context 并 continue。
// 返回 FailoverExhausted 时，调用方应返回错误响应。
// 返回 FailoverCanceled 时，调用方应直接 return。
func (s *FailoverState) HandleSelectionExhausted(ctx context.Context) FailoverAction {
	// 客户端已断开时选号失败是 context canceled 的必然结果，
	// 不代表账号耗尽，直接按取消终止。
	if ctx.Err() != nil {
		return FailoverCanceled
	}

	if !shouldRetryAfterSelectionExhausted(s.LastFailoverErr) || s.SwitchCount > s.MaxSwitches {
		return FailoverExhausted
	}

	// 排除列表全由利润门否决贡献时，清空后会被原样恢复：退避重试拿不到
	// 任何新候选，而利润否决不推进 SwitchCount，退避条件将永远成立。
	// 这里直接判定耗尽，避免每 2s 空转一轮的活锁。
	if s.allExclusionsAreProfitVetoed() {
		logger.FromContext(ctx).Warn("gateway.failover_selection_exhausted_by_profit_veto",
			zap.Int("profit_veto_count", s.profitVetoCount),
			zap.Int("excluded_accounts", len(s.FailedAccountIDs)),
		)
		return FailoverExhausted
	}

	// 轮数上限：清空排除列表后账号可能已被本次请求临时封禁，选号会继续失败，
	// 而那条路径不推进 SwitchCount。没有这个独立上限就是 2 秒一轮的活锁。
	if s.selectionExhaustedRetries >= maxSelectionExhaustedRetries {
		logger.FromContext(ctx).Warn("gateway.failover_selection_retry_budget_exhausted",
			zap.Int("selection_exhausted_retries", s.selectionExhaustedRetries),
			zap.Int("max_selection_exhausted_retries", maxSelectionExhaustedRetries),
			zap.Int("switch_count", s.SwitchCount),
			zap.Int("upstream_status", s.LastFailoverErr.StatusCode),
		)
		return FailoverExhausted
	}
	s.selectionExhaustedRetries++

	logger.FromContext(ctx).Warn("gateway.failover_selection_exhausted_backoff",
		zap.Duration("backoff_delay", s.selectionBackoff()),
		zap.Int("selection_exhausted_retries", s.selectionExhaustedRetries),
		zap.Int("switch_count", s.SwitchCount),
		zap.Int("max_switches", s.MaxSwitches),
		zap.Int("upstream_status", s.LastFailoverErr.StatusCode),
	)
	if !sleepWithContext(ctx, s.selectionBackoff()) {
		return FailoverCanceled
	}
	s.FailedAccountIDs = make(map[int64]struct{})
	// 利润门否决与跨平台兼容性排除的账号不参与退避重试的解除：判定依据在同一请求内不变，
	// 放它们回池只会被再次否决或跳过。
	for id := range s.profitVetoedAccountIDs {
		s.FailedAccountIDs[id] = struct{}{}
	}
	for id := range s.platformExcludedAccountIDs {
		s.FailedAccountIDs[id] = struct{}{}
	}
	return FailoverContinue
}

// ExcludePlatformAccount 将属于已排除平台的账号加入 FailedAccountIDs，并在
// HandleSelectionExhausted 重置失败列表时继续保留。
func (s *FailoverState) ExcludePlatformAccount(accountID int64) {
	if s == nil || accountID <= 0 {
		return
	}
	if s.FailedAccountIDs == nil {
		s.FailedAccountIDs = make(map[int64]struct{})
	}
	s.FailedAccountIDs[accountID] = struct{}{}
	if s.platformExcludedAccountIDs == nil {
		s.platformExcludedAccountIDs = make(map[int64]struct{})
	}
	s.platformExcludedAccountIDs[accountID] = struct{}{}
}

// SelectionExhaustedRetries 返回本次请求累计的整档重选轮数（供日志/测试使用）。
func (s *FailoverState) SelectionExhaustedRetries() int { return s.selectionExhaustedRetries }

// needForceCacheBilling 判断 failover 时是否需要强制缓存计费。
// 粘性会话实际切换账号、或上游明确标记时，将 input_tokens 转为 cache_read 计费。
func needForceCacheBilling(hasBoundSession bool, failoverErr *service.UpstreamFailoverError, sameAccountRetry bool) bool {
	return (hasBoundSession && !sameAccountRetry) || (failoverErr != nil && failoverErr.ForceCacheBilling)
}

// failoverClientGone 判断下游客户端是否已断开（请求 context 已取消）。
// 客户端断开后 failover 必须静默终止：用已取消的 context 重新选号只会得到
// context.Canceled，并被误报成账号耗尽（通用 502）；上游 detach 的在途请求
// 照常完成计费，但不再为无人接收的响应启动新的上游尝试。
// 响应尚未提交时把状态码标记为 499（client closed request），供访问日志归类。
func failoverClientGone(c *gin.Context) bool {
	if c == nil || c.Request == nil || c.Request.Context().Err() == nil {
		return false
	}
	// 先停 compact 心跳（接管 ResponseWriter，建立 happens-before），与
	// handleStreamingAwareError/errorResponse 等终结路径对齐，避免心跳
	// goroutine 与下面的状态标记并发触碰同一 writer。心跳已提交 200 时
	// 状态码已固化，不再标 499。
	if service.StopOpenAICompactSSEKeepaliveCommitted(c) {
		return true
	}
	if !c.Writer.Written() {
		c.Status(statusClientClosedRequest)
	}
	return true
}

// sleepWithContext 等待指定时长，返回 false 表示 context 已取消。
func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
