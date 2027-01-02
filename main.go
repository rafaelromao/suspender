// Command suspender suspends the machine when it has been idle for a
// configured number of consecutive checks.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
	"github.com/rafaelromao/suspender/internal/detect"
	"github.com/rafaelromao/suspender/internal/engine"
	"github.com/rafaelromao/suspender/internal/input"
	"github.com/rafaelromao/suspender/internal/service"
)

// version is the build version; override it at build time with
// -ldflags "-X main.version=v1.2.3".
var version = "dev"

const (
	// collectTimeout bounds a single non-input detector collection round so
	// that a stuck MPRIS or audio scan cannot block the daemon or check.
	collectTimeout = 15 * time.Second
	// suspendTimeout bounds the systemctl suspend invocation.
	suspendTimeout = 30 * time.Second
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

const usageText = `usage: suspender <command> [flags]

Commands:
  run                 run the idle-suspend daemon (default command)
  check               run one diagnostic activity check (never suspends)
  status              show the last recorded daemon state
  service install     install the systemd user unit file
  service uninstall   remove the systemd user unit file
  version             print version information
  help                show this help

Flags for run (the default command):
  --interval dur      idle check interval (default 10m)
  --threshold n       consecutive idle checks before suspend (default 2)
  --dry-run           log the suspend decision instead of executing it
  --state-file path   state file (default engine.DefaultStatePath())

Flags for check:
  --json              print the snapshot as JSON
  --input-window dur  input monitoring window (default 300ms)

Flags for status:
  --json              print the state as JSON
  --state-file path   state file (default engine.DefaultStatePath())

Flags for service install:
  --enable            enable the unit
  --now               enable and start the unit immediately
  --unit-path path    unit file path (default service.DefaultUnitPath())
  --binary path       binary path (default: current executable)

Flags for service uninstall:
  --unit-path path    unit file path (default service.DefaultUnitPath())

Global flags:
  --version, -v       print version information
  --help, -h          show this help
`

// runCLI parses args and runs the requested command, returning the process
// exit code.
func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runDaemon(args, stdout, stderr)
	}
	switch args[0] {
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usageText)
		return 0
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "suspender %s\n", version)
		return 0
	case "run":
		return runDaemon(args[1:], stdout, stderr)
	case "check":
		return runCheck(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "service":
		return runService(args[1:], stdout, stderr)
	}
	if strings.HasPrefix(args[0], "-") {
		// Flag-only invocation: fall through to the daemon command.
		return runDaemon(args, stdout, stderr)
	}
	fmt.Fprintf(stderr, "unknown command %q\n", args[0])
	fmt.Fprintln(stderr, "run 'suspender help' for usage")
	return 2
}

// runDaemon runs the idle-suspend daemon loop. It blocks until the context is
// canceled and returns the process exit code.
func runDaemon(args []string, stdout, stderr io.Writer) int {
	var (
		interval  time.Duration
		threshold int
		dryRun    bool
		statePath string
	)
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.DurationVar(&interval, "interval", 10*time.Minute, "")
	fs.IntVar(&threshold, "threshold", 2, "")
	fs.BoolVar(&dryRun, "dry-run", false, "")
	fs.StringVar(&statePath, "state-file", "", "")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "run: %v\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "run: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if interval <= 0 {
		fmt.Fprintf(stderr, "run: --interval must be positive, got %v\n", interval)
		return 2
	}
	if threshold < 1 {
		fmt.Fprintf(stderr, "run: --threshold must be >= 1, got %d\n", threshold)
		return 2
	}
	resolved := statePath
	if resolved == "" {
		var err error
		resolved, err = engine.DefaultStatePath()
		if err != nil {
			fmt.Fprintf(stderr, "run: resolve state path: %v\n", err)
			return 2
		}
	}

	lock, err := acquireLock()
	if err != nil {
		fmt.Fprintf(stderr, "run: %v\n", err)
		return 1
	}
	defer lock.Close()
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.SetPrefix("suspender: ")
	log.SetOutput(stderr)

	mon := input.New("/dev/input")
	go mon.Run(ctx)

	suspend := func(ctx context.Context) error {
		suspendCtx, cancel := context.WithTimeout(ctx, suspendTimeout)
		defer cancel()
		out, err := exec.CommandContext(suspendCtx, "systemctl", "suspend").CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemctl suspend: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	runner := &engine.Runner{
		Interval:  interval,
		Threshold: threshold,
		DryRun:    dryRun,
		StatePath: resolved,
		Input:     mon,
		Collect:   collectSnapshot,
		Suspend:   suspend,
		Logf:      func(format string, args ...any) { log.Printf(format, args...) },
	}

	log.Printf("starting: interval %v, threshold %d, dry-run %t, state file %s", interval, threshold, dryRun, resolved)
	if err := runner.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "run: %v\n", err)
		return 1
	}
	return 0
}

// acquireLock takes an exclusive lock that is stable per user, independent of
// the state file location: $XDG_RUNTIME_DIR/suspender.lock when
// XDG_RUNTIME_DIR points to an existing directory, otherwise
// <os.TempDir()>/suspender-<uid>.lock. The caller owns the returned file and
// must unlock (syscall.Flock LOCK_UN) and close it.
func acquireLock() (*os.File, error) {
	lockPath := lockPath()
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.New("another suspender instance is already running")
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	return f, nil
}

// lockPath returns the per-user lock file path. It prefers
// $XDG_RUNTIME_DIR/suspender.lock when XDG_RUNTIME_DIR is set and names an
// existing directory, and falls back to a uid-suffixed path under the system
// temporary directory otherwise.
func lockPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return filepath.Join(dir, "suspender.lock")
		}
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("suspender-%d.lock", os.Getuid()))
}

// collectSnapshot gathers non-input detector results for the given input
// result. Snapshot.Time and Snapshot.Input are filled in here (the engine
// overwrites them too, but the check command relies on this).
func collectSnapshot(ctx context.Context, in activity.DetectorResult) activity.Snapshot {
	snap := activity.Snapshot{
		Time:  time.Now(),
		Input: in,
	}
	checkCtx, cancel := context.WithTimeout(ctx, collectTimeout)
	defer cancel()
	procs, err := detect.ReadProcesses("/proc", uint32(os.Getuid()))
	if err != nil {
		detail := "process scan unavailable: " + err.Error()
		snap.OpenCode = activity.DetectorResult{Active: true, Detail: detail}
		snap.Claude = activity.DetectorResult{Active: true, Detail: detail}
		snap.Sandman = activity.DetectorResult{Active: true, Detail: detail}
	} else {
		_, snap.Claude, snap.Sandman = detect.ClassifyProcesses(procs)
		snap.OpenCode = detect.OpenCodeDetector{}.Check(checkCtx, procs)
		snap.Sandman = detect.GateSandmanOnOpenCode(snap.Sandman, snap.OpenCode)
	}
	snap.Audio, snap.Video = detect.MediaDetector{}.Check(checkCtx)
	return snap
}

// runCheck runs one diagnostic activity check and prints the snapshot. It
// never writes state and never suspends.
func runCheck(args []string, stdout, stderr io.Writer) int {
	var (
		jsonOut     bool
		inputWindow time.Duration
	)
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&jsonOut, "json", false, "")
	fs.DurationVar(&inputWindow, "input-window", 300*time.Millisecond, "")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "check: %v\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "check: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if inputWindow <= 0 {
		fmt.Fprintf(stderr, "check: --input-window must be positive, got %v\n", inputWindow)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mon := input.New("/dev/input")
	go mon.Run(ctx)

	// Wait for the input window, then take the snapshot.
	timer := time.NewTimer(inputWindow)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return 0
	case <-timer.C:
	}

	in := mon.Take(time.Now())
	if !in.Active && in.Detail == "" {
		in.Detail = "no input events during " + inputWindow.String()
	}
	snap := collectSnapshot(ctx, in)
	if err := printSnapshot(stdout, snap, jsonOut); err != nil {
		fmt.Fprintf(stderr, "check: %v\n", err)
		return 1
	}
	return 0
}

// runStatus prints the last recorded daemon state, as JSON with --json or in
// a human-readable form otherwise.
func runStatus(args []string, stdout, stderr io.Writer) int {
	var (
		jsonOut   bool
		statePath string
	)
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&jsonOut, "json", false, "")
	fs.StringVar(&statePath, "state-file", "", "")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "status: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	resolved := statePath
	if resolved == "" {
		var err error
		resolved, err = engine.DefaultStatePath()
		if err != nil {
			fmt.Fprintf(stderr, "status: resolve state path: %v\n", err)
			return 2
		}
	}

	st, err := engine.LoadState(resolved)
	if err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return 1
	}
	if st == nil {
		if jsonOut {
			// Emit valid JSON so machine consumers can decode null.
			fmt.Fprintln(stdout, "null")
		} else {
			fmt.Fprintln(stdout, "no state recorded")
		}
		return 0
	}

	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(st); err != nil {
			fmt.Fprintf(stderr, "status: %v\n", err)
			return 1
		}
		return 0
	}
	writeStatus(stdout, st)
	return 0
}

// writeStatus prints the human-readable daemon status.
func writeStatus(w io.Writer, st *engine.State) {
	fmt.Fprintf(w, "Updated: %s\n", st.UpdatedAt.Local().Format(time.RFC3339))
	if !st.NextCheckAt.IsZero() {
		fmt.Fprintf(w, "Next check: %s\n", st.NextCheckAt.Local().Format(time.RFC3339))
	}
	fmt.Fprintf(w, "Consecutive idle: %d/%d\n", st.ConsecutiveIdle, st.Threshold)
	if len(st.LastReasons) > 0 {
		fmt.Fprintf(w, "Last result: ACTIVE (%s)\n", strings.Join(st.LastReasons, ", "))
	} else {
		fmt.Fprintf(w, "Last result: IDLE\n")
	}
	fmt.Fprintf(w, "Dry run: %s\n", yesNo(st.DryRun))
	if st.WouldSuspend {
		fmt.Fprintf(w, "Would suspend: yes\n")
	}
	if st.SuspendedAt != nil {
		fmt.Fprintf(w, "Suspended at: %s\n", st.SuspendedAt.Local().Format(time.RFC3339))
	}
	if st.LastError != "" {
		fmt.Fprintf(w, "Last error: %s\n", st.LastError)
	}
	if st.LastSnapshot != nil {
		fmt.Fprintln(w)
		writeSnapshotTable(w, *st.LastSnapshot)
	}
}

// writeSnapshotTable prints the detector snapshot as a table followed by the
// aggregated result line.
func writeSnapshotTable(w io.Writer, snap activity.Snapshot) {
	tw := tabwriter.NewWriter(w, 2, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "DETECTOR\tACTIVE\tDETAIL")
	rows := []struct {
		name string
		res  activity.DetectorResult
	}{
		{"input", snap.Input},
		{"audio", snap.Audio},
		{"video", snap.Video},
		{"opencode", snap.OpenCode},
		{"claude", snap.Claude},
		{"sandman", snap.Sandman},
	}
	for _, row := range rows {
		detail := row.res.Detail
		if detail == "" {
			detail = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", row.name, yesNo(row.res.Active), detail)
	}
	tw.Flush()
	reasons := snap.Reasons()
	if len(reasons) > 0 {
		fmt.Fprintf(w, "result: ACTIVE (%s)\n", strings.Join(reasons, ", "))
	} else {
		fmt.Fprintf(w, "result: IDLE\n")
	}
}

// printSnapshot prints the snapshot as JSON (indented, trailing newline) or
// as the detector table.
func printSnapshot(w io.Writer, snap activity.Snapshot, jsonOut bool) error {
	if jsonOut {
		data, err := json.MarshalIndent(snap, "", "  ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
		_, err = w.Write(data)
		return err
	}
	writeSnapshotTable(w, snap)
	return nil
}

// runService installs or removes the systemd user unit file.
func runService(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintf(stderr, "service: missing subcommand (install or uninstall)\n")
		fmt.Fprintln(stderr, "run 'suspender help' for usage")
		return 2
	}
	switch args[0] {
	case "install":
		var (
			enable   bool
			now      bool
			unitPath string
			binary   string
		)
		fs := flag.NewFlagSet("service install", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.BoolVar(&enable, "enable", false, "")
		fs.BoolVar(&now, "now", false, "")
		fs.StringVar(&unitPath, "unit-path", "", "")
		fs.StringVar(&binary, "binary", "", "")
		if err := fs.Parse(args[1:]); err != nil {
			fmt.Fprintf(stderr, "service install: %v\n", err)
			return 2
		}
		if fs.NArg() > 0 {
			fmt.Fprintf(stderr, "service install: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
			return 2
		}
		unit := unitPath
		if unit == "" {
			var err error
			unit, err = service.DefaultUnitPath()
			if err != nil {
				fmt.Fprintf(stderr, "service install: resolve unit path: %v\n", err)
				return 2
			}
		}
		bin := binary
		if bin == "" {
			bin = executablePath()
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := service.Install(ctx, bin, unit, enable, now, service.ExecRunner{}); err != nil {
			fmt.Fprintf(stderr, "service install: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "installed %s\n", unit)
		return 0
	case "uninstall":
		var unitPath string
		fs := flag.NewFlagSet("service uninstall", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.StringVar(&unitPath, "unit-path", "", "")
		if err := fs.Parse(args[1:]); err != nil {
			fmt.Fprintf(stderr, "service uninstall: %v\n", err)
			return 2
		}
		if fs.NArg() > 0 {
			fmt.Fprintf(stderr, "service uninstall: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
			return 2
		}
		unit := unitPath
		if unit == "" {
			var err error
			unit, err = service.DefaultUnitPath()
			if err != nil {
				fmt.Fprintf(stderr, "service uninstall: resolve unit path: %v\n", err)
				return 2
			}
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := service.Uninstall(ctx, unit, service.ExecRunner{}); err != nil {
			fmt.Fprintf(stderr, "service uninstall: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "uninstalled %s\n", unit)
		return 0
	default:
		fmt.Fprintf(stderr, "service: unknown subcommand %q\n", args[0])
		fmt.Fprintln(stderr, "run 'suspender help' for usage")
		return 2
	}
}

// executablePath returns the absolute path of the running executable,
// resolving symlinks when possible.
func executablePath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved
	}
	return exe
}

// yesNo formats a boolean as "yes" or "no".
func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
