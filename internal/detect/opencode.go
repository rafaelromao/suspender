package detect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
)

// OpenCodeDetector reports whether an OpenCode session has an agent actively
// working. Foreground `opencode run` processes always count active; an
// interactive TUI session alone does not, because the OpenCode UI being open
// does not mean an agent is running. TUI activity is confirmed against the
// local OpenCode server API described by service.json.
type OpenCodeDetector struct {
	// StateDir overrides the directory containing service.json; when empty,
	// $XDG_STATE_HOME/opencode (or ~/.local/state/opencode when
	// XDG_STATE_HOME is unset) is used.
	StateDir string
	// HTTPClient is optional; when nil a default client with a 2s timeout is
	// used.
	HTTPClient *http.Client
}

// Check reports whether any OpenCode process has an agent actively working.
func (d OpenCodeDetector) Check(ctx context.Context, procs []Process) activity.DetectorResult {
	runs, tuis, service := classifyOpenCode(procs)
	if len(runs) > 0 {
		return result("opencode", runs)
	}
	if len(tuis) == 0 && !service {
		// No OpenCode process at all: never touch a possibly stale
		// service.json.
		return activity.DetectorResult{Detail: "no active opencode processes"}
	}
	count, err := d.activeSessions(ctx)
	if err != nil {
		// Fail-safe: a TUI or server process is present and the API could
		// not be reached, so an agent may well be working.
		return activity.DetectorResult{
			Active: true,
			Detail: "opencode detection degraded: " + err.Error(),
		}
	}
	if count > 0 {
		return activity.DetectorResult{
			Active: true,
			Detail: fmt.Sprintf("opencode agent running (%d active session(s))", count),
		}
	}
	if len(tuis) > 0 {
		return activity.DetectorResult{Detail: "opencode open, no active agent session"}
	}
	return activity.DetectorResult{Detail: "no active opencode processes"}
}

// serviceInfo is the subset of service.json fields used to reach the local
// OpenCode server API. Other fields are ignored.
type serviceInfo struct {
	URL      string `json:"url"`
	Password string `json:"password"`
}

// activeSessions queries the local OpenCode server for sessions whose agent
// is running right now and returns their count. Errors never include the
// password or session identifiers.
func (d OpenCodeDetector) activeSessions(ctx context.Context) (int, error) {
	stateDir := d.StateDir
	if stateDir == "" {
		if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
			stateDir = filepath.Join(xdg, "opencode")
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return 0, fmt.Errorf("opencode state dir: %w", err)
			}
			stateDir = filepath.Join(home, ".local", "state", "opencode")
		}
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "service.json"))
	if err != nil {
		return 0, fmt.Errorf("opencode service state: %w", err)
	}
	var info serviceInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return 0, errors.New("opencode service state: malformed service.json")
	}
	u, err := url.Parse(info.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return 0, errors.New("opencode service state: invalid url in service.json")
	}
	if info.Password == "" {
		return 0, errors.New("opencode service state: missing password in service.json")
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(info.URL, "/")+"/api/session/active", nil)
	if err != nil {
		return 0, fmt.Errorf("active sessions request: %w", err)
	}
	req.SetBasicAuth("opencode", info.Password)
	req.Header.Set("Accept", "application/json")

	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("active sessions: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("active sessions: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, fmt.Errorf("active sessions: %w", err)
	}
	var out struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, errors.New("active sessions: malformed response")
	}
	return len(out.Data), nil
}
