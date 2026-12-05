//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

func TestCompositeMessagesSchedulingAcrossAnthropicAndGemini(t *testing.T) {
	for _, loadAware := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "load_aware"}[loadAware], func(t *testing.T) {
			group := &Group{ID: 6, Platform: PlatformComposite, Status: StatusActive, Hydrated: true}
			model := "claude-opus-5-5"
			accounts := []Account{
				{ID: 11, Platform: PlatformAnthropic, Priority: 0},
				{ID: 19, Platform: PlatformGemini, Priority: 1},
				{ID: 20, Platform: PlatformGemini, Priority: 1},
			}
			byID := make(map[int64]*Account)
			for i := range accounts {
				a := &accounts[i]
				a.Type, a.Status, a.Schedulable, a.Concurrency = AccountTypeAPIKey, StatusActive, true, 10
				a.Credentials = map[string]any{"model_mapping": map[string]any{model: "upstream"}}
				a.AccountGroups = []AccountGroup{{AccountID: a.ID, GroupID: group.ID}}
				byID[a.ID] = a
			}
			ownershipRepo := &compositeOwnershipAccountRepo{accounts: accounts}
			resolver := NewCompositeRouteResolver(nil)
			resolver.SetModelOwnershipResolver((&GatewayService{accountRepo: ownershipRepo}).resolveCompositeModelOwnership)
			decision, err := resolver.Resolve(context.Background(), group.ID, model, CompositeRouteEndpointMessages)
			require.NoError(t, err)
			require.True(t, decision.Matched, "compatible Messages accounts must share the scheduler")
			ctx := context.WithValue(WithCompositeRouteDecision(context.Background(), decision), ctxkey.Group, group)
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Gateway.Scheduling.LoadBatchEnabled = loadAware
			cfg.Gateway.Scheduling.StickyPriorityReclaimEnabled = true
			svc := &GatewayService{
				accountRepo: &mockAccountRepoForPlatform{accounts: accounts, accountsByID: byID},
				cache:       &mockGatewayCacheForPlatform{}, cfg: cfg,
				concurrencyService: NewConcurrencyService(stubConcurrencyCache{}),
			}
			selectID := func(excluded map[int64]struct{}) int64 {
				t.Helper()
				selection, err := svc.SelectAccountWithLoadAwareness(ctx, &group.ID, "", model, excluded, "", 0)
				require.NoError(t, err)
				if selection.ReleaseFunc != nil {
					selection.ReleaseFunc()
				}
				return selection.Account.ID
			}
			require.Equal(t, int64(11), selectID(nil))
			require.Contains(t, []int64{19, 20}, selectID(map[int64]struct{}{11: {}}))
			require.Equal(t, int64(20), selectID(map[int64]struct{}{11: {}, 19: {}}))
			accounts[0].Priority = 1
			for _, want := range []int64{11, 19, 20} {
				for i := range accounts {
					timestamp := time.Now()
					if accounts[i].ID == want {
						timestamp = timestamp.Add(-time.Hour)
					}
					accounts[i].LastUsedAt = &timestamp
				}
				require.Equal(t, want, selectID(nil), "equal-priority accounts must all participate in LRU")
			}
			if loadAware {
				accounts[0].Priority = 0
				svc.cache = &mockGatewayCacheForPlatform{sessionBindings: map[string]int64{"existing": 19}}
				selection, err := svc.SelectAccountWithLoadAwareness(ctx, &group.ID, "existing", model, nil, "", 0)
				require.NoError(t, err)
				require.Equal(t, int64(11), selection.Account.ID, "a recovered primary must preempt a Gemini binding")
				selection.ReleaseFunc()
				accounts[0].Priority = 1
				old, recent := time.Now().Add(-time.Hour), time.Now()
				accounts[0].LastUsedAt, accounts[1].LastUsedAt, accounts[2].LastUsedAt = &old, &recent, &recent
				svc.cache = &mockGatewayCacheForPlatform{sessionBindings: map[string]int64{"existing": 19}}
				cfg.Gateway.Scheduling.StickySamePriorityRotateInterval = 5 * time.Minute
				selection, err = svc.SelectAccountWithLoadAwareness(ctx, &group.ID, "existing", model, nil, "", 0)
				require.NoError(t, err)
				require.Equal(t, int64(11), selection.Account.ID, "existing same-priority rotation must include Anthropic accounts")
				selection.ReleaseFunc()
			}
		})
	}
}

type compositeMessagesSnapshot struct {
	*snapshotHydrationCache
	buckets []SchedulerBucket
}

func (c *compositeMessagesSnapshot) GetSnapshot(ctx context.Context, bucket SchedulerBucket) ([]*Account, bool, error) {
	c.buckets = append(c.buckets, bucket)
	var result []*Account
	for _, a := range c.accounts {
		if a.Platform == bucket.Platform {
			result = append(result, a)
		}
	}
	return result, true, nil
}

func TestCompositeMessagesSchedulerUsesSeparateSnapshotsAndExactClaims(t *testing.T) {
	group := &Group{ID: 6, Platform: PlatformComposite, Hydrated: true, Status: StatusActive}
	ctx := context.WithValue(WithCompositeRouteDecision(context.Background(), CompositeRouteDecision{
		Matched: true, GroupID: group.ID, Source: CompositeRouteSourceMessages,
		TargetPlatform: PlatformAnthropic, PublicModel: "alias", UpstreamModel: "alias",
	}), ctxkey.Group, group)
	accounts := map[int64]*Account{}
	for i, platform := range []string{PlatformAnthropic, PlatformGemini, PlatformGemini} {
		id := int64(i + 1)
		mapping := map[string]any{"alias": "mapped"}
		if id == 3 {
			mapping = map[string]any{"*": "mapped"}
		}
		accounts[id] = &Account{ID: id, Platform: platform, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Credentials: map[string]any{"model_mapping": mapping}}
	}
	cache := &compositeMessagesSnapshot{snapshotHydrationCache: &snapshotHydrationCache{accounts: accounts}}
	svc := &GatewayService{schedulerSnapshot: NewSchedulerSnapshotService(cache, nil, nil, nil, nil)}
	listed, mixed, err := svc.listSchedulableAccounts(ctx, &group.ID, PlatformAnthropic, false)
	require.NoError(t, err)
	require.True(t, mixed)
	require.Len(t, listed, 3)
	require.Len(t, cache.buckets, 2)
	require.NotEqual(t, cache.buckets[0], cache.buckets[1])
	for _, a := range listed {
		require.Equal(t, a.ID != 3, svc.isModelSupportedByAccountWithContext(ctx, &a, "alias"))
	}
	otherGroup := int64(7)
	require.False(t, compositeMessagesSchedulingEnabled(ctx, &otherGroup))
	rebound := WithCompositeRouteDecision(ctx, CompositeRouteDecision{Matched: true, GroupID: otherGroup, Source: CompositeRouteSourceMessages, TargetPlatform: PlatformAnthropic})
	require.False(t, compositeMessagesSchedulingEnabled(rebound, &otherGroup), "fallback groups must not inherit the original mixed pool")
	forced := context.WithValue(ctx, ctxkey.ForcePlatform, PlatformAnthropic)
	require.False(t, compositeMessagesSchedulingEnabled(forced, &group.ID))
	listed, _, err = svc.listSchedulableAccounts(forced, &group.ID, PlatformAnthropic, true)
	require.NoError(t, err)
	require.Len(t, listed, 1)
}

func TestCompositeMessagesRoutingPreservesExplicitRoutesAndOtherProtocols(t *testing.T) {
	repo := &compositeOwnershipAccountRepo{accounts: []Account{
		{Platform: PlatformAnthropic, Credentials: map[string]any{"model_mapping": map[string]any{"alias": "claude"}}},
		{Platform: PlatformGemini, Credentials: map[string]any{"model_mapping": map[string]any{"alias": "gemini"}}},
	}}
	resolver := NewCompositeRouteResolver(nil)
	resolver.SetModelOwnershipResolver((&GatewayService{accountRepo: repo}).resolveCompositeModelOwnership)
	for _, endpoint := range []string{CompositeRouteEndpointResponses, CompositeRouteEndpointGemini, CompositeRouteEndpointCountTokens} {
		d, err := resolver.Resolve(context.Background(), 6, "alias", endpoint)
		require.NoError(t, err)
		require.False(t, d.Matched)
	}
	resolver.repo = compositeRouteRepoStub{routes: []CompositeModelRoute{{GroupID: 6, PublicModel: "alias", MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformGemini, Endpoint: CompositeRouteEndpointMessages, Enabled: true}}}
	d, err := resolver.Resolve(context.Background(), 6, "alias", CompositeRouteEndpointMessages)
	require.NoError(t, err)
	require.Equal(t, CompositeRouteSourceExplicit, d.Source)
	require.Equal(t, PlatformGemini, d.TargetPlatform)
}
