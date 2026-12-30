package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
)

// InputTracker reports current input activity since the previous Take call.
type InputTracker interface {
	Take(now time.Time) activity.DetectorResult
}

// CollectFunc gathers non-input detector results for the given input result.
// The runner overwrites Snapshot.Time and Snapshot.Input itself.
type CollectFunc func(ctx context.Context, input activity.DetectorResult) activity.Snapshot

// SuspendFunc performs the actual suspension (e.g. systemctl suspend).
type SuspendFunc func(ctx context.Context) error

// Runner is the suspend decision loop.
type Runner struct {
	Interval  time.Duration
	Threshold int
	DryRun    bool
	StatePath string
	Input     InputTracker
	Collect   CollectFunc
	Suspend   SuspendFunc
	Now       func() time.Time
	Sleep     func(ctx context.Context, d time.Duration) error
	Logf      func(format string, args ...any)
	PID       int
}

// Run loops forever: it sleeps until the next check deadline (scheduled from
// the start of each check, not from when the previous one finished), then
// suspends (or dry-run logs) after Threshold consecutive idle checks. Input
// activity that arrives while the detectors are collecting is picked up by a
// second Take before the decision. It returns nil when ctx is canceled and
// only fails on validation errors.
func (r *Runner) Run(ctx context.Context) error {
	if r.Interval <= 0 {
		return fmt.Errorf("interval must be positive, got %v", r.Interval)
	}
	if r.Threshold < 1 {
		return fmt.Errorf("threshold must be >= 1, got %d", r.Threshold)
	}
	if r.Input == nil {
		return errors.New("input tracker is required")
	}
	if r.Collect == nil {
		return errors.New("collect function is required")
	}
	if !r.DryRun && r.Suspend == nil {
		return errors.New("suspend function is required unless dry-run")
	}

	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Sleep == nil {
		r.Sleep = func(ctx context.Context, d time.Duration) error {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	if r.Logf == nil {
		r.Logf = log.Printf
	}
	if r.PID == 0 {
		r.PID = os.Getpid()
	}

	var idle int
	var suspendedAt *time.Time // most recent successful suspend, if any
	nextDeadline := r.Now().Add(r.Interval)
	for {
		wait := nextDeadline.Sub(r.Now())
		if wait < 0 {
			wait = 0
		}
		if err := r.Sleep(ctx, wait); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("sleep: %w", err)
		}

		checkStart := r.Now()
		inputRes := r.Input.Take(checkStart)
		snap := r.Collect(ctx, inputRes)
		if ctx.Err() != nil {
			// Canceled during collection: stop without suspending or
			// saving a half-built snapshot.
			return nil
		}
		// Input may have arrived while the detectors were collecting;
		// take again so this decision sees it. A late active result wins;
		// an initially active result stays active when the late one is not.
		late := r.Input.Take(r.Now())
		finish := r.Now()
		if late.Active {
			inputRes = late
		}
		snap.Time = finish
		snap.Input = inputRes

		// Schedule the next check from when this one started; only when
		// collection overran the interval do we skip the missed checks and
		// schedule from when we actually finished.
		nextDeadline = checkStart.Add(r.Interval)
		if !nextDeadline.After(finish) {
			nextDeadline = finish.Add(r.Interval)
		}

		st := &State{
			UpdatedAt:       finish,
			NextCheckAt:     nextDeadline,
			Threshold:       r.Threshold,
			IntervalSeconds: int(r.Interval / time.Second),
			LastSnapshot:    &snap,
			LastReasons:     snap.Reasons(),
			PID:             r.PID,
			DryRun:          r.DryRun,
			SuspendedAt:     suspendedAt,
		}

		if snap.Any() {
			idle = 0
			st.LastError = ""
			r.Logf("active: %v", st.LastReasons)
		} else {
			idle++
			st.ConsecutiveIdle = idle
			r.Logf("idle %d/%d", idle, r.Threshold)

			if idle >= r.Threshold {
				if r.DryRun {
					st.WouldSuspend = true
					r.Logf("dry-run: would suspend after %d consecutive idle checks", idle)
				} else {
					if err := r.Suspend(ctx); err != nil {
						st.LastError = err.Error()
						st.ConsecutiveIdle = r.Threshold // keep at threshold; retry next check
						r.Logf("suspend failed: %v", err)
					} else {
						r.Logf("suspended")
						idle = 0
						suspendedAt = &finish
						st.ConsecutiveIdle = 0
						st.SuspendedAt = &finish
						st.LastError = ""
					}
				}
			}
		}

		if r.StatePath != "" {
			if err := SaveState(r.StatePath, st); err != nil {
				r.Logf("state save failed: %v", err)
			}
		}
	}
}
