// Package engine drives the suspend decision loop.
package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
)

// State is the persisted daemon state.
type State struct {
	UpdatedAt       time.Time          `json:"updated_at"`
	NextCheckAt     time.Time          `json:"next_check_at,omitempty"`
	ConsecutiveIdle int                `json:"consecutive_idle"`
	Threshold       int                `json:"threshold"`
	IntervalSeconds int                `json:"interval_seconds"`
	LastSnapshot    *activity.Snapshot `json:"last_snapshot,omitempty"`
	LastReasons     []string           `json:"last_reasons"`
	LastError       string             `json:"last_error,omitempty"`
	WouldSuspend    bool               `json:"would_suspend,omitempty"`
	SuspendedAt     *time.Time         `json:"suspended_at,omitempty"`
	PID             int                `json:"pid,omitempty"`
	DryRun          bool               `json:"dry_run,omitempty"`
}

// DefaultStatePath returns the default state file location:
// $XDG_STATE_HOME/suspender/state.json when XDG_STATE_HOME is set,
// otherwise $HOME/.local/state/suspender/state.json.
func DefaultStatePath() (string, error) {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "suspender", "state.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "suspender", "state.json"), nil
}

// LoadState reads state from path. A missing file yields (nil, nil).
// Malformed JSON yields a descriptive error.
func LoadState(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read state file %s: %w", path, err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse state file %s: %w", path, err)
	}
	return &st, nil
}

// SaveState atomically writes st to path: parent directories are created
// 0700, the file is written via a temp file 0600 in the same directory and
// renamed into place. LastReasons always encodes as a JSON array.
func SaveState(path string, st *State) error {
	if st == nil {
		return errors.New("save state: nil state")
	}
	if st.LastReasons == nil {
		st.LastReasons = []string{}
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { tmp.Close(); os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename state file into place: %w", err)
	}
	return nil
}
