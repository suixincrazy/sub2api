package service

import (
	"regexp"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/logredact"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	accountTestBackgroundKey             = "account_test_background"
	accountTestAccountIDKey              = "account_test_account_id"
	accountTestModelIDKey                = "account_test_model_id"
	backgroundFailureLogThrottleInterval = 5 * time.Minute
)

type backgroundFailureLogKey struct {
	accountID int64
	modelID   string
	message   string
}

type backgroundFailureLogState struct {
	lastLoggedAt time.Time
	suppressed   int
}

var (
	backgroundFailureLogMu       sync.Mutex
	backgroundFailureLogStates   = make(map[backgroundFailureLogKey]*backgroundFailureLogState)
	backgroundFailureLogNow      = time.Now
	backgroundFailureLogInterval = backgroundFailureLogThrottleInterval

	// Strip per-request identifiers (e.g. request id, trace id, UUID, long hex/digits)
	// so repeated identical upstream errors coalesce under one throttle bucket.
	backgroundFailureDynamicIDPattern = regexp.MustCompile(`(?i)((?:request|trace)[ _-]?id\s*[:=]\s*)[A-Za-z0-9._-]+|\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b|\b(?:req|trace|resp|chatcmpl|msg)_[A-Za-z0-9_-]+\b|\b[0-9a-f]{16,}\b|\b\d{6,}\b`)
)

func normalizeBackgroundFailureSignature(message string) string {
	return backgroundFailureDynamicIDPattern.ReplaceAllString(message, "${1}#")
}

func resetBackgroundFailureLogThrottleForTest() {
	backgroundFailureLogMu.Lock()
	defer backgroundFailureLogMu.Unlock()
	backgroundFailureLogStates = make(map[backgroundFailureLogKey]*backgroundFailureLogState)
}

func shouldLogBackgroundAccountTestFailure(accountID int64, modelID, message string) (bool, int) {
	now := backgroundFailureLogNow()
	interval := backgroundFailureLogInterval
	key := backgroundFailureLogKey{
		accountID: accountID,
		modelID:   modelID,
		message:   normalizeBackgroundFailureSignature(message),
	}

	backgroundFailureLogMu.Lock()
	defer backgroundFailureLogMu.Unlock()

	if len(backgroundFailureLogStates) > 1024 {
		cutoff := now.Add(-2 * interval)
		for k, st := range backgroundFailureLogStates {
			if st.lastLoggedAt.Before(cutoff) {
				delete(backgroundFailureLogStates, k)
			}
		}
	}

	st, ok := backgroundFailureLogStates[key]
	if !ok {
		backgroundFailureLogStates[key] = &backgroundFailureLogState{lastLoggedAt: now}
		return true, 0
	}
	if now.Sub(st.lastLoggedAt) < interval {
		st.suppressed++
		return false, 0
	}
	suppressed := st.suppressed
	st.suppressed = 0
	st.lastLoggedAt = now
	return true, suppressed
}

// Bind attribution before lookup so missing accounts are identifiable too. The
// request logger retains HTTP request IDs or the caller's background correlation.
func initAccountTestLogger(c *gin.Context, accountID int64, modelID, mode string) {
	source := "http"
	if c.GetBool(accountTestBackgroundKey) {
		source = "background"
	}
	c.Set(accountTestAccountIDKey, accountID)
	c.Set(accountTestModelIDKey, modelID)
	ctx := c.Request.Context()
	l := logger.FromContext(ctx).With(
		zap.String("component", "service.account_test"),
		zap.Int64("account_id", accountID),
		zap.String("test_id", uuid.NewString()),
		zap.String("test_source", source),
		zap.String("requested_model", modelID),
		zap.String("test_mode", normalizeAccountTestMode(mode)),
	)
	c.Request = c.Request.WithContext(logger.IntoContext(ctx, l))
}

func bindAccountTestPlatform(c *gin.Context, account *Account) {
	ctx := c.Request.Context()
	l := logger.FromContext(ctx).With(
		zap.String("platform", account.Platform),
		zap.String("account_type", account.Type),
	)
	c.Request = c.Request.WithContext(logger.IntoContext(ctx, l))
}

func logAccountTestError(c *gin.Context, message string) {
	// Redact known credential fields before bounding text; truncating first can
	// cut a quoted credential in half and prevent the redactor from matching it.
	message = truncateString(logredact.RedactText(message, "api_key", "authorization"), 2048)
	if c.GetBool(accountTestBackgroundKey) {
		ok, suppressed := shouldLogBackgroundAccountTestFailure(
			c.GetInt64(accountTestAccountIDKey),
			c.GetString(accountTestModelIDKey),
			message,
		)
		if !ok {
			return
		}
		fields := []zap.Field{zap.String("error", message)}
		if suppressed > 0 {
			fields = append(fields, zap.Int("suppressed_count", suppressed))
		}
		logger.FromContext(c.Request.Context()).Warn("account_test.failed", fields...)
		return
	}
	logger.FromContext(c.Request.Context()).Warn("account_test.failed",
		zap.String("error", message),
	)
}
