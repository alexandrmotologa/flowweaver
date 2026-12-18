package breaker

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/store"
)

type Decision struct {
	Allowed         bool   `json:"allowed"`
	IsHalfOpenProbe bool   `json:"is_half_open_probe"`
	State           string `json:"state"`
	HourlySpend     int64  `json:"hourly_spend_micro_usd"`
	DailySpend      int64  `json:"daily_spend_micro_usd"`
	Reason          string `json:"reason"`
	TrippedNow      bool   `json:"tripped_now"`
}

type Manager struct {
	mu    sync.Mutex
	store *store.Store
}

func NewManager(st *store.Store) *Manager {
	return &Manager{store: st}
}

// Evaluate checks sliding-window trailing spend and circuit breaker state atomically.
func (m *Manager) Evaluate(ctx context.Context, slug string, estimatedCost int64, now time.Time) (*Decision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	wf, err := m.store.GetWorkflow(ctx, slug)
	if err != nil {
		return nil, err
	}
	hourly, daily, err := m.store.GetTrailingSpend(ctx, slug, now)
	if err != nil {
		return nil, err
	}

	exceedsCap := func() (bool, string) {
		if wf.HourlyCapMicroUSD > 0 && hourly+estimatedCost > wf.HourlyCapMicroUSD {
			return true, fmt.Sprintf("hourly spend cap exceeded (%d + %d > %d microUSD)", hourly, estimatedCost, wf.HourlyCapMicroUSD)
		}
		if wf.DailyCapMicroUSD > 0 && daily+estimatedCost > wf.DailyCapMicroUSD {
			return true, fmt.Sprintf("daily spend cap exceeded (%d + %d > %d microUSD)", daily, estimatedCost, wf.DailyCapMicroUSD)
		}
		return false, ""
	}

	switch wf.BreakerState {
	case store.BreakerOpen:
		cooldownReady := wf.BreakerCooldownSeconds > 0 && wf.BreakerOpenedAt > 0 && now.Unix() >= wf.BreakerOpenedAt+wf.BreakerCooldownSeconds
		over, reason := exceedsCap()
		if cooldownReady && !over {
			if err := m.store.SetBreakerState(ctx, slug, store.BreakerHalfOpen, wf.BreakerOpenedAt, true, now); err != nil {
				return nil, err
			}
			return &Decision{
				Allowed:         true,
				IsHalfOpenProbe: true,
				State:           store.BreakerHalfOpen,
				HourlySpend:     hourly,
				DailySpend:      daily,
				Reason:          "cooldown elapsed; admitted single HALF_OPEN probe",
			}, nil
		}
		if reason == "" {
			reason = "circuit breaker is OPEN"
		}
		return &Decision{
			Allowed:     false,
			State:       store.BreakerOpen,
			HourlySpend: hourly,
			DailySpend:  daily,
			Reason:      reason,
		}, nil

	case store.BreakerHalfOpen:
		if wf.HalfOpenProbeInFlight {
			return &Decision{
				Allowed:     false,
				State:       store.BreakerHalfOpen,
				HourlySpend: hourly,
				DailySpend:  daily,
				Reason:      "HALF_OPEN probe already in flight",
			}, nil
		}
		if over, reason := exceedsCap(); over {
			if err := m.store.SetBreakerState(ctx, slug, store.BreakerOpen, now.Unix(), false, now); err != nil {
				return nil, err
			}
			return &Decision{
				Allowed:     false,
				State:       store.BreakerOpen,
				HourlySpend: hourly,
				DailySpend:  daily,
				Reason:      reason,
				TrippedNow:  true,
			}, nil
		}
		if err := m.store.SetBreakerState(ctx, slug, store.BreakerHalfOpen, wf.BreakerOpenedAt, true, now); err != nil {
			return nil, err
		}
		return &Decision{
			Allowed:         true,
			IsHalfOpenProbe: true,
			State:           store.BreakerHalfOpen,
			HourlySpend:     hourly,
			DailySpend:      daily,
			Reason:          "admitted HALF_OPEN probe",
		}, nil

	default: // CLOSED
		if over, reason := exceedsCap(); over {
			if err := m.store.SetBreakerState(ctx, slug, store.BreakerOpen, now.Unix(), false, now); err != nil {
				return nil, err
			}
			return &Decision{
				Allowed:     false,
				State:       store.BreakerOpen,
				HourlySpend: hourly,
				DailySpend:  daily,
				Reason:      reason,
				TrippedNow:  true,
			}, nil
		}
		return &Decision{
			Allowed:     true,
			State:       store.BreakerClosed,
			HourlySpend: hourly,
			DailySpend:  daily,
			Reason:      "within spend caps",
		}, nil
	}
}

// CompleteProbe transitions a HALF_OPEN breaker to CLOSED on success or OPEN on failure.
func (m *Manager) CompleteProbe(ctx context.Context, slug string, succeeded bool, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if succeeded {
		return m.store.SetBreakerState(ctx, slug, store.BreakerClosed, 0, false, now)
	}
	return m.store.SetBreakerState(ctx, slug, store.BreakerOpen, now.Unix(), false, now)
}

// ForceState allows operators to manually open, half-open, or reset a workflow circuit breaker.
func (m *Manager) ForceState(ctx context.Context, slug, targetState string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	switch targetState {
	case store.BreakerClosed:
		return m.store.SetBreakerState(ctx, slug, store.BreakerClosed, 0, false, now)
	case store.BreakerOpen:
		return m.store.SetBreakerState(ctx, slug, store.BreakerOpen, now.Unix(), false, now)
	case store.BreakerHalfOpen:
		return m.store.SetBreakerState(ctx, slug, store.BreakerHalfOpen, now.Unix(), false, now)
	default:
		return fmt.Errorf("invalid breaker state %q", targetState)
	}
}
