//go:build unit

package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type countingPlanRepo struct {
	ScheduledTestPlanRepository
	getPlan   atomic.Int64
	onGetPlan func()
}

func (r *countingPlanRepo) GetByID(context.Context, int64) (*ScheduledTestPlan, error) {
	r.getPlan.Add(1)
	if r.onGetPlan != nil {
		r.onGetPlan()
	}
	return nil, nil
}

func TestScheduledTestRunner_SkipsWhilePeerRuns(t *testing.T) {
	ctx := context.Background()
	cache := &fakeLeaderLockCache{}
	repo := &countingPlanRepo{}
	runner := NewScheduledTestRunnerService(repo, nil, nil, nil, nil)
	runner.SetLeaderLock(cache, nil)
	t.Cleanup(runner.cancel)

	ok, err := cache.TryAcquireLeaderLock(ctx, scheduledTestRunnerLeaderLockKey+"1", "peer", time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	runner.runOnePlan(ctx, &ScheduledTestPlan{ID: 1})
	require.Zero(t, repo.getPlan.Load(), "a peer holds the lock: the locked plan must not be probed")

	require.NoError(t, cache.ReleaseLeaderLock(ctx, scheduledTestRunnerLeaderLockKey+"1", "peer"))
	repo.onGetPlan = func() {
		require.Equal(t, runner.instanceID, cache.heldBy(scheduledTestRunnerLeaderLockKey+"1"))
	}
	runner.runOnePlan(ctx, &ScheduledTestPlan{ID: 1})
	require.EqualValues(t, 1, repo.getPlan.Load())
	require.Empty(t, cache.heldBy(scheduledTestRunnerLeaderLockKey+"1"))
}

func TestScheduledTestRunner_NoLockRunsUngated(t *testing.T) {
	ctx := context.Background()
	repo := &countingPlanRepo{}
	runner := NewScheduledTestRunnerService(repo, nil, nil, nil, nil)
	t.Cleanup(runner.cancel)
	runner.runOnePlan(ctx, &ScheduledTestPlan{ID: 1})
	require.EqualValues(t, 1, repo.getPlan.Load())
}
