package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

const (
	defaultGatewayProxyTransportFailureThreshold  = 3
	defaultGatewayProxyTransportFailureWindow     = time.Minute
	defaultGatewayProxyTransportQuarantineTTL     = 2 * time.Minute
	defaultGatewayProxyTransportFailureCollapse   = 2 * time.Second
	defaultGatewayProxyTransportCircuitMaxEntries = 4096
	gatewayProxyTransportFailOpenLogInterval      = 5 * time.Second
)

type gatewayProxyTransportCircuitSettings struct {
	failureThreshold int
	failureWindow    time.Duration
	quarantineTTL    time.Duration
	collapseInterval time.Duration
	maxEntries       int
}

type gatewayProxyTransportCircuitEntry struct {
	failureCount  int
	windowStart   time.Time
	lastFailureAt time.Time
	blockedUntil  time.Time
	lastTouched   time.Time
}

// gatewayProxyTransportCircuit is an ephemeral, in-process, fail-open circuit
// keyed by managed proxyID. When a local sing-box/xray or upstream proxy dies
// (e.g. hysteria2 auth 404 -> SOCKS5 general failure), consecutive dial errors
// quarantine that proxyID for a short TTL so scheduling and sticky preemption
// stop thrashing every turn without mutating DB account health state.
type gatewayProxyTransportCircuit struct {
	mu       sync.Mutex
	settings gatewayProxyTransportCircuitSettings
	entries  map[int64]gatewayProxyTransportCircuitEntry
}

func newGatewayProxyTransportCircuit(settings gatewayProxyTransportCircuitSettings) *gatewayProxyTransportCircuit {
	if settings.failureThreshold <= 0 {
		settings.failureThreshold = defaultGatewayProxyTransportFailureThreshold
	}
	if settings.failureWindow <= 0 {
		settings.failureWindow = defaultGatewayProxyTransportFailureWindow
	}
	if settings.quarantineTTL <= 0 {
		settings.quarantineTTL = defaultGatewayProxyTransportQuarantineTTL
	}
	if settings.collapseInterval < 0 {
		settings.collapseInterval = 0
	}
	if settings.maxEntries <= 0 {
		settings.maxEntries = defaultGatewayProxyTransportCircuitMaxEntries
	}
	return &gatewayProxyTransportCircuit{
		settings: settings,
		entries:  make(map[int64]gatewayProxyTransportCircuitEntry),
	}
}

func (s *GatewayService) getProxyTransportCircuit() *gatewayProxyTransportCircuit {
	if s == nil {
		return nil
	}
	s.proxyTransportCircuitOnce.Do(func() {
		if s.proxyTransportCircuit == nil {
			s.proxyTransportCircuit = newGatewayProxyTransportCircuit(gatewayProxyTransportCircuitSettings{
				failureThreshold: defaultGatewayProxyTransportFailureThreshold,
				failureWindow:    defaultGatewayProxyTransportFailureWindow,
				quarantineTTL:    defaultGatewayProxyTransportQuarantineTTL,
				collapseInterval: defaultGatewayProxyTransportFailureCollapse,
				maxEntries:       defaultGatewayProxyTransportCircuitMaxEntries,
			})
		}
	})
	return s.proxyTransportCircuit
}

func (c *gatewayProxyTransportCircuit) recordFailure(proxyID int64, now time.Time) (bool, time.Time) {
	if c == nil || proxyID <= 0 {
		return false, time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, exists := c.entries[proxyID]
	if exists && now.Before(entry.blockedUntil) {
		entry.lastTouched = now
		c.entries[proxyID] = entry
		return false, entry.blockedUntil
	}
	if !exists {
		c.ensureCapacityLocked(now)
	}
	if entry.windowStart.IsZero() || now.Before(entry.windowStart) || now.Sub(entry.windowStart) > c.settings.failureWindow {
		entry.failureCount = 0
		entry.windowStart = now
		entry.blockedUntil = time.Time{}
	}
	if c.settings.collapseInterval > 0 && !entry.lastFailureAt.IsZero() &&
		now.Sub(entry.lastFailureAt) >= 0 && now.Sub(entry.lastFailureAt) < c.settings.collapseInterval {
		entry.lastTouched = now
		c.entries[proxyID] = entry
		return false, time.Time{}
	}
	entry.failureCount++
	entry.lastFailureAt = now
	entry.lastTouched = now
	tripped := entry.failureCount >= c.settings.failureThreshold
	if tripped {
		entry.blockedUntil = now.Add(c.settings.quarantineTTL)
	}
	c.entries[proxyID] = entry
	return tripped, entry.blockedUntil
}

func (c *gatewayProxyTransportCircuit) recordSuccess(proxyID int64) bool {
	if c == nil || proxyID <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[proxyID]; !ok {
		return false
	}
	delete(c.entries, proxyID)
	return true
}

func (c *gatewayProxyTransportCircuit) isBlocked(proxyID int64, now time.Time) bool {
	if c == nil || proxyID <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[proxyID]
	if !ok || entry.blockedUntil.IsZero() {
		return false
	}
	if !now.Before(entry.blockedUntil) {
		delete(c.entries, proxyID)
		return false
	}
	return true
}

func (c *gatewayProxyTransportCircuit) activeBlockCount(now time.Time) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, entry := range c.entries {
		if !entry.blockedUntil.IsZero() && now.Before(entry.blockedUntil) {
			count++
		}
	}
	return count
}

func (c *gatewayProxyTransportCircuit) ensureCapacityLocked(now time.Time) {
	if len(c.entries) < c.settings.maxEntries {
		return
	}
	for key, entry := range c.entries {
		staleObservation := entry.blockedUntil.IsZero() && now.Sub(entry.lastTouched) > c.settings.failureWindow
		expiredQuarantine := !entry.blockedUntil.IsZero() && !now.Before(entry.blockedUntil)
		if staleObservation || expiredQuarantine {
			delete(c.entries, key)
		}
	}
	if len(c.entries) < c.settings.maxEntries {
		return
	}
	var oldestKey int64
	var oldest time.Time
	found := false
	for key, entry := range c.entries {
		if !found || entry.lastTouched.Before(oldest) {
			oldestKey = key
			oldest = entry.lastTouched
			found = true
		}
	}
	if found {
		delete(c.entries, oldestKey)
	}
}

func gatewayProxyTransportCircuitIDForAccount(account *Account) (int64, bool) {
	if account == nil || account.ProxyID == nil || *account.ProxyID <= 0 {
		return 0, false
	}
	return *account.ProxyID, true
}

func (s *GatewayService) recordProxyTransportFailure(account *Account, transportErr error) {
	proxyID, ok := gatewayProxyTransportCircuitIDForAccount(account)
	if !ok || transportErr == nil || errors.Is(transportErr, context.Canceled) {
		return
	}
	circuit := s.getProxyTransportCircuit()
	tripped, until := circuit.recordFailure(proxyID, time.Now())
	if !tripped {
		return
	}
	logger.L().With(zap.String("component", "service.gateway")).Warn(
		"gateway.proxy_quarantined_transport_error",
		zap.Int64("proxy_id", proxyID),
		zap.Int64("account_id", account.ID),
		zap.String("account_name", account.Name),
		zap.Time("until", until),
		zap.String("error", sanitizeUpstreamErrorMessage(transportErr.Error())),
	)
}

func (s *GatewayService) clearProxyTransportFailure(account *Account) {
	proxyID, ok := gatewayProxyTransportCircuitIDForAccount(account)
	if !ok || s == nil {
		return
	}
	if circuit := s.getProxyTransportCircuit(); circuit != nil {
		circuit.recordSuccess(proxyID)
	}
}

type gatewayProxyTransportQuarantineBypassKey struct{}

func withGatewayProxyTransportQuarantineBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, gatewayProxyTransportQuarantineBypassKey{}, true)
}

func gatewayProxyTransportQuarantineBypassed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	bypassed, _ := ctx.Value(gatewayProxyTransportQuarantineBypassKey{}).(bool)
	return bypassed
}

func (s *GatewayService) isProxyTransportQuarantined(ctx context.Context, account *Account) bool {
	if s == nil {
		return false
	}
	proxyID, ok := gatewayProxyTransportCircuitIDForAccount(account)
	if !ok || gatewayProxyTransportQuarantineBypassed(ctx) {
		return false
	}
	circuit := s.getProxyTransportCircuit()
	return circuit != nil && circuit.isBlocked(proxyID, time.Now())
}

func (s *GatewayService) activeProxyTransportQuarantineCount() int {
	if s == nil {
		return 0
	}
	circuit := s.getProxyTransportCircuit()
	if circuit == nil {
		return 0
	}
	return circuit.activeBlockCount(time.Now())
}

func (s *GatewayService) logProxyTransportQuarantineFailOpen(requestedModel string, blockedProxies int) {
	if s == nil {
		return
	}
	now := time.Now().UnixNano()
	last := s.proxyTransportFailOpenLogAt.Load()
	if now-last < int64(gatewayProxyTransportFailOpenLogInterval) ||
		!s.proxyTransportFailOpenLogAt.CompareAndSwap(last, now) {
		return
	}
	logger.L().With(zap.String("component", "service.gateway")).Warn(
		"gateway.proxy_transport_quarantine_fail_open",
		zap.Int("blocked_proxies", blockedProxies),
		zap.String("model", requestedModel),
	)
}
