package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
)

// fakeInput returns queued results and records Take calls.
type fakeInput struct {
	mu       sync.Mutex
	results  []activity.DetectorResult
	takes    []time.Time
	defaults activity.DetectorResult
}

func (f *fakeInput) Take(now time.Time) activity.DetectorResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.takes = append(f.takes, now)
	if len(f.results) > 0 {
		res := f.results[0]
		f.results = f.results[1:]
		return res
	}
	return f.defaults
}

func (f *fakeInput) takeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.takes)
}

// enqueue appends a result that subsequent Take calls will return.
func (f *fakeInput) enqueue(res activity.DetectorResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results = append(f.results, res)
}

// fakeCollect returns a snapshot with the configured non-input detectors.
// onCollect, if set, is called with the 1-based call count before returning.
type fakeCollect struct {
	mu        sync.Mutex
	snap      activity.Snapshot
	calls     int
	onCollect func(callIdx int)
}

func (f *fakeCollect) Collect(ctx context.Context, _ activity.DetectorResult) activity.Snapshot {
	f.mu.Lock()
	f.calls++
	idx := f.calls
	f.mu.Unlock()
	if f.onCollect != nil {
		f.onCollect(idx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap
}

func (f *fakeCollect) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeSuspend counts calls and returns the configured error for each call
// index (errors[i] for the i-th call; missing means success).
type fakeSuspend struct {
	mu     sync.Mutex
	calls  int
	errors map[int]error
}

func (f *fakeSuspend) Suspend(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := f.calls
	f.calls++
	if err, ok := f.errors[idx]; ok {
		return err
	}
	return nil
}

func (f *fakeSuspend) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeClock is a manually advanced clock.
type fakeClock struct {
	now time.Time
}

// fakeSleep advances the clock by d, counts calls, and cancels ctx on the
// (max+1)-th call so that max checks complete before Run terminates.
type fakeSleep struct {
	mu        sync.Mutex
	clock     *fakeClock
	durations []time.Duration
	max       int
	cancel    context.CancelFunc
}

func (f *fakeSleep) Sleep(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	f.durations = append(f.durations, d)
	n := len(f.durations)
	f.mu.Unlock()
	if n >= f.max+1 && f.cancel != nil {
		f.cancel()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	f.clock.now = f.clock.now.Add(d)
	f.mu.Unlock()
	return nil
}

func (f *fakeSleep) sleepCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.durations)
}

func (f *fakeSleep) allDurations() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]time.Duration, len(f.durations))
	copy(out, f.durations)
	return out
}

func idleSnapshot() activity.Snapshot { return activity.Snapshot{} }

func baseRunner(clock *fakeClock, input *fakeInput, collect *fakeCollect, suspend *fakeSuspend, sleep *fakeSleep, statePath string, threshold int) *Runner {
	return &Runner{
		Interval:  30 * time.Second,
		Threshold: threshold,
		StatePath: statePath,
		Input:     input,
		Collect:   collect.Collect,
		Suspend:   suspend.Suspend,
		Now:       func() time.Time { return clock.now },
		Sleep:     sleep.Sleep,
		Logf:      func(string, ...any) {},
		PID:       99,
	}
}

func TestRunnerSuspendAfterThreshold(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot()}
	suspend := &fakeSuspend{errors: map[int]error{}}
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock, max: 2}
	ctx, cancel := context.WithCancel(context.Background())
	sleep.cancel = cancel
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	err := <-done
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if suspend.callCount() != 1 {
		t.Errorf("suspend calls = %d, want 1", suspend.callCount())
	}
	// Two checks, each with an initial Take plus a post-Collect Take.
	if input.takeCalls() != 4 {
		t.Errorf("take calls = %d, want 4", input.takeCalls())
	}
	if sleep.sleepCount() != 3 { // 2 checks + one canceled final sleep
		t.Errorf("sleep calls = %d, want 3", sleep.sleepCount())
	}
	for _, d := range sleep.allDurations() {
		if d != 30*time.Second {
			t.Errorf("sleep duration = %v, want 30s", d)
		}
	}

	st, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if st.ConsecutiveIdle != 0 {
		t.Errorf("ConsecutiveIdle = %d, want 0 after successful suspend", st.ConsecutiveIdle)
	}
	if st.SuspendedAt == nil {
		t.Error("SuspendedAt = nil, want set")
	} else if !st.SuspendedAt.Equal(clock.now) {
		t.Errorf("SuspendedAt = %v, want %v", st.SuspendedAt, clock.now)
	}
	if st.LastError != "" {
		t.Errorf("LastError = %q, want empty", st.LastError)
	}
	if st.Threshold != 2 || st.IntervalSeconds != 30 || st.PID != 99 {
		t.Errorf("state fields mismatch: %+v", st)
	}
	if !st.NextCheckAt.Equal(clock.now.Add(30 * time.Second)) {
		t.Errorf("NextCheckAt = %v, want %v", st.NextCheckAt, clock.now.Add(30*time.Second))
	}
	if st.LastSnapshot == nil || !st.LastSnapshot.Time.Equal(clock.now) {
		t.Errorf("LastSnapshot = %+v, want time set", st.LastSnapshot)
	}
}

func TestRunnerActiveResetsIdle(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	// Input active on the third Take only: the initial Take of the second
	// check (takes 1-2 belong to the first check, including its post-Collect
	// Take, which stays idle here).
	input := &fakeInput{
		results: []activity.DetectorResult{
			{}, // idle first check
			{}, // idle post-collect take of first check
			{Active: true, Detail: "keyboard/mouse activity"}, // active second check
		},
		defaults: activity.DetectorResult{},
	}
	collect := &fakeCollect{snap: idleSnapshot()}
	suspend := &fakeSuspend{errors: map[int]error{}}
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock, max: 2}
	ctx, cancel := context.WithCancel(context.Background())
	sleep.cancel = cancel
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if suspend.callCount() != 0 {
		t.Errorf("suspend calls = %d, want 0", suspend.callCount())
	}
	st, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if st.ConsecutiveIdle != 0 {
		t.Errorf("ConsecutiveIdle = %d, want 0 after activity", st.ConsecutiveIdle)
	}
	if len(st.LastReasons) != 1 || st.LastReasons[0] != "input" {
		t.Errorf("LastReasons = %v, want [input]", st.LastReasons)
	}
	if st.SuspendedAt != nil {
		t.Error("SuspendedAt set despite activity")
	}
}

func TestRunnerDryRun(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot()}
	suspend := &fakeSuspend{errors: map[int]error{}}
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock, max: 2}
	ctx, cancel := context.WithCancel(context.Background())
	sleep.cancel = cancel
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)
	r.DryRun = true // no Suspend required when DryRun

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if suspend.callCount() != 0 {
		t.Errorf("suspend calls = %d, want 0 in dry-run", suspend.callCount())
	}
	st, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if !st.WouldSuspend {
		t.Error("WouldSuspend = false, want true")
	}
	if !st.DryRun {
		t.Error("DryRun = false, want true")
	}
	if st.LastReasons == nil || len(st.LastReasons) != 0 {
		t.Errorf("LastReasons = %v, want empty non-nil", st.LastReasons)
	}
	if st.ConsecutiveIdle != 2 {
		t.Errorf("ConsecutiveIdle = %d, want 2 (stays at threshold in dry-run)", st.ConsecutiveIdle)
	}
	if st.SuspendedAt != nil {
		t.Error("SuspendedAt set in dry-run")
	}
}

func TestRunnerSuspendFailureRetries(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot()}
	boom := errors.New("boom")
	suspend := &fakeSuspend{errors: map[int]error{0: boom}} // first call fails, later succeed
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock, max: 3}
	ctx, cancel := context.WithCancel(context.Background())
	sleep.cancel = cancel
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if suspend.callCount() != 2 {
		t.Errorf("suspend calls = %d, want 2 (fail then success)", suspend.callCount())
	}
	st, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if st.ConsecutiveIdle != 0 {
		t.Errorf("ConsecutiveIdle = %d, want 0 after eventual success", st.ConsecutiveIdle)
	}
	if st.LastError != "" {
		t.Errorf("LastError = %q, want cleared after success", st.LastError)
	}
	if st.SuspendedAt == nil {
		t.Error("SuspendedAt = nil, want set")
	}
}

func TestRunnerValidation(t *testing.T) {
	clock := &fakeClock{now: time.Now()}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot()}
	suspend := &fakeSuspend{errors: map[int]error{}}
	sleep := &fakeSleep{clock: clock}

	good := func() *Runner {
		return baseRunner(clock, input, collect, suspend, sleep, t.TempDir(), 2)
	}

	cases := []struct {
		name   string
		mutate func(*Runner)
	}{
		{"zero interval", func(r *Runner) { r.Interval = 0 }},
		{"negative interval", func(r *Runner) { r.Interval = -time.Second }},
		{"zero threshold", func(r *Runner) { r.Threshold = 0 }},
		{"negative threshold", func(r *Runner) { r.Threshold = -1 }},
		{"nil input", func(r *Runner) { r.Input = nil }},
		{"nil collect", func(r *Runner) { r.Collect = nil }},
		{"nil suspend without dry-run", func(r *Runner) { r.Suspend = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := good()
			tc.mutate(r)
			err := r.Run(context.Background())
			if err == nil {
				t.Errorf("Run with %s = nil error, want error", tc.name)
			}
		})
	}
}

func TestRunnerNilSuspendDryRunValidationPasses(t *testing.T) {
	r := &Runner{
		Interval:  time.Second,
		Threshold: 1,
		DryRun:    true,
		Input:     &fakeInput{},
		Collect:   func(context.Context, activity.DetectorResult) activity.Snapshot { return idleSnapshot() },
		Sleep:     func(ctx context.Context, d time.Duration) error { return ctx.Err() },
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Run(ctx); err != nil {
		t.Errorf("Run(dry-run, nil suspend) = %v, want nil", err)
	}
}

func TestRunnerCancelDuringSuspend(t *testing.T) {
	clock := &fakeClock{now: time.Now()}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot()}
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock}

	ctx, cancel := context.WithCancel(context.Background())
	suspendCalls := 0
	r := &Runner{
		Interval:  30 * time.Second,
		Threshold: 1,
		StatePath: statePath,
		Input:     input,
		Collect:   collect.Collect,
		Suspend: func(ctx context.Context) error {
			suspendCalls++
			cancel() // cancel during suspend
			return nil
		},
		Now:   func() time.Time { return clock.now },
		Sleep: sleep.Sleep,
		Logf:  func(string, ...any) {},
	}
	// Cancel after first sleep so the first check runs, suspends, and Run
	// returns nil on the canceled context.
	sleep.max = 1

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil on cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if suspendCalls != 1 {
		t.Errorf("suspend calls = %d, want 1", suspendCalls)
	}
}

func TestRunnerSaveFailureDoesNotStop(t *testing.T) {
	clock := &fakeClock{now: time.Now()}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot()}
	suspend := &fakeSuspend{errors: map[int]error{}}
	sleep := &fakeSleep{clock: clock, max: 2}

	// StatePath under a regular file makes SaveState fail.
	badPath := filepath.Join(t.TempDir(), "block")
	if err := writeRegularFile(badPath, "block"); err != nil {
		t.Fatal(err)
	}
	statePath := badPath + "/state.json"

	ctx, cancel := context.WithCancel(context.Background())
	sleep.cancel = cancel
	// Threshold 2 keeps the expectation of exactly one suspend over the two
	// idle checks while SaveState keeps failing.
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil despite save failures", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if suspend.callCount() != 1 {
		t.Errorf("suspend calls = %d, want 1", suspend.callCount())
	}
}

// TestRunnerInputDuringCollect verifies that input activity arriving while
// the detectors collect is picked up by the post-Collect Take, so the second
// (would-be) idle check does not suspend.
func TestRunnerInputDuringCollect(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot(), onCollect: func(call int) {
		if call == 2 {
			// Simulate input activity that arrives during the collection of
			// the second check.
			input.enqueue(activity.DetectorResult{Active: true, Detail: "activity during collect"})
		}
	}}
	suspend := &fakeSuspend{}
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock, max: 2}
	ctx, cancel := context.WithCancel(context.Background())
	sleep.cancel = cancel
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if suspend.callCount() != 0 {
		t.Errorf("suspend calls = %d, want 0 (late input must prevent suspend)", suspend.callCount())
	}
	st, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if st.ConsecutiveIdle != 0 {
		t.Errorf("ConsecutiveIdle = %d, want 0 (idle counter reset by late input)", st.ConsecutiveIdle)
	}
	if st.LastSnapshot == nil || !st.LastSnapshot.Input.Active {
		t.Errorf("LastSnapshot = %+v, want Input active", st.LastSnapshot)
	}
	if len(st.LastReasons) != 1 || st.LastReasons[0] != "input" {
		t.Errorf("LastReasons = %v, want [input]", st.LastReasons)
	}
	if st.SuspendedAt != nil {
		t.Error("SuspendedAt set despite late activity")
	}
}

// TestRunnerResuspendAfterUnattendedWake verifies that an automatic wake does
// not disable future suspends: after a suspend, the next Threshold consecutive
// idle checks suspend again.
func TestRunnerResuspendAfterUnattendedWake(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot()}
	suspend := &fakeSuspend{}
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock, max: 4}
	ctx, cancel := context.WithCancel(context.Background())
	sleep.cancel = cancel
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if suspend.callCount() != 2 {
		t.Errorf("suspend calls = %d, want 2 (checks 2 and 4)", suspend.callCount())
	}
	st, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if st.ConsecutiveIdle != 0 {
		t.Errorf("ConsecutiveIdle = %d, want 0 after second suspend", st.ConsecutiveIdle)
	}
	if st.SuspendedAt == nil {
		t.Error("SuspendedAt = nil, want set")
	} else if !st.SuspendedAt.Equal(clock.now) {
		t.Errorf("SuspendedAt = %v, want most recent suspend time %v", st.SuspendedAt, clock.now)
	}
	for _, d := range sleep.allDurations() {
		if d != 30*time.Second {
			t.Errorf("sleep duration = %v, want 30s", d)
		}
	}
}

// TestRunnerDeadlineAfterSlowCollection verifies that checks are scheduled
// against a deadline: when collection takes 10s of a 30s interval, the next
// sleep is 20s and NextCheckAt is checkStart+30s, not finish+30s.
func TestRunnerDeadlineAfterSlowCollection(t *testing.T) {
	start := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: start}
	input := &fakeInput{}
	collect := &fakeCollect{snap: idleSnapshot(), onCollect: func(int) {
		clock.now = clock.now.Add(10 * time.Second) // collection takes 10s
	}}
	suspend := &fakeSuspend{}
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock, max: 2}
	ctx, cancel := context.WithCancel(context.Background())
	sleep.cancel = cancel
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	durations := sleep.allDurations()
	// First sleep: full interval. Second: deadline was checkStart+30s while
	// collection ended 10s into the check, so only 20s remain.
	if len(durations) < 2 || durations[0] != 30*time.Second {
		t.Fatalf("durations = %v, want first 30s", durations)
	}
	if durations[1] != 20*time.Second {
		t.Errorf("second sleep duration = %v, want 20s (deadline-based scheduling)", durations[1])
	}
	st, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	// Timeline: sleep 30s -> checkStart = start+30s; collection +10s ->
	// finish = start+40s; NextCheckAt = checkStart+30s = start+60s; sleep
	// 20s -> checkStart2 = start+60s; collection +10s -> finish2 =
	// start+70s; final state NextCheckAt = start+90s.
	if want := start.Add(90 * time.Second); !st.NextCheckAt.Equal(want) {
		t.Errorf("NextCheckAt = %v, want %v (checkStart2+30s)", st.NextCheckAt, want)
	}
	if want := start.Add(70 * time.Second); !st.UpdatedAt.Equal(want) {
		t.Errorf("UpdatedAt = %v, want post-collection time %v", st.UpdatedAt, want)
	}
}

// TestRunnerCancelDuringCollect verifies that a canceled context during
// collection returns nil without suspending or saving bogus state.
func TestRunnerCancelDuringCollect(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	input := &fakeInput{}
	suspend := &fakeSuspend{}
	statePath := t.TempDir() + "/state.json"
	sleep := &fakeSleep{clock: clock} // never cancels on its own
	ctx, cancel := context.WithCancel(context.Background())
	collect := &fakeCollect{snap: idleSnapshot(), onCollect: func(int) { cancel() }}
	r := baseRunner(clock, input, collect, suspend, sleep, statePath, 2)

	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil on cancel during collect", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if suspend.callCount() != 0 {
		t.Errorf("suspend calls = %d, want 0", suspend.callCount())
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state file exists after cancel during collect: %v", err)
	}
}

func writeRegularFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}
