//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGatewayProxyTransportCircuit_ThresholdsCollapseTTLAndSuccessReset(t *testing.T) {
	circuit := newGatewayProxyTransportCircuit(gatewayProxyTransportCircuitSettings{
		failureThreshold: 3,
		failureWindow:    time.Minute,
		quarantineTTL:    2 * time.Minute,
		collapseInterval: 2 * time.Second,
		maxEntries:       16,
	})
	base := time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)

	// First failure does not quarantine.
	tripped, _ := circuit.recordFailure(1170, base)
	require.False(t, tripped)
	require.False(t, circuit.isBlocked(1170, base))

	// Burst within collapseInterval collapses into the first failure.
	tripped, _ = circuit.recordFailure(1170, base.Add(time.Second))
	require.False(t, tripped)
	require.False(t, circuit.isBlocked(1170, base.Add(time.Second)))

	// Second distinct failure still below threshold.
	tripped, _ = circuit.recordFailure(1170, base.Add(3*time.Second))
	require.False(t, tripped)
	require.False(t, circuit.isBlocked(1170, base.Add(3*time.Second)))

	// Third distinct failure trips quarantine.
	tripped, until := circuit.recordFailure(1170, base.Add(6*time.Second))
	require.True(t, tripped)
	require.Equal(t, base.Add(6*time.Second+2*time.Minute), until)
	require.True(t, circuit.isBlocked(1170, base.Add(10*time.Second)))
	require.Equal(t, 1, circuit.activeBlockCount(base.Add(10*time.Second)))

	// Expires after TTL.
	require.False(t, circuit.isBlocked(1170, until))
	require.Equal(t, 0, circuit.activeBlockCount(until))

	// Success immediately clears an active quarantine.
	_, _ = circuit.recordFailure(1170, until.Add(1*time.Second))
	_, _ = circuit.recordFailure(1170, until.Add(4*time.Second))
	tripped, _ = circuit.recordFailure(1170, until.Add(7*time.Second))
	require.True(t, tripped)
	require.True(t, circuit.isBlocked(1170, until.Add(8*time.Second)))
	require.True(t, circuit.recordSuccess(1170))
	require.False(t, circuit.isBlocked(1170, until.Add(8*time.Second)))
}

func TestGatewayProxyTransportCircuit_SkipsDirectAccountsAndPreemption(t *testing.T) {
	proxyDead := int64(1170)
	proxyHealthy := int64(5)
	oldUsed := time.Now().Add(-30 * time.Minute)
	recentUsed := time.Now().Add(-2 * time.Second)

	accDead := Account{
		ID:          8,
		Name:        "anyrouter-anthropic",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    1,
		ProxyID:     &proxyDead,
		LastUsedAt:  &oldUsed,
	}
	accHealthy := Account{
		ID:          14,
		Name:        "anyrouter-anthropic 2",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    1,
		ProxyID:     &proxyHealthy,
		LastUsedAt:  &recentUsed,
	}
	accDirect := Account{
		ID:          99,
		Name:        "direct-account",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Priority:    1,
	}

	repo := &transportTempUnschedRepoStub{}
	s := &GatewayService{
		accountRepo: repo,
		proxyTransportCircuit: newGatewayProxyTransportCircuit(gatewayProxyTransportCircuitSettings{
			failureThreshold: 2,
			failureWindow:    time.Minute,
			quarantineTTL:    2 * time.Minute,
			collapseInterval: 0,
			maxEntries:       16,
		}),
	}
	// Mark sync.Once done so getProxyTransportCircuit uses our custom test circuit.
	s.proxyTransportCircuitOnce.Do(func() {})

	ctx := context.Background()
	c := newTransportErrorTestGin(t)
	socksErr := errors.New(`Post "https://anyrouter.top/v1/messages?beta=true": socks connect tcp 127.0.0.1:41845->anyrouter.top:443: unknown error general SOCKS server failure`)

	// Direct account transport failures never quarantine.
	_ = s.handleUpstreamTransportError(ctx, c, &accDirect, socksErr, OpsUpstreamErrorEvent{}, testTransportFailoverSpec)
	_ = s.handleUpstreamTransportError(ctx, c, &accDirect, socksErr, OpsUpstreamErrorEvent{}, testTransportFailoverSpec)
	require.False(t, s.isProxyTransportQuarantined(ctx, &accDirect))

	// 1st failure on proxy 1170 does not quarantine yet.
	_ = s.handleUpstreamTransportError(ctx, c, &accDead, socksErr, OpsUpstreamErrorEvent{}, testTransportFailoverSpec)
	require.False(t, s.isProxyTransportQuarantined(ctx, &accDead))

	// 2nd failure trips proxy 1170 quarantine without touching DB SetTempUnschedulable.
	_ = s.handleUpstreamTransportError(ctx, c, &accDead, socksErr, OpsUpstreamErrorEvent{}, testTransportFailoverSpec)
	require.Equal(t, 0, repo.calls, "proxy circuit must stay in-process and never call SetTempUnschedulable")
	require.True(t, s.isProxyTransportQuarantined(ctx, &accDead))
	require.False(t, s.isProxyTransportQuarantined(ctx, &accHealthy))
	require.False(t, s.isProxyTransportQuarantined(withGatewayProxyTransportQuarantineBypass(ctx), &accDead))

	// Sticky preemption skips quarantined account 8 so healthy account 14 is not preempted into a 502 loop.
	candidates := s.gatewayStickyPreemptionCandidates(
		ctx,
		[]Account{accDead, accHealthy},
		accHealthy.ID,
		nil,
		PlatformAnthropic,
		false,
		"",
		nil,
	)
	require.Empty(t, candidates, "quarantined proxy account must not appear as a sticky preemption candidate")

	// After proxy success, quarantine clears immediately and account 8 becomes eligible again.
	s.clearProxyTransportFailure(&accDead)
	require.False(t, s.isProxyTransportQuarantined(ctx, &accDead))
	candidates = s.gatewayStickyPreemptionCandidates(
		ctx,
		[]Account{accDead, accHealthy},
		accHealthy.ID,
		nil,
		PlatformAnthropic,
		false,
		"",
		nil,
	)
	require.Len(t, candidates, 1)
	require.Equal(t, accDead.ID, candidates[0].ID)
}
