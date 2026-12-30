// External command helpers for the detect package.
package detect

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// CommandRunner runs external commands and returns their standard output.
// Implementations must return whatever stdout was captured even when the
// command fails (for example when it is killed by a context timeout),
// wrapping the error.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner is a CommandRunner backed by exec.CommandContext.
type ExecRunner struct{}

// commandTimeout bounds every command run through ExecRunner. It is a var so
// tests can shrink it; production uses the 5s default.
var commandTimeout = 5 * time.Second

// Run executes name with args, returning stdout even when the command exits
// with an error or is killed; the error is wrapped with the command name.
// The child process environment is normalised by desktopEnv. The command is
// always bounded by commandTimeout; when ctx already carries an earlier
// deadline that earlier one wins automatically. cmd.WaitDelay ensures a killed
// command with lingering pipe holders cannot hang Output.
func (r ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = desktopEnv()
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// desktopEnv returns a copy of the current environment adjusted so commands
// also work when invoked from a systemd user daemon:
//   - LC_ALL=C is forced and LANG=C is added when unset,
//   - XDG_RUNTIME_DIR defaults to /run/user/<uid> when unset,
//   - HYPRLAND_INSTANCE_SIGNATURE is resolved from the runtime directory
//     when unset, so that `hyprctl` works in headless service contexts.
func desktopEnv() []string {
	env := os.Environ()
	get := func(key string) string {
		prefix := key + "="
		for _, e := range env {
			if strings.HasPrefix(e, prefix) {
				return e[len(prefix):]
			}
		}
		return ""
	}
	set := func(key, value string) {
		prefix := key + "="
		for i, e := range env {
			if strings.HasPrefix(e, prefix) {
				env[i] = prefix + value
				return
			}
		}
		env = append(env, prefix+value)
	}

	set("LC_ALL", "C")
	if get("LANG") == "" {
		set("LANG", "C")
	}
	xdg := get("XDG_RUNTIME_DIR")
	if xdg == "" {
		xdg = fmt.Sprintf("/run/user/%d", os.Getuid())
		set("XDG_RUNTIME_DIR", xdg)
	}
	if get("HYPRLAND_INSTANCE_SIGNATURE") == "" {
		if sig := resolveHyprlandSignature(xdg); sig != "" {
			set("HYPRLAND_INSTANCE_SIGNATURE", sig)
		}
	}
	return env
}

// resolveHyprlandSignature scans the "hypr" subdirectory of runtimeDir for
// instance directories containing a `*.socket.sock` socket file and returns
// the instance signature (the directory base name). When several candidates
// exist, the one with the newest socket modification time wins. It returns
// "" when runtimeDir is empty, missing or holds no candidate.
func resolveHyprlandSignature(runtimeDir string) string {
	if runtimeDir == "" {
		return ""
	}
	entries, err := os.ReadDir(filepath.Join(runtimeDir, "hypr"))
	if err != nil {
		return ""
	}
	bestName, bestMod := "", time.Time{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(runtimeDir, "hypr", e.Name())
		matches, err := filepath.Glob(filepath.Join(dir, "*.socket.sock"))
		if err != nil || len(matches) == 0 {
			continue
		}
		var newest time.Time
		for _, m := range matches {
			if st, err := os.Stat(m); err == nil && st.ModTime().After(newest) {
				newest = st.ModTime()
			}
		}
		if newest.IsZero() {
			if st, err := os.Stat(dir); err == nil {
				newest = st.ModTime()
			}
		}
		if bestName == "" || newest.After(bestMod) {
			bestName, bestMod = e.Name(), newest
		}
	}
	return bestName
}
