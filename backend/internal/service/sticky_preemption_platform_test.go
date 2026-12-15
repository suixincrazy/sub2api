package service

import (
	"testing"
	"time"
)

func TestEvaluateStickyPreemption_CrossPlatformAllowed(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time {
		ts := now.Add(d)
		return &ts
	}
	const rotateIdle = 5 * time.Minute

	cand := func(id int64, platform string, prio int, last *time.Time) stickyPreemptionCandidate {
		return stickyPreemptionCandidate{
			ID:         id,
			Platform:   platform,
			Priority:   prio,
			LastUsedAt: last,
		}
	}

	tests := []struct {
		name               string
		bound              stickyPreemptionCandidate
		candidates         []stickyPreemptionCandidate
		higher             bool
		rotate             bool
		minIdle            time.Duration
		allowCrossPlatform bool
		wantPreempt        bool
		wantReason         string
		wantBetter         int64
	}{
		{
			name:               "non-composite blocks cross-platform higher priority",
			bound:              cand(10, PlatformGemini, 10, at(-10*time.Minute)),
			candidates:         []stickyPreemptionCandidate{cand(20, PlatformAnthropic, 0, at(-2*time.Hour))},
			higher:             true,
			rotate:             true,
			minIdle:            rotateIdle,
			allowCrossPlatform: false,
			wantPreempt:        false,
		},
		{
			name:               "composite cross-platform higher priority reclaims gemini to anthropic",
			bound:              cand(10, PlatformGemini, 10, at(-10*time.Minute)),
			candidates:         []stickyPreemptionCandidate{cand(20, PlatformAnthropic, 0, at(-2*time.Hour))},
			higher:             true,
			rotate:             true,
			minIdle:            rotateIdle,
			allowCrossPlatform: true,
			wantPreempt:        true,
			wantReason:         "higher_priority_recovered",
			wantBetter:         20,
		},
		{
			name:               "composite cross-platform same priority rotates gemini to anthropic",
			bound:              cand(10, PlatformGemini, 10, at(-10*time.Minute)),
			candidates:         []stickyPreemptionCandidate{cand(20, PlatformAnthropic, 10, nil)},
			higher:             true,
			rotate:             true,
			minIdle:            rotateIdle,
			allowCrossPlatform: true,
			wantPreempt:        true,
			wantReason:         "same_priority_rotate",
			wantBetter:         20,
		},
		{
			name:               "composite cross-platform same priority rotates anthropic to gemini",
			bound:              cand(20, PlatformAnthropic, 0, at(-10*time.Minute)),
			candidates:         []stickyPreemptionCandidate{cand(10, PlatformGemini, 0, at(-2*time.Hour))},
			higher:             true,
			rotate:             true,
			minIdle:            rotateIdle,
			allowCrossPlatform: true,
			wantPreempt:        true,
			wantReason:         "same_priority_rotate",
			wantBetter:         10,
		},
		{
			name:               "same-platform higher priority reclaims within gemini",
			bound:              cand(10, PlatformGemini, 10, at(-time.Second)),
			candidates:         []stickyPreemptionCandidate{cand(11, PlatformGemini, 0, at(-time.Hour))},
			higher:             true,
			rotate:             true,
			minIdle:            rotateIdle,
			allowCrossPlatform: false,
			wantPreempt:        true,
			wantReason:         "higher_priority_recovered",
			wantBetter:         11,
		},
		{
			name:               "same-platform same priority rotates within gemini",
			bound:              cand(10, PlatformGemini, 10, at(-10*time.Minute)),
			candidates:         []stickyPreemptionCandidate{cand(12, PlatformGemini, 10, at(-2*time.Hour))},
			higher:             true,
			rotate:             true,
			minIdle:            rotateIdle,
			allowCrossPlatform: false,
			wantPreempt:        true,
			wantReason:         "same_priority_rotate",
			wantBetter:         12,
		},
		{
			name:  "composite mixed pool picks cross-platform higher priority over same-platform rotation",
			bound: cand(10, PlatformGemini, 10, at(-10*time.Minute)),
			candidates: []stickyPreemptionCandidate{
				cand(20, PlatformAnthropic, 0, at(-3*time.Hour)),
				cand(12, PlatformGemini, 10, at(-2*time.Hour)),
			},
			higher:             true,
			rotate:             true,
			minIdle:            rotateIdle,
			allowCrossPlatform: true,
			wantPreempt:        true,
			wantReason:         "higher_priority_recovered",
			wantBetter:         20,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := evaluateStickyPreemption(tt.bound, tt.candidates, tt.higher, tt.rotate, tt.minIdle, now, tt.allowCrossPlatform)
			if got.preempt != tt.wantPreempt {
				t.Fatalf("preempt = %v, want %v (reason=%q better=%d)", got.preempt, tt.wantPreempt, got.reason, got.betterAccountID)
			}
			if !tt.wantPreempt {
				return
			}
			if got.reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", got.reason, tt.wantReason)
			}
			if got.betterAccountID != tt.wantBetter {
				t.Errorf("betterAccountID = %d, want %d", got.betterAccountID, tt.wantBetter)
			}
		})
	}
}

func TestStickyPreemptionCandidateConstructorsPreservePlatform(t *testing.T) {
	ts := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	boundAcc := &Account{ID: 1, Platform: PlatformGemini, Priority: 10, LastUsedAt: &ts}
	otherAcc := &Account{ID: 2, Platform: PlatformAnthropic, Priority: 0, LastUsedAt: &ts}

	bound := stickyPreemptionCandidateFromAccount(boundAcc)
	if bound.Platform != PlatformGemini {
		t.Fatalf("bound.Platform = %q, want %q", bound.Platform, PlatformGemini)
	}

	pool := stickyPreemptionCandidatesFromAccounts([]*Account{nil, boundAcc, otherAcc})
	if len(pool) != 2 {
		t.Fatalf("len(pool) = %d, want 2", len(pool))
	}
	if pool[0].Platform != PlatformGemini || pool[1].Platform != PlatformAnthropic {
		t.Fatalf("unexpected platforms: %+v", pool)
	}
}
