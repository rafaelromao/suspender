package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
	"github.com/rafaelromao/suspender/internal/engine"
)

// runCLIOutput runs runCLI capturing stdout and stderr separately.
func runCLIOutput(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut strings.Builder
	code = runCLI(args, &out, &errOut)
	return out.String(), errOut.String(), code
}

func TestHelp(t *testing.T) {
	for _, arg := range []string{"help", "--help", "-h"} {
		stdout, stderr, code := runCLIOutput(t, arg)
		if code != 0 {
			t.Errorf("%s: exit %d, stderr %q", arg, code, stderr)
		}
		for _, want := range []string{"run", "check", "status", "service", "version", "help"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("%s: usage missing %q:\n%s", arg, want, stdout)
			}
		}
	}
}

func TestVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version", "-v"} {
		stdout, stderr, code := runCLIOutput(t, arg)
		if code != 0 {
			t.Errorf("%s: exit %d, stderr %q", arg, code, stderr)
		}
		if got := strings.TrimSpace(stdout); got != "suspender dev" {
			t.Errorf("%s: stdout %q, want %q", arg, got, "suspender dev")
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	stdout, stderr, code := runCLIOutput(t, "bogus")
	if code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	if stdout != "" {
		t.Errorf("stdout should be empty, got %q", stdout)
	}
	if !strings.Contains(stderr, "unknown command") {
		t.Errorf("stderr missing unknown command hint: %q", stderr)
	}
	if !strings.Contains(stderr, "help") {
		t.Errorf("stderr should point at 'suspender help': %q", stderr)
	}
}

func TestRunInvalidFlags(t *testing.T) {
	cases := [][]string{
		{"run", "--threshold", "0"},
		{"run", "--interval", "0s"},
		{"run", "--interval", "-5s"},
		{"run", "--bogus"},
		{"run", "--threshold", "abc"},
		{"run", "extra"},
		{"run", "extra", "--dry-run"},
	}
	for _, args := range cases {
		stdout, stderr, code := runCLIOutput(t, args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
		if stdout != "" {
			t.Errorf("%v: stdout should be empty, got %q", args, stdout)
		}
		if stderr == "" {
			t.Errorf("%v: stderr should explain the rejection", args)
		}
	}
}

func TestServiceUnknownSubcommand(t *testing.T) {
	for _, args := range [][]string{{"service"}, {"service", "bogus"}} {
		stdout, stderr, code := runCLIOutput(t, args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
		if stdout != "" {
			t.Errorf("%v: stdout should be empty, got %q", args, stdout)
		}
		if stderr == "" {
			t.Errorf("%v: stderr should explain the rejection", args)
		}
	}
}

func TestStatusMissingState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "state.json")
	stdout, stderr, code := runCLIOutput(t, "status", "--state-file", path)
	if code != 0 {
		t.Errorf("exit %d, want 0, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "no state recorded") {
		t.Errorf("stdout %q should contain %q", stdout, "no state recorded")
	}
	if stderr != "" {
		t.Errorf("stderr should be empty, got %q", stderr)
	}
}

// sampleState returns a state whose snapshot has audio and claude active.
func sampleState(now time.Time) *engine.State {
	snap := activity.Snapshot{
		Time:     now,
		Input:    activity.DetectorResult{Active: false},
		Audio:    activity.DetectorResult{Active: true, Detail: "audio sink playing"},
		Video:    activity.DetectorResult{Active: false},
		OpenCode: activity.DetectorResult{Active: false, Detail: "no active opencode processes"},
		Claude:   activity.DetectorResult{Active: true, Detail: "pid 4242: claude"},
		Sandman:  activity.DetectorResult{Active: false},
	}
	return &engine.State{
		UpdatedAt:       now,
		NextCheckAt:     now.Add(10 * time.Minute),
		ConsecutiveIdle: 1,
		Threshold:       3,
		IntervalSeconds: 600,
		LastSnapshot:    &snap,
		LastReasons:     snap.Reasons(),
	}
}

func TestStatusJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	now := time.Now().UTC().Truncate(time.Second)
	st := sampleState(now)
	if err := engine.SaveState(path, st); err != nil {
		t.Fatalf("save state: %v", err)
	}
	stdout, stderr, code := runCLIOutput(t, "status", "--state-file", path, "--json")
	if code != 0 {
		t.Fatalf("exit %d, want 0, stderr %q", code, stderr)
	}
	var got engine.State
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("decode JSON %q: %v", stdout, err)
	}
	if !got.UpdatedAt.Equal(now) {
		t.Errorf("UpdatedAt = %v, want %v", got.UpdatedAt, now)
	}
	if !got.NextCheckAt.Equal(now.Add(10 * time.Minute)) {
		t.Errorf("NextCheckAt = %v, want %v", got.NextCheckAt, now.Add(10*time.Minute))
	}
	if got.ConsecutiveIdle != 1 || got.Threshold != 3 {
		t.Errorf("idle = %d/%d, want 1/3", got.ConsecutiveIdle, got.Threshold)
	}
	if got.LastSnapshot == nil {
		t.Fatal("LastSnapshot missing")
	}
	if !got.LastSnapshot.Audio.Active || got.LastSnapshot.Audio.Detail != "audio sink playing" {
		t.Errorf("audio = %+v, want active with detail", got.LastSnapshot.Audio)
	}
	if !got.LastSnapshot.Claude.Active || got.LastSnapshot.Claude.Detail != "pid 4242: claude" {
		t.Errorf("claude = %+v, want active with detail", got.LastSnapshot.Claude)
	}
	if got.LastSnapshot.Input.Active {
		t.Errorf("input should be inactive: %+v", got.LastSnapshot.Input)
	}
	if strings.Join(got.LastReasons, ",") != "audio,claude" {
		t.Errorf("LastReasons = %v, want [audio claude]", got.LastReasons)
	}
}

func TestStatusHuman(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	now := time.Now().UTC().Truncate(time.Second)
	if err := engine.SaveState(path, sampleState(now)); err != nil {
		t.Fatalf("save state: %v", err)
	}
	stdout, stderr, code := runCLIOutput(t, "status", "--state-file", path)
	if code != 0 {
		t.Fatalf("exit %d, want 0, stderr %q", code, stderr)
	}
	for _, want := range []string{
		"Updated",
		"Next check",
		"Consecutive idle",
		"1/3",
		"ACTIVE (audio, claude)",
		"audio sink playing",
		"pid 4242: claude",
		"no active opencode processes",
		"input",
		"audio",
		"video",
		"opencode",
		"claude",
		"sandman",
		"result: ACTIVE (audio, claude)",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("human status missing %q:\n%s", want, stdout)
		}
	}

	// An idle state must report IDLE and an all-inactive table.
	idlePath := filepath.Join(t.TempDir(), "idle.json")
	idleSnap := activity.Snapshot{Time: now}
	idle := &engine.State{
		UpdatedAt:    now,
		Threshold:    2,
		LastSnapshot: &idleSnap,
		LastReasons:  []string{},
	}
	if err := engine.SaveState(idlePath, idle); err != nil {
		t.Fatalf("save idle state: %v", err)
	}
	stdout, stderr, code = runCLIOutput(t, "status", "--state-file", idlePath)
	if code != 0 {
		t.Fatalf("exit %d, want 0, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "IDLE") {
		t.Errorf("idle status missing IDLE:\n%s", stdout)
	}
	if !strings.Contains(stdout, "result: IDLE") {
		t.Errorf("idle status missing final result line:\n%s", stdout)
	}
	if strings.Contains(stdout, "yes") {
		t.Errorf("idle status must not report any active detector:\n%s", stdout)
	}
}

func TestStatusJSONMissingState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "state.json")
	stdout, stderr, code := runCLIOutput(t, "status", "--json", "--state-file", path)
	if code != 0 {
		t.Fatalf("exit %d, want 0, stderr %q", code, stderr)
	}
	if stdout != "null\n" {
		t.Errorf("stdout = %q, want %q", stdout, "null\n")
	}
	var got *engine.State
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("decode JSON %q: %v", stdout, err)
	}
	if got != nil {
		t.Errorf("decoded state = %+v, want nil", got)
	}
	if stderr != "" {
		t.Errorf("stderr should be empty, got %q", stderr)
	}
}

// TestAcquireLock verifies the per-user lock: it lives under
// XDG_RUNTIME_DIR regardless of any state file path, a second holder is
// rejected, and releasing the first lock allows re-acquisition. No state
// directory is created or required.
func TestAcquireLock(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	lockFile := filepath.Join(runtimeDir, "suspender.lock")

	first, err := acquireLock()
	if err != nil {
		t.Fatalf("first acquireLock: %v", err)
	}
	if _, err := os.Stat(lockFile); err != nil {
		t.Errorf("lock file %s not created: %v", lockFile, err)
	}

	// acquireLock takes no state path, so a custom --state-file cannot
	// change the lock location; call it again to confirm the same file is
	// contended.
	second, err := acquireLock()
	if err == nil {
		second.Close()
		t.Fatal("second acquireLock should fail while the first is held")
	}
	if err.Error() != "another suspender instance is already running" {
		t.Errorf("second error = %q, want %q", err, "another suspender instance is already running")
	}

	if err := syscall.Flock(int(first.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	third, err := acquireLock()
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	if err := syscall.Flock(int(third.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlock third: %v", err)
	}
	if err := third.Close(); err != nil {
		t.Fatalf("close third: %v", err)
	}
}

// TestAcquireLockFallback verifies the lock falls back to a uid-suffixed path
// under the system temporary directory when XDG_RUNTIME_DIR is unset or does
// not name an existing directory.
func TestAcquireLockFallback(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	want := filepath.Join(os.TempDir(), fmt.Sprintf("suspender-%d.lock", os.Getuid()))

	f, err := acquireLock()
	if err != nil {
		t.Fatalf("acquireLock with fallback path: %v", err)
	}
	if _, err := os.Stat(want); err != nil {
		t.Errorf("fallback lock file %s not created: %v", want, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestCheckBogusFlag tests that check rejects unknown flags.
func TestCheckBogusFlag(t *testing.T) {
	stdout, stderr, code := runCLIOutput(t, "check", "--bogus")
	if code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	if stdout != "" {
		t.Errorf("stdout should be empty, got %q", stdout)
	}
	if !strings.Contains(stderr, "bogus") {
		t.Errorf("stderr should mention the bogus flag: %q", stderr)
	}
}

func TestSnapshotTable(t *testing.T) {
	snap := activity.Snapshot{
		Input:    activity.DetectorResult{Active: true, Detail: "keyboard/mouse activity"},
		Audio:    activity.DetectorResult{Active: false},
		Video:    activity.DetectorResult{Active: true},
		OpenCode: activity.DetectorResult{Active: false, Detail: "no active opencode processes"},
		Claude:   activity.DetectorResult{Active: false},
		Sandman:  activity.DetectorResult{Active: false},
	}
	var buf strings.Builder
	writeSnapshotTable(&buf, snap)
	out := buf.String()
	for _, want := range []string{
		"DETECTOR", "ACTIVE", "DETAIL",
		"yes", "no",
		"keyboard/mouse activity",
		"no active opencode processes",
		"-",
		"result: ACTIVE (input, video)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}

	idle := activity.Snapshot{}
	buf.Reset()
	writeSnapshotTable(&buf, idle)
	out = buf.String()
	if !strings.Contains(out, "result: IDLE") {
		t.Errorf("idle table missing final result:\n%s", out)
	}
	if strings.Contains(out, "yes") {
		t.Errorf("idle table must not contain yes:\n%s", out)
	}
}
