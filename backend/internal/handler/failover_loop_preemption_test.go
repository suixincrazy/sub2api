package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/stretchr/testify/require"
)

func TestStickyAccountRetryAllowed_AttemptElapsedGuard(t *testing.T) {
	err503 := newTestFailoverErr(http.StatusServiceUnavailable, false, false)

	cases := []struct {
		name    string
		elapsed time.Duration
		want    bool
	}{
		{"zero elapsed allowed", 0, true},
		{"short elapsed allowed", 5 * time.Second, true},
		{"just under threshold allowed", stickySameAccountRetryMaxAttemptElapsed - time.Millisecond, true},
		{"at threshold disallowed", stickySameAccountRetryMaxAttemptElapsed, false},
		{"above threshold disallowed", 45 * time.Second, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newStickyTestState(11)
			fs.RecordAttemptElapsed(tc.elapsed)
			require.Equal(t, tc.elapsed, fs.LastAttemptElapsed)
			require.Equal(t, tc.want, fs.stickyAccountRetryAllowed(11, err503))
		})
	}
}

func TestHandleFailoverError_SlowStickyAttemptSwitchesImmediately(t *testing.T) {
	mock := &mockTempUnscheduler{}
	fs := newStickyTestState(11)
	fs.RecordAttemptElapsed(stickySameAccountRetryMaxAttemptElapsed)

	action := fs.HandleFailoverError(
		context.Background(),
		mock,
		11,
		service.PlatformAnthropic,
		0,
		newTestFailoverErr(http.StatusServiceUnavailable, false, false),
	)
	require.Equal(t, FailoverContinue, action)
	require.Zero(t, fs.stickyRetryCount, "慢耗时尝试失败后不得在粘性号上原地重试")
	require.Contains(t, fs.FailedAccountIDs, int64(11))
	require.Equal(t, 1, fs.SwitchCount)
	require.Empty(t, mock.calls)
}

func TestHandleFailoverError_RequestCompatibilityExcludesOnlyFailedAccount(t *testing.T) {
	mock := &mockTempUnscheduler{}
	fs := newStickyTestState(11)
	require.False(t, fs.RebindStickyOnSuccess)

	compatErr := &service.UpstreamFailoverError{
		StatusCode:             http.StatusBadRequest,
		RetryableOnSameAccount: true, // 即便标记可重试，兼容性失败也不应同号重试或封禁账号
		Stage:                  service.GatewayFailureStageRequestCompatibility,
		Scope:                  service.GatewayFailureScopeRequest,
		RebindStickyOnSuccess:  true,
	}

	start := time.Now()
	action := fs.HandleFailoverError(
		context.Background(),
		mock,
		11,
		service.PlatformGemini,
		3,
		compatErr,
	)
	require.Less(t, time.Since(start), 200*time.Millisecond, "兼容性失败不应执行退避休眠")
	require.Equal(t, FailoverContinue, action)
	require.True(t, fs.RebindStickyOnSuccess)
	require.Equal(t, map[int64]struct{}{11: {}}, fs.FailedAccountIDs)
	require.Equal(t, 1, fs.SwitchCount)
	require.Zero(t, fs.stickyRetryCount)
	require.Zero(t, fs.SameAccountRetryCount[11])
	require.Empty(t, mock.calls, "兼容性失败不得调用 TempUnscheduleRetryableError 惩罚账号健康")
	require.False(t, shouldRetryAfterSelectionExhausted(compatErr))
}

func TestHandleFailoverError_RequestCompatibilityRespectsMaxSwitches(t *testing.T) {
	mock := &mockTempUnscheduler{}
	fs := NewFailoverState(0, true)
	compatErr := &service.UpstreamFailoverError{
		StatusCode:            http.StatusBadRequest,
		Stage:                 service.GatewayFailureStageRequestCompatibility,
		RebindStickyOnSuccess: true,
	}

	action := fs.HandleFailoverError(
		context.Background(),
		mock,
		11,
		service.PlatformGemini,
		0,
		compatErr,
	)
	require.Equal(t, FailoverExhausted, action)
	require.True(t, fs.RebindStickyOnSuccess)
	require.Contains(t, fs.FailedAccountIDs, int64(11))
	require.Empty(t, mock.calls)
}

func TestHandleFailoverError_SensitiveWords500SkipsStickyRetryAndKeepsPlatform(t *testing.T) {
	mock := &mockTempUnscheduler{}
	fs := newStickyTestState(19)
	compat500 := &service.UpstreamFailoverError{
		StatusCode:            http.StatusInternalServerError,
		Stage:                 service.GatewayFailureStageRequestCompatibility,
		RebindStickyOnSuccess: true,
	}

	action := fs.HandleFailoverError(
		context.Background(),
		mock,
		19,
		service.PlatformGemini,
		3,
		compat500,
	)
	require.Equal(t, FailoverContinue, action)
	require.Zero(t, fs.stickyRetryCount, "sensitive words 500 must skip sticky same-account retry")
	require.Zero(t, fs.SameAccountRetryCount[19])
	require.True(t, fs.RebindStickyOnSuccess)
	require.Contains(t, fs.FailedAccountIDs, int64(19))
	require.Equal(t, 1, fs.SwitchCount)
	require.Empty(t, mock.calls)
}

func TestHandleSelectionExhausted_StreamTimeoutDoesNotLoopPool(t *testing.T) {
	for _, reason := range []string{
		"stream_first_content_timeout",
		"stream_data_interval_timeout",
		"gemini_stream_first_content_timeout",
	} {
		t.Run(reason, func(t *testing.T) {
			fs := NewFailoverState(10, false)
			fs.LastFailoverErr = &service.UpstreamFailoverError{
				StatusCode:            http.StatusGatewayTimeout,
				Stage:                 service.GatewayFailureStageInference,
				Reason:                service.GatewayFailureReason(reason),
				RebindStickyOnSuccess: true,
			}
			fs.FailedAccountIDs[8] = struct{}{}
			fs.SwitchCount = 1

			action := fs.HandleSelectionExhausted(context.Background())
			require.Equal(t, FailoverExhausted, action, "stream timeout must not repeatedly retry the same stalled pool")
		})
	}
}
