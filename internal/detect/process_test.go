package detect

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rafaelromao/suspender/internal/activity"
)

func p(pid int, args ...string) Process {
	return Process{PID: pid, UID: uint32(os.Getuid()), Cmdline: args, Comm: filepath.Base(args[0])}
}

func TestClassifyProcesses(t *testing.T) {
	tests := []struct {
		name             string
		procs            []Process
		openCode, claude bool
		sandman          bool
	}{
		// OpenCode: active (foreground `run` invocations only; TUI sessions
		// are confirmed by OpenCodeDetector via the server API).
		{"opencode run task", []Process{p(2, "opencode", "run", "task")}, true, false, false},
		{"opencode run with flags", []Process{p(3, "opencode", "run", "--format", "json", "hello")}, true, false, false},
		// OpenCode: interactive TUI sessions are not process-active.
		{"opencode bare exe", []Process{p(1, "/path/opencode.exe")}, false, false, false},
		{"opencode interactive flags", []Process{p(4, "opencode", "--continue")}, false, false, false},
		{"opencode directory arg", []Process{p(5, "opencode", "/some/dir")}, false, false, false},
		{"opencode prompt mentioning run", []Process{p(53, "opencode", "run the tests for me")}, false, false, false},
		// OpenCode: excluded service/info invocations.
		{"opencode serve --service", []Process{p(6, "/path/opencode.exe", "serve", "--service")}, false, false, false},
		{"opencode serve --stdio", []Process{p(7, "/path/opencode.exe", "serve", "--stdio", "--port", "0")}, false, false, false},
		{"opencode models", []Process{p(8, "opencode", "models")}, false, false, false},
		{"opencode version", []Process{p(9, "opencode", "--version")}, false, false, false},
		{"opencode help", []Process{p(10, "opencode", "-h")}, false, false, false},
		{"opencode completions", []Process{p(11, "opencode", "--completions", "bash")}, false, false, false},
		// OpenCode: wrong names.
		{"opencode-pty is not opencode", []Process{p(12, "opencode-pty")}, false, false, false},
		{"opencode-server is not opencode", []Process{p(13, "opencode-server")}, false, false, false},
		// Claude: active.
		{"claude interactive", []Process{p(20, "claude")}, false, true, false},
		{"claude exe", []Process{p(21, "claude.exe", "--print")}, false, true, false},
		{"claude-code", []Process{p(22, "claude-code", "--output-format", "stream-json")}, false, true, false},
		// Claude: excluded.
		{"claude chrome mcp", []Process{p(23, "claude", "--claude-in-chrome-mcp")}, false, false, false},
		{"claude version", []Process{p(24, "claude", "--version")}, false, false, false},
		{"claude mcp serve adjacent", []Process{p(25, "claude", "mcp", "serve")}, false, false, false},
		// Claude: wrong names.
		{"claude-replay is not claude", []Process{p(26, "claude-replay")}, false, false, false},
		{"claude-helper is not claude", []Process{p(27, "claude-helper")}, false, false, false},
		// Interpreter-launched clients: active.
		{"node opencode.exe run", []Process{p(60, "node", "/home/u/.opencode/bin/opencode.exe", "run", "task")}, true, false, false},
		{"node opencode.exe with flag", []Process{p(61, "node", "--inspect", "/home/u/.opencode/bin/opencode.exe", "run", "task")}, true, false, false},
		{"node @opencode/cli package", []Process{p(62, "node", "/usr/lib/node_modules/@opencode/cli/bin/opencode", "run", "task")}, true, false, false},
		{"bun opencode", []Process{p(63, "bun", "/opt/opencode/bin/opencode", "--continue")}, false, false, false},
		{"node claude-code script", []Process{p(64, "node", "/usr/local/lib/claude-code", "--print")}, false, true, false},
		{"node @anthropic-ai/claude-code package", []Process{p(65, "node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js", "--print")}, false, true, false},
		{"python3 sandman run", []Process{p(66, "python3", "/opt/sandman/sandman", "run", "1")}, false, false, true},
		// Interpreter-launched clients: inactive.
		{"node opencode.exe serve --service", []Process{p(67, "node", "/home/u/.opencode/bin/opencode.exe", "serve", "--service")}, false, false, false},
		{"node claude-code mcp serve", []Process{p(68, "node", "/home/u/.npm-global/lib/node_modules/@anthropic-ai/claude-code/cli.js", "mcp", "serve")}, false, false, false},
		{"python3 sandman review", []Process{p(69, "python3", "/opt/sandman/sandman", "review")}, false, false, false},
		{"bash -c opencode run is not matched", []Process{p(70, "bash", "-c", "opencode run")}, false, false, false},
		{"node unrelated script", []Process{p(71, "node", "app.js")}, false, false, false},
		{"node interpreter without script", []Process{p(72, "node")}, false, false, false},
		// Sandman: active (only `run`; review is a persistent daemon).
		{"sandman run", []Process{p(30, "sandman", "run", "494", "--base-branch", "x")}, false, false, true},
		// Sandman: inactive.
		{"sandman review daemon", []Process{p(31, "sandman", "review")}, false, false, false},
		{"sandman review flags", []Process{p(37, "sandman", "review", "--interval", "5s")}, false, false, false},
		{"sandman status", []Process{p(32, "sandman", "status")}, false, false, false},
		{"sandman portal", []Process{p(33, "sandman", "portal")}, false, false, false},
		{"sandman history", []Process{p(34, "sandman", "history")}, false, false, false},
		{"sandman run --help", []Process{p(35, "sandman", "run", "--help")}, false, false, false},
		{"sandman no positional", []Process{p(36, "sandman")}, false, false, false},
		// Mixed: one process can match nothing, and multiple procs per detector.
		// The sandman review daemon does not count, the run does.
		{"mixed", []Process{
			p(40, "opencode", "run", "task"),
			p(41, "claude"),
			p(42, "sandman", "run", "494"),
			p(43, "vim", "main.go"),
			p(52, "sandman", "review"),
		}, true, true, true},
		{"nothing relevant", []Process{p(50, "vim", "main.go"), p(51, "bash")}, false, false, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			openCode, claude, sandman := ClassifyProcesses(tc.procs)
			if openCode.Active != tc.openCode {
				t.Errorf("openCode.Active = %v, want %v (detail %q)", openCode.Active, tc.openCode, openCode.Detail)
			}
			if claude.Active != tc.claude {
				t.Errorf("claude.Active = %v, want %v (detail %q)", claude.Active, tc.claude, claude.Detail)
			}
			if sandman.Active != tc.sandman {
				t.Errorf("sandman.Active = %v, want %v (detail %q)", sandman.Active, tc.sandman, sandman.Detail)
			}
			// Inactive results must not claim activity in their detail either.
			if !openCode.Active && strings.Contains(openCode.Detail, "pid ") {
				t.Errorf("inactive openCode detail should not list processes: %q", openCode.Detail)
			}
		})
	}
}

func TestClassifyProcessesDetail(t *testing.T) {
	procs := []Process{
		{PID: 42, Cmdline: []string{"opencode", "run", "task"}},
		{PID: 99, Cmdline: []string{"claude"}},
	}
	openCode, claude, _ := ClassifyProcesses(procs)
	if !openCode.Active {
		t.Fatalf("openCode should be active")
	}
	if !strings.Contains(openCode.Detail, "pid 42") {
		t.Errorf("openCode detail should contain matching pid: %q", openCode.Detail)
	}
	if !strings.Contains(openCode.Detail, "opencode run") {
		t.Errorf("openCode detail should contain safe label: %q", openCode.Detail)
	}
	if strings.Contains(openCode.Detail, "task") {
		t.Errorf("openCode detail must not include command arguments: %q", openCode.Detail)
	}
	if strings.Contains(openCode.Detail, "pid 99") {
		t.Errorf("openCode detail must not contain nonmatching pid: %q", openCode.Detail)
	}
	if !claude.Active {
		t.Fatalf("claude should be active")
	}
	if !strings.Contains(claude.Detail, "pid 99") {
		t.Errorf("claude detail should contain matching pid: %q", claude.Detail)
	}
	if strings.Contains(claude.Detail, "pid 42") {
		t.Errorf("claude detail must not contain nonmatching pid: %q", claude.Detail)
	}
}

func TestClassifyProcessesDetailIsSafe(t *testing.T) {
	secret := "fix the bug with token sk-ant-secret-123"
	procs := []Process{
		{PID: 7, Cmdline: []string{"opencode", "run", secret}},
		{PID: 8, Cmdline: []string{"claude", "--api-key", "sk-live-abc"}},
		{PID: 9, Cmdline: []string{"sandman", "run", "494", "--issue", secret}},
	}
	openCode, claude, sandman := ClassifyProcesses(procs)
	for name, d := range map[string]activity.DetectorResult{
		"openCode": openCode, "claude": claude, "sandman": sandman,
	} {
		if !d.Active {
			t.Fatalf("%s should be active", name)
		}
		if strings.Contains(d.Detail, secret) || strings.Contains(d.Detail, "sk-") {
			t.Errorf("%s detail leaks sensitive content: %q", name, d.Detail)
		}
	}
	if openCode.Detail != "pid 7: opencode run" {
		t.Errorf("openCode detail = %q, want %q", openCode.Detail, "pid 7: opencode run")
	}
	if claude.Detail != "pid 8: claude" {
		t.Errorf("claude detail = %q, want %q", claude.Detail, "pid 8: claude")
	}
	if sandman.Detail != "pid 9: sandman run" {
		t.Errorf("sandman detail = %q, want %q", sandman.Detail, "pid 9: sandman run")
	}
}

func TestClassifyProcessesDetailMoreThanThree(t *testing.T) {
	procs := []Process{
		{PID: 1, Cmdline: []string{"opencode", "run", "a"}},
		{PID: 2, Cmdline: []string{"opencode", "run", "b"}},
		{PID: 3, Cmdline: []string{"opencode", "run", "c"}},
		{PID: 4, Cmdline: []string{"opencode", "run", "d"}},
	}
	openCode, _, _ := ClassifyProcesses(procs)
	if !openCode.Active {
		t.Fatalf("openCode should be active")
	}
	if !strings.Contains(openCode.Detail, "(+1 more)") {
		t.Errorf("detail should note extra matches: %q", openCode.Detail)
	}
	if strings.Contains(openCode.Detail, "pid 4:") {
		t.Errorf("only 3 matches should be listed: %q", openCode.Detail)
	}
}

func TestClassifyProcessesInactiveDetail(t *testing.T) {
	openCode, claude, sandman := ClassifyProcesses(nil)
	for name, d := range map[string]activity.DetectorResult{
		"openCode": openCode, "claude": claude, "sandman": sandman,
	} {
		if d.Active {
			t.Errorf("%s should be inactive for empty input", name)
		}
		if d.Detail == "" {
			t.Errorf("%s inactive detail should explain absence: %q", name, d.Detail)
		}
	}
}

func TestClassifyProcessesTUIOnlyInactive(t *testing.T) {
	procs := []Process{
		{PID: 1, Cmdline: []string{"opencode"}},
		{PID: 2, Cmdline: []string{"opencode", "--continue"}},
		{PID: 3, Cmdline: []string{"bun", "/opt/opencode/bin/opencode"}},
		{PID: 4, Cmdline: []string{"opencode.exe", "serve", "--service"}},
	}
	openCode, _, _ := ClassifyProcesses(procs)
	if openCode.Active {
		t.Errorf("TUI-only processes should be inactive: %+v", openCode)
	}
	if openCode.Detail != "no active opencode processes" {
		t.Errorf("detail = %q, want %q", openCode.Detail, "no active opencode processes")
	}
}

func TestIsOpenCodeRun(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{[]string{"run"}, true},
		{[]string{"run", "task"}, true},
		{[]string{"run", "--format", "json", "hello"}, true},
		// `json` is the value of --format: the first positional token.
		{[]string{"--format", "json", "run", "hello"}, false},
		{[]string{"-v"}, false},
		{nil, false},
		{[]string{"fix the run bug"}, false},
		{[]string{"--continue"}, false},
		{[]string{"serve", "--service"}, false},
	}
	for _, tc := range tests {
		if got := isOpenCodeRun(tc.args); got != tc.want {
			t.Errorf("isOpenCodeRun(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestIsOpenCodeServe(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{[]string{"serve", "--service"}, true},
		{[]string{"serve", "--stdio", "--port", "0"}, true},
		{[]string{"--service"}, false},
		{[]string{"models"}, false},
		{nil, false},
	}
	for _, tc := range tests {
		if got := isOpenCodeServe(tc.args); got != tc.want {
			t.Errorf("isOpenCodeServe(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func writeProc(t *testing.T, root, pid string, cmdline []string, comm string) {
	t.Helper()
	dir := filepath.Join(root, pid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	for _, a := range cmdline {
		buf.WriteString(a)
		buf.WriteByte(0)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(buf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if comm != "" {
		if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadProcesses(t *testing.T) {
	root := t.TempDir()
	uid := uint32(os.Getuid())

	// Created out of order to verify PID sorting.
	writeProc(t, root, "300", []string{"opencode", "run", "task"}, "opencode")
	writeProc(t, root, "100", []string{"claude"}, "claude")
	// Non-numeric directory: skipped.
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Empty cmdline (kernel thread): skipped.
	writeProc(t, root, "2", nil, "kthreadd")
	// Vanished process: directory exists but cmdline is gone.
	if err := os.MkdirAll(filepath.Join(root, "404"), 0o755); err != nil {
		t.Fatal(err)
	}

	procs, err := ReadProcesses(root, uid)
	if err != nil {
		t.Fatalf("ReadProcesses: %v", err)
	}
	if len(procs) != 2 {
		t.Fatalf("got %d processes, want 2: %+v", len(procs), procs)
	}
	if procs[0].PID != 100 || procs[1].PID != 300 {
		t.Errorf("processes not sorted by PID: %+v", procs)
	}
	if procs[0].UID != uid || procs[1].UID != uid {
		t.Errorf("UIDs = %d, %d; want %d", procs[0].UID, procs[1].UID, uid)
	}
	if got := procs[1].Cmdline; len(got) != 3 || got[0] != "opencode" || got[2] != "task" {
		t.Errorf("cmdline = %q, want [opencode run task]", procs[1].Cmdline)
	}
	if procs[1].Comm != "opencode" {
		t.Errorf("comm = %q, want opencode", procs[1].Comm)
	}

	// A non-matching UID yields nothing.
	none, err := ReadProcesses(root, uid+99999)
	if err != nil {
		t.Fatalf("ReadProcesses(other uid): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("expected no processes for other uid, got %+v", none)
	}

	// Missing procRoot is an error.
	if _, err := ReadProcesses(filepath.Join(root, "does-not-exist"), uid); err == nil {
		t.Error("expected error for missing procRoot")
	}
}

func TestReadProcessesPIDParsing(t *testing.T) {
	root := t.TempDir()
	// "99999999999999999999" overflows int: must be skipped, not crash.
	if err := os.MkdirAll(filepath.Join(root, "99999999999999999999"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeProc(t, root, strconv.Itoa(7), []string{"claude"}, "claude")
	procs, err := ReadProcesses(root, uint32(os.Getuid()))
	if err != nil {
		t.Fatalf("ReadProcesses: %v", err)
	}
	if len(procs) != 1 || procs[0].PID != 7 {
		t.Fatalf("got %+v, want only PID 7", procs)
	}
}
