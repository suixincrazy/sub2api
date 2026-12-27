package service

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestCompositeAccountModelRouteRebindsFormerOwner(t *testing.T) {
	for _, mode := range []struct {
		name     string
		advanced bool
		weighted bool
	}{
		{name: "advanced", advanced: true},
		{name: "weighted", advanced: true, weighted: true},
		{name: "legacy"},
	} {
		for _, loadBatch := range []bool{false, true} {
			for _, profitGate := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/load_batch=%t/profit_gate=%t", mode.name, loadBatch, profitGate), func(t *testing.T) {
					resetOpenAIAdvancedSchedulerSettingCacheForTest()
					groupID := int64(1010720)
					rate := 0.3
					owner := Account{
						ID: 371051, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
						Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 10,
						GroupIDs: []int64{groupID}, RateMultiplier: &rate,
						Credentials: map[string]any{"model_mapping": map[string]any{"team-alias": "gpt-5.1"}},
					}
					formerOwner := Account{
						ID: 371052, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
						Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 0,
						GroupIDs: []int64{groupID}, RateMultiplier: &rate,
					}
					const sessionHash = "former-alias-owner"
					const cacheKey = "openai:" + sessionHash
					cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{cacheKey: formerOwner.ID}}
					cfg := &config.Config{}
					cfg.Gateway.Scheduling.LoadBatchEnabled = loadBatch
					svc := &OpenAIGatewayService{
						accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{owner, formerOwner}},
						cache:              cache,
						cfg:                cfg,
						rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService(strconv.FormatBool(mode.advanced), strconv.FormatBool(mode.weighted)),
						concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
					}
					ctx := WithCompositeRouteDecision(context.Background(), CompositeRouteDecision{
						Matched: true, Source: CompositeRouteSourceAccount, GroupID: groupID,
						PublicModel: "team-alias", TargetPlatform: PlatformOpenAI, UpstreamModel: "team-alias",
						RequiredClaimStrength: CompositeClaimExplicit,
					})
					if profitGate {
						ctx = context.WithValue(ctx, openAIProfitControlGateCtxKey{}, &openAIProfitControlGate{
							groupID: groupID, platform: PlatformOpenAI, threshold: 0.5,
						})
					}
					selection, _, err := svc.SelectAccountWithScheduler(
						ctx, &groupID, "", sessionHash, "team-alias", nil, OpenAIUpstreamTransportAny, false,
					)
					require.NoError(t, err)
					require.NotNil(t, selection)
					require.Equal(t, owner.ID, selection.Account.ID)
					if selection.ReleaseFunc != nil {
						selection.ReleaseFunc()
					}
					require.Equal(t, profitGate, selection.ProfitGateActive())
					if !profitGate {
						require.Equal(t, owner.ID, cache.sessionBindings[cacheKey], "selection must replace a deterministically invalid binding")
					}
					require.NoError(t, svc.BindStickySessionAfterProfitAdmission(
						ContextWithSelectionProfitGate(ctx, selection), &groupID, sessionHash, owner.ID,
					))
					require.Equal(t, owner.ID, cache.sessionBindings[cacheKey], "terminal admission must bind the current alias owner")
					next, decision, err := svc.SelectAccountWithScheduler(
						ctx, &groupID, "", sessionHash, "team-alias", nil, OpenAIUpstreamTransportAny, false,
					)
					require.NoError(t, err)
					require.NotNil(t, next)
					if next.ReleaseFunc != nil {
						defer next.ReleaseFunc()
					}
					require.Equal(t, owner.ID, next.Account.ID)
					require.True(t, decision.StickySessionHit, "subsequent requests must use the replacement binding")
				})
			}
		}
	}
}

func TestCompositeAccountModelRoutePreservesGuardianParentBinding(t *testing.T) {
	for _, advanced := range []string{"true", "false"} {
		t.Run("advanced="+advanced, func(t *testing.T) {
			groupID := int64(1010721)
			parentID := "66666666-6666-4666-8666-666666666666"
			parentHash := DeriveSessionHashFromSeed(parentID)
			accounts := []Account{
				{ID: 371061, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
					Schedulable: true, Concurrency: 1, GroupIDs: []int64{groupID},
					Credentials: map[string]any{"model_mapping": map[string]any{"gpt-5.1": "gpt-5.1"}}},
				{ID: 371062, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
					Schedulable: true, Concurrency: 1, GroupIDs: []int64{groupID},
					Credentials: map[string]any{"model_mapping": map[string]any{codexAutoReviewModel: "gpt-5.1"}}},
			}
			cacheKey := "openai:" + parentHash
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{cacheKey: accounts[0].ID}}
			svc := &OpenAIGatewayService{
				accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
				cache:              cache,
				cfg:                &config.Config{},
				rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService(advanced),
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
			}
			ctx := guardianAffinityTestContext(t, codexAutoReviewModel, "guardian", parentID, "")
			ctx = WithCompositeRouteDecision(ctx, CompositeRouteDecision{
				Matched: true, Source: CompositeRouteSourceAccount, GroupID: groupID,
				PublicModel: codexAutoReviewModel, TargetPlatform: PlatformOpenAI, UpstreamModel: codexAutoReviewModel,
				RequiredClaimStrength: CompositeClaimExplicit,
			})
			selection, _, err := svc.SelectAccountWithScheduler(
				ctx, &groupID, "", parentHash, codexAutoReviewModel, nil, OpenAIUpstreamTransportAny, false,
			)
			require.NoError(t, err)
			require.NotNil(t, selection)
			if selection.ReleaseFunc != nil {
				defer selection.ReleaseFunc()
			}
			require.Equal(t, accounts[1].ID, selection.Account.ID)
			require.NoError(t, svc.BindStickySessionAfterProfitAdmission(ctx, &groupID, parentHash, selection.Account.ID))
			require.Equal(t, accounts[0].ID, cache.sessionBindings[cacheKey])
			require.Zero(t, cache.deletedSessions[cacheKey], "a child alias must not invalidate its parent's binding")
		})
	}
}

func TestBindStickySessionAfterProfitAdmissionPreservesFailoverAndRebindsDeterministicStale(t *testing.T) {
	groupID := int64(1010722)
	const sessionHash = "waitplan-and-stale-check"
	const primaryID = int64(371071)
	const fallbackID = int64(371072)

	t.Run("gateway_waitplan_failover_preserved_without_gate", func(t *testing.T) {
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{sessionHash: primaryID}}
		svc := &GatewayService{cache: cache}
		selCtx := preserveStickyBinding(context.Background(), primaryID)
		sel := attachSelectionProfitGate(selCtx, &AccountSelectionResult{Account: &Account{ID: fallbackID}})
		admissionCtx := ContextWithSelectionProfitGate(context.Background(), sel)
		require.NoError(t, svc.BindStickySessionAfterProfitAdmission(admissionCtx, &groupID, sessionHash, fallbackID))
		require.Equal(t, primaryID, cache.sessionBindings[sessionHash], "WaitPlan failover must not overwrite protected primary binding")
	})

	t.Run("gateway_profit_gate_rebinds_deterministic_stale", func(t *testing.T) {
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{sessionHash: primaryID}}
		svc := &GatewayService{cache: cache}
		gateCtx := context.WithValue(context.Background(), openAIProfitControlGateCtxKey{}, &openAIProfitControlGate{
			groupID: groupID, platform: PlatformAnthropic, threshold: 0.5,
		})
		sel := attachSelectionProfitGate(markStickyBindingStale(gateCtx, primaryID), &AccountSelectionResult{Account: &Account{ID: fallbackID}})
		admissionCtx := ContextWithSelectionProfitGate(context.Background(), sel)
		require.NoError(t, svc.BindStickySessionAfterProfitAdmission(admissionCtx, &groupID, sessionHash, fallbackID))
		require.Equal(t, fallbackID, cache.sessionBindings[sessionHash], "profit-gated admission must rebind deterministically stale primary")
	})

	t.Run("openai_waitplan_failover_preserved_and_profit_gate_rebinds_stale", func(t *testing.T) {
		const cacheKey = "openai:" + sessionHash
		cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{cacheKey: primaryID}}
		svc := &OpenAIGatewayService{cache: cache}

		failoverSel := attachSelectionProfitGate(preserveStickyBinding(context.Background(), primaryID), &AccountSelectionResult{Account: &Account{ID: fallbackID}})
		require.NoError(t, svc.BindStickySessionAfterProfitAdmission(
			ContextWithSelectionProfitGate(context.Background(), failoverSel), &groupID, sessionHash, fallbackID,
		))
		require.Equal(t, primaryID, cache.sessionBindings[cacheKey])

		gateCtx := context.WithValue(context.Background(), openAIProfitControlGateCtxKey{}, &openAIProfitControlGate{
			groupID: groupID, platform: PlatformOpenAI, threshold: 0.5,
		})
		staleSel := attachSelectionProfitGate(markStickyBindingStale(gateCtx, primaryID), &AccountSelectionResult{Account: &Account{ID: fallbackID}})
		require.NoError(t, svc.BindStickySessionAfterProfitAdmission(
			ContextWithSelectionProfitGate(context.Background(), staleSel), &groupID, sessionHash, fallbackID,
		))
		require.Equal(t, fallbackID, cache.sessionBindings[cacheKey])
	})
}

func TestOpenAILegacyStickyPlatformMismatchRebindsAndTransientPreserves(t *testing.T) {
	for _, loadBatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("platform_mismatch/load_batch=%t", loadBatch), func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			groupID := int64(1010723)
			grokAcct := Account{
				ID: 371081, Platform: PlatformGrok, Type: AccountTypeAPIKey,
				Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 1,
				GroupIDs: []int64{groupID},
			}
			openaiAcct := Account{
				ID: 371082, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 10,
				GroupIDs: []int64{groupID},
			}
			const sessionHash = "legacy-platform-mismatch"
			const cacheKey = "openai:" + sessionHash
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{cacheKey: grokAcct.ID}}
			cfg := &config.Config{}
			cfg.Gateway.Scheduling.LoadBatchEnabled = loadBatch
			svc := &OpenAIGatewayService{
				accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{grokAcct, openaiAcct}},
				cache:              cache,
				cfg:                cfg,
				rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService("false", "false"),
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
			}
			sel, _, err := svc.SelectAccountWithScheduler(
				context.Background(), &groupID, "", sessionHash, "gpt-5.1", nil, OpenAIUpstreamTransportAny, false,
			)
			require.NoError(t, err)
			require.NotNil(t, sel)
			if sel.ReleaseFunc != nil {
				sel.ReleaseFunc()
			}
			require.Equal(t, openaiAcct.ID, sel.Account.ID)
			require.Equal(t, openaiAcct.ID, cache.sessionBindings[cacheKey], "deterministic platform_mismatch must clear and rebind")
		})

		t.Run(fmt.Sprintf("transient_runtime_block/load_batch=%t", loadBatch), func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			groupID := int64(1010724)
			primary := Account{
				ID: 371083, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 1,
				GroupIDs: []int64{groupID},
			}
			secondary := Account{
				ID: 371084, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 10,
				GroupIDs: []int64{groupID},
			}
			const sessionHash = "legacy-transient-runtime-block"
			const cacheKey = "openai:" + sessionHash
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{cacheKey: primary.ID}}
			cfg := &config.Config{}
			cfg.Gateway.Scheduling.LoadBatchEnabled = loadBatch
			svc := &OpenAIGatewayService{
				accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{primary, secondary}},
				cache:              cache,
				cfg:                cfg,
				rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService("false", "false"),
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
			}
			now := time.Now()
			for i := 0; i < 8 && !svc.isOpenAIAccountRequestRuntimeBlocked(&primary, "gpt-5.1"); i++ {
				svc.recordOpenAIAccountModelTransientFailure(&primary, "gpt-5.1", now)
			}
			require.True(t, svc.isOpenAIAccountRequestRuntimeBlocked(&primary, "gpt-5.1"))
			sel, _, err := svc.SelectAccountWithScheduler(
				context.Background(), &groupID, "", sessionHash, "gpt-5.1", nil, OpenAIUpstreamTransportAny, false,
			)
			require.NoError(t, err)
			require.NotNil(t, sel)
			if sel.ReleaseFunc != nil {
				sel.ReleaseFunc()
			}
			require.Equal(t, secondary.ID, sel.Account.ID)
			require.Equal(t, primary.ID, cache.sessionBindings[cacheKey], "transient runtime block must preserve primary sticky binding")
			require.Zero(t, cache.deletedSessions[cacheKey])
		})
	}
}

func TestOpenAIStickyWeightedRebindsDeterministicModelNotSupported(t *testing.T) {
	for _, profitGate := range []bool{false, true} {
		t.Run(fmt.Sprintf("profit_gate=%t", profitGate), func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			groupID := int64(1010725)
			rate := 0.3
			unsupported := Account{
				ID: 371091, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 1,
				GroupIDs: []int64{groupID}, RateMultiplier: &rate,
				Credentials: map[string]any{"model_mapping": map[string]any{"only-other-model": "gpt-5.1"}},
			}
			supported := Account{
				ID: 371092, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 10,
				GroupIDs: []int64{groupID}, RateMultiplier: &rate,
				Credentials: map[string]any{"model_mapping": map[string]any{"target-model": "gpt-5.1"}},
			}
			const sessionHash = "weighted-model-not-supported"
			const cacheKey = "openai:" + sessionHash
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{cacheKey: unsupported.ID}}
			svc := &OpenAIGatewayService{
				accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{unsupported, supported}},
				cache:              cache,
				cfg:                &config.Config{},
				rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService("true", "true"),
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
			}
			ctx := context.Background()
			if profitGate {
				ctx = context.WithValue(ctx, openAIProfitControlGateCtxKey{}, &openAIProfitControlGate{
					groupID: groupID, platform: PlatformOpenAI, threshold: 0.5,
				})
			}
			sel, _, err := svc.SelectAccountWithScheduler(
				ctx, &groupID, "", sessionHash, "target-model", nil, OpenAIUpstreamTransportAny, false,
			)
			require.NoError(t, err)
			require.NotNil(t, sel)
			if sel.ReleaseFunc != nil {
				sel.ReleaseFunc()
			}
			require.Equal(t, supported.ID, sel.Account.ID)
			require.False(t, sel.PreserveStickyBinding(), "disjoint aliases must allow post-admission binding")
			require.NoError(t, svc.BindStickySessionAfterProfitAdmission(
				ContextWithSelectionProfitGate(ctx, sel), &groupID, sessionHash, supported.ID,
			))
			require.Equal(t, supported.ID, cache.sessionBindings[cacheKey], "StickyWeighted must rebind when sticky account deterministically rejects model")
		})
	}
}

func TestStickyPreemptionSkipsChannelRestrictedAndOverloadBlocked(t *testing.T) {
	t.Run("gateway_skips_channel_restricted", func(t *testing.T) {
		svc := &GatewayService{}
		accounts := []Account{
			{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Priority: 1},
			{ID: 2, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Priority: 10},
		}
		candidates := svc.gatewayStickyPreemptionCandidates(
			context.Background(), accounts, 2, nil, PlatformAnthropic, false, "claude-opus-4-6",
			func(a *Account) bool { return a != nil && a.ID == 1 },
		)
		require.Empty(t, candidates)
	})

	t.Run("openai_skips_overload_blocked", func(t *testing.T) {
		groupID := int64(1010726)
		svc := &OpenAIGatewayService{}
		primary := Account{
			ID: 371095, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
			Status: StatusActive, Schedulable: true, Priority: 1, GroupIDs: []int64{groupID},
		}
		bound := Account{
			ID: 371096, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
			Status: StatusActive, Schedulable: true, Priority: 10, GroupIDs: []int64{groupID},
		}
		for i := 0; i < openAIOverloadThreshold; i++ {
			svc.ObserveOpenAIAccountOverloadResult(&groupID, &primary, "gpt-5.1", false, ErrOpenAIUpstreamOverloaded)
		}
		require.True(t, svc.isOpenAIOverloadBlocked(&groupID, &primary, "gpt-5.1"))
		candidates := svc.openaiStickyPreemptionCandidates(
			context.Background(), []Account{primary, bound}, bound.ID,
			nil, &groupID, PlatformOpenAI, "gpt-5.1", false, "", false,
		)
		require.Empty(t, candidates)
	})
}
