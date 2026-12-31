package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
)

func TestDefaultStatePathXDG(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdg)
	got, err := DefaultStatePath()
	if err != nil {
		t.Fatalf("DefaultStatePath: %v", err)
	}
	want := filepath.Join(xdg, "suspender", "state.json")
	if got != want {
		t.Errorf("DefaultStatePath() = %q, want %q", got, want)
	}
}

func TestDefaultStatePathHomeFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", home)
	got, err := DefaultStatePath()
	if err != nil {
		t.Fatalf("DefaultStatePath: %v", err)
	}
	want := filepath.Join(home, ".local", "state", "suspender", "state.json")
	if got != want {
		t.Errorf("DefaultStatePath() = %q, want %q", got, want)
	}
}

func TestLoadStateMissingReturnsNil(t *testing.T) {
	st, err := LoadState(filepath.Join(t.TempDir(), "nope", "state.json"))
	if st != nil || err != nil {
		t.Errorf("LoadState(missing) = (%v, %v), want (nil, nil)", st, err)
	}
}

func TestLoadStateMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadState(path)
	if err == nil {
		t.Fatal("LoadState(malformed) = nil error, want error")
	}
	if !strings.Contains(err.Error(), "state.json") {
		t.Errorf("error %q should mention the path", err)
	}
}

func TestSaveLoadRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	suspended := now.Add(-time.Hour)
	st := &State{
		UpdatedAt:       now,
		NextCheckAt:     now.Add(30 * time.Second),
		ConsecutiveIdle: 2,
		Threshold:       2,
		IntervalSeconds: 30,
		LastSnapshot:    &activity.Snapshot{Time: now, Audio: activity.DetectorResult{Active: true, Detail: "loud"}},
		LastReasons:     []string{"audio"},
		SuspendedAt:     &suspended,
		PID:             4242,
	}
	if err := SaveState(path, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	got, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if got.ConsecutiveIdle != 2 || got.Threshold != 2 || got.IntervalSeconds != 30 {
		t.Errorf("counters mismatch: %+v", got)
	}
	if got.PID != 4242 {
		t.Errorf("PID = %d, want 4242", got.PID)
	}
	if got.SuspendedAt == nil || !got.SuspendedAt.Equal(suspended) {
		t.Errorf("SuspendedAt = %v, want %v", got.SuspendedAt, suspended)
	}
	if got.LastSnapshot == nil || !got.LastSnapshot.Audio.Active {
		t.Errorf("LastSnapshot = %+v, want active audio", got.LastSnapshot)
	}
	if len(got.LastReasons) != 1 || got.LastReasons[0] != "audio" {
		t.Errorf("LastReasons = %v, want [audio]", got.LastReasons)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("state file perm = %o, want 0600", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("state dir perm = %o, want 0700", perm)
	}
}

func TestSaveStateLastReasonsEncodesEmptyArray(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st := &State{UpdatedAt: time.Now()} // LastReasons nil
	if err := SaveState(path, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["last_reasons"]; !ok {
		t.Error("last_reasons missing from JSON")
	}
	if string(raw["last_reasons"]) != "[]" {
		t.Errorf("last_reasons = %s, want []", raw["last_reasons"])
	}
	if strings.Contains(string(data), "null") {
		t.Errorf("JSON contains null: %s", data)
	}
	// Reload keeps LastReasons usable.
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastReasons == nil || len(got.LastReasons) != 0 {
		t.Errorf("LastReasons after reload = %v, want empty non-nil", got.LastReasons)
	}
}

func TestSaveStateLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := SaveState(path, &State{}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("dir contains %v, want only state.json", names)
	}
}
