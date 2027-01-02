// Package detect detects activity by inspecting running processes.
package detect

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/rafaelromao/suspender/internal/activity"
)

// Process is a single process entry read from procfs.
type Process struct {
	PID     int
	UID     uint32
	Cmdline []string
	Comm    string
}

// ReadProcesses scans procRoot (use "/proc" in production) for numeric PID
// directories and returns the processes owned by uid, sorted by PID.
// Processes whose directory vanished, whose cmdline is unreadable or empty
// (kernel threads) and processes owned by other users are skipped.
func ReadProcesses(procRoot string, uid uint32) ([]Process, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	procs := make([]Process, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // not a numeric PID directory
		}
		dir := filepath.Join(procRoot, e.Name())
		var st syscall.Stat_t
		if err := syscall.Stat(dir, &st); err != nil {
			continue // vanished before we could stat it
		}
		if uint32(st.Uid) != uid {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil {
			continue // vanished before we could read cmdline
		}
		cmdline := splitCmdline(raw)
		if len(cmdline) == 0 {
			continue // kernel thread or unreadable cmdline
		}
		comm := ""
		if b, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil {
			comm = strings.TrimSpace(string(b))
		}
		procs = append(procs, Process{
			PID:     pid,
			UID:     uint32(st.Uid),
			Cmdline: cmdline,
			Comm:    comm,
		})
	}
	sort.Slice(procs, func(i, j int) bool { return procs[i].PID < procs[j].PID })
	return procs, nil
}

// splitCmdline splits NUL-separated argv bytes, ignoring the trailing NUL and
// any empty entries.
func splitCmdline(raw []byte) []string {
	fields := strings.Split(string(raw), "\x00")
	args := make([]string, 0, len(fields))
	for _, f := range fields {
		if f != "" {
			args = append(args, f)
		}
	}
	return args
}

// match is a process that counts as an active session for one detector,
// together with the safe label rendered in detector details.
type match struct {
	pid  int
	name string // effective command basename: opencode, claude or sandman
	run  bool   // recognized active `run` subcommand
}

// label renders the safe detail label for a match: the effective basename,
// plus " run" when an active `run` subcommand was recognized. It never
// includes flags, prompts or other command-line arguments.
func (m match) label() string {
	if m.run {
		return m.name + " run"
	}
	return m.name
}

// interpreterBasenames is the set of argv0 basenames whose first non-flag
// argument may be a script launching one of the tracked clients.
var interpreterBasenames = map[string]bool{
	"node": true, "nodejs": true, "bun": true, "deno": true,
	"python": true, "python3": true,
}

// resolveCommand inspects argv and returns the effective command basename
// (opencode, claude or sandman) and its display name together with the
// arguments following them. Direct binaries are matched by their argv0
// basename; commands launched through a common interpreter are matched by
// their first non-flag script argument. ok is false when argv matches no
// tracked client.
func resolveCommand(argv []string) (name, display string, args []string, ok bool) {
	if len(argv) == 0 {
		return "", "", nil, false
	}
	base := path.Base(argv[0])
	if !interpreterBasenames[base] {
		switch base {
		case "opencode", "opencode.exe":
			return "opencode", base, argv[1:], true
		case "claude", "claude.exe", "claude-code":
			return "claude", base, argv[1:], true
		case "sandman":
			return "sandman", base, argv[1:], true
		}
		return "", "", nil, false
	}
	// Interpreter launcher: the first non-flag argument is the script.
	i := 1
	for ; i < len(argv) && strings.HasPrefix(argv[i], "-"); i++ {
	}
	if i >= len(argv) {
		return "", "", nil, false
	}
	name, ok = scriptClient(argv[i])
	if !ok {
		return "", "", nil, false
	}
	return name, name, argv[i+1:], true
}

// scriptClient maps a script path to the tracked client it launches, or
// reports that it launches nothing tracked.
func scriptClient(script string) (string, bool) {
	lower := strings.ToLower(script)
	switch path.Base(lower) {
	case "opencode", "opencode.exe":
		return "opencode", true
	case "claude", "claude.exe", "claude-code":
		return "claude", true
	case "sandman":
		return "sandman", true
	}
	if strings.Contains(lower, "@opencode/cli") {
		return "opencode", true
	}
	if strings.Contains(lower, "@anthropic-ai/claude-code") {
		return "claude", true
	}
	return "", false
}

// ClassifyProcesses inspects the argv of the given processes (already
// filtered by UID in production) and reports whether OpenCode, Claude or
// Sandman sessions are running. For OpenCode only foreground `run`
// invocations count here: an interactive TUI session alone is not active
// (OpenCodeDetector confirms TUI activity via the local server API).
func ClassifyProcesses(procs []Process) (openCode, claude, sandman activity.DetectorResult) {
	runs, _, _ := classifyOpenCode(procs)
	var claudeMatches, sandmanMatches []match
	for _, proc := range procs {
		name, display, args, ok := resolveCommand(proc.Cmdline)
		if !ok {
			continue
		}
		switch name {
		case "claude":
			if isInteractiveClaude(proc.Cmdline, args) {
				claudeMatches = append(claudeMatches, match{pid: proc.PID, name: display})
			}
		case "sandman":
			if isSandmanRun(args) {
				sandmanMatches = append(sandmanMatches, match{pid: proc.PID, name: display, run: true})
			}
		}
	}
	return result("opencode", runs),
		result("claude", claudeMatches),
		result("sandman", sandmanMatches)
}

// classifyOpenCode inspects the given processes and separates OpenCode
// processes into foreground `run` invocations, interactive TUI sessions and
// the background server process. Other excluded info invocations are ignored.
func classifyOpenCode(procs []Process) (runs, tuis []match, service bool) {
	for _, proc := range procs {
		name, display, args, ok := resolveCommand(proc.Cmdline)
		if !ok || name != "opencode" {
			continue
		}
		if isInteractiveOpenCode(args) {
			if isOpenCodeRun(args) {
				runs = append(runs, match{pid: proc.PID, name: display, run: true})
			} else {
				tuis = append(tuis, match{pid: proc.PID, name: display})
			}
		} else if isOpenCodeServe(args) {
			service = true
		}
	}
	return runs, tuis, service
}

// isInteractiveOpenCode reports whether argv describes a foreground
// interactive OpenCode session rather than a background service or an info
// invocation.
func isInteractiveOpenCode(args []string) bool {
	for _, a := range args {
		switch a {
		case "--service", "--stdio", "--version", "-v", "--help", "-h", "--completions":
			return false
		case "run":
			return true // e.g. `opencode run --format json ...`
		}
	}
	// First non-flag positional decides; known non-interactive subcommands
	// deactivate, anything else (or nothing) is treated as the TUI.
	nonInteractiveSubcommands := map[string]bool{
		"serve": true, "api": true, "auth": true, "models": true,
		"mcp": true, "plugin": true, "upgrade": true, "update": true,
		"uninstall": true, "debug": true, "completion": true,
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		return !nonInteractiveSubcommands[a]
	}
	return true
}

// isInteractiveClaude reports whether argv describes a foreground Claude
// session rather than an info invocation or an MCP server helper.
func isInteractiveClaude(argv, args []string) bool {
	for _, a := range args {
		switch a {
		case "--claude-in-chrome-mcp", "--version", "-v", "--help", "-h":
			return false
		}
	}
	// Adjacent `mcp serve` tokens identify the MCP server helper.
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "mcp" && argv[i+1] == "serve" {
			return false
		}
	}
	return true
}

// isSandmanRun reports whether argv is a `sandman run` invocation, ignoring
// leading flags. `sandman review` is a persistent polling daemon and must not
// count as an active run.
func isSandmanRun(args []string) bool {
	for _, a := range args {
		switch a {
		case "--help", "-h", "--version", "-v":
			return false
		}
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a == "run"
	}
	return false
}

// isOpenCodeRun reports whether args invoke the `run` subcommand: ignoring
// arguments that begin with `-`, the first positional token must be `run`.
// A literal "run" appearing later (e.g. inside a prompt) does not count.
func isOpenCodeRun(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a == "run"
	}
	return false
}

// isOpenCodeServe reports whether args contain the `serve` subcommand
// (e.g. `serve --service` or `serve --stdio`), which runs the background
// OpenCode server.
func isOpenCodeServe(args []string) bool {
	for _, a := range args {
		if a == "serve" {
			return true
		}
	}
	return false
}

// GateSandmanOnOpenCode applies the Sandman activity rule: a `sandman run`
// process only counts as activity while an OpenCode session is actively
// working. A run with no active OpenCode session is reported inactive so it
// cannot keep the machine awake — the same rule reviewer runs already follow,
// since reviewer agents are detected via their OpenCode/Claude child
// processes. The OpenCode result is the authority on whether a session is
// active (including fail-safe degraded states).
func GateSandmanOnOpenCode(sandman, openCode activity.DetectorResult) activity.DetectorResult {
	if !openCode.Active && sandman.Active {
		return activity.DetectorResult{Detail: "sandman run without active opencode session"}
	}
	return sandman
}

// result builds a DetectorResult for the given detector from its matching
// processes. Details list at most three safe labels and never include
// command-line arguments, prompts or credentials.
func result(name string, matches []match) activity.DetectorResult {
	if len(matches) == 0 {
		return activity.DetectorResult{
			Active: false,
			Detail: "no active " + name + " processes",
		}
	}
	parts := make([]string, 0, len(matches)+1)
	for i, m := range matches {
		if i == 3 {
			parts = append(parts, fmt.Sprintf(" (+%d more)", len(matches)-3))
			break
		}
		parts = append(parts, fmt.Sprintf("pid %d: %s", m.pid, m.label()))
	}
	return activity.DetectorResult{Active: true, Detail: strings.Join(parts, "; ")}
}
