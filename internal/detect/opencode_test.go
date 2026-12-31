package detect

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeService writes a service.json with the given URL and password into
// dir, as the OpenCode background server does.
func writeService(t *testing.T, dir, url, password string) {
	t.Helper()
	body := fmt.Sprintf(`{"url":%q,"password":%q,"extra":"ignored"}`, url, password)
	if err := os.WriteFile(filepath.Join(dir, "service.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// testServer starts a loopback server whose handler serves the given body
// and records the requests it saw.
func testServer(t *testing.T, status int, body string) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var reqs []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, r.Clone(r.Context()))
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs
}

const testPassword = "s3cr3t-service-password"

func TestOpenCodeDetectorTUIIdle(t *testing.T) {
	srv, _ := testServer(t, http.StatusOK, `{"data":{}}`)
	dir := t.TempDir()
	writeService(t, dir, srv.URL, testPassword)

	d := OpenCodeDetector{StateDir: dir}
	procs := []Process{
		{PID: 1, Cmdline: []string{"opencode"}},
		{PID: 2, Cmdline: []string{"opencode", "--continue"}},
		{PID: 3, Cmdline: []string{"bun", "/opt/opencode/bin/opencode", "--continue"}},
	}
	got := d.Check(context.Background(), procs)
	if got.Active {
		t.Errorf("idle TUI should be inactive: %+v", got)
	}
	if got.Detail != "opencode open, no active agent session" {
		t.Errorf("detail = %q, want %q", got.Detail, "opencode open, no active agent session")
	}
}

func TestOpenCodeDetectorTUIActiveSession(t *testing.T) {
	srv, _ := testServer(t, http.StatusOK, `{"data":{"ses_1":{"type":"running"}}}`)
	dir := t.TempDir()
	writeService(t, dir, srv.URL, testPassword)

	d := OpenCodeDetector{StateDir: dir}
	got := d.Check(context.Background(), []Process{{PID: 1, Cmdline: []string{"opencode"}}})
	if !got.Active {
		t.Fatalf("active session should be active: %+v", got)
	}
	if !strings.Contains(got.Detail, "opencode agent running") {
		t.Errorf("detail should report the agent: %q", got.Detail)
	}
	if !strings.Contains(got.Detail, "1 active session") {
		t.Errorf("detail should report the count: %q", got.Detail)
	}
	if strings.Contains(got.Detail, "ses_1") {
		t.Errorf("detail must not include session ids: %q", got.Detail)
	}
}

func TestOpenCodeDetectorServiceProcessActive(t *testing.T) {
	srv, _ := testServer(t, http.StatusOK, `{"data":{"ses_1":{"type":"running"},"ses_2":{"type":"running"}}}`)
	dir := t.TempDir()
	writeService(t, dir, srv.URL, testPassword)

	d := OpenCodeDetector{StateDir: dir}
	procs := []Process{{PID: 6, Cmdline: []string{"/path/opencode.exe", "serve", "--service"}}}
	got := d.Check(context.Background(), procs)
	if !got.Active {
		t.Fatalf("service process with active session should be active: %+v", got)
	}
	if !strings.Contains(got.Detail, "opencode agent running") || !strings.Contains(got.Detail, "2 active session") {
		t.Errorf("detail = %q", got.Detail)
	}
}

func TestOpenCodeDetectorServiceProcessIdle(t *testing.T) {
	srv, _ := testServer(t, http.StatusOK, `{"data":{}}`)
	dir := t.TempDir()
	writeService(t, dir, srv.URL, testPassword)

	d := OpenCodeDetector{StateDir: dir}
	procs := []Process{{PID: 6, Cmdline: []string{"/path/opencode.exe", "serve", "--stdio"}}}
	got := d.Check(context.Background(), procs)
	if got.Active {
		t.Errorf("idle service process should be inactive: %+v", got)
	}
	if got.Detail != "no active opencode processes" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active opencode processes")
	}
}

func TestOpenCodeDetectorRunDoesNotQueryAPI(t *testing.T) {
	// StateDir points at a directory with no service.json: if the detector
	// queried the API it would report degraded, not the run process.
	dir := t.TempDir()
	d := OpenCodeDetector{StateDir: dir}
	got := d.Check(context.Background(), []Process{{PID: 42, Cmdline: []string{"opencode", "run", "task"}}})
	if !got.Active {
		t.Fatalf("opencode run should be active: %+v", got)
	}
	if got.Detail != "pid 42: opencode run" {
		t.Errorf("detail = %q, want %q", got.Detail, "pid 42: opencode run")
	}
}

func TestOpenCodeDetectorMissingServiceFile(t *testing.T) {
	d := OpenCodeDetector{StateDir: t.TempDir()}
	got := d.Check(context.Background(), []Process{{PID: 1, Cmdline: []string{"opencode"}}})
	if !got.Active {
		t.Fatalf("missing service.json with TUI present should be fail-safe active: %+v", got)
	}
	if !strings.Contains(got.Detail, "opencode detection degraded:") {
		t.Errorf("detail = %q, want degraded prefix", got.Detail)
	}
}

func TestOpenCodeDetectorHTTPFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"unauthorized", http.StatusUnauthorized, `{"error":"bad password"}`},
		{"server error", http.StatusInternalServerError, `boom`},
		{"malformed json", http.StatusOK, `not json`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := testServer(t, tc.status, tc.body)
			dir := t.TempDir()
			writeService(t, dir, srv.URL, testPassword)

			d := OpenCodeDetector{StateDir: dir}
			got := d.Check(context.Background(), []Process{{PID: 1, Cmdline: []string{"opencode"}}})
			if !got.Active {
				t.Fatalf("%s should be fail-safe active: %+v", tc.name, got)
			}
			if !strings.Contains(got.Detail, "opencode detection degraded:") {
				t.Errorf("%s detail = %q, want degraded prefix", tc.name, got.Detail)
			}
			if strings.Contains(got.Detail, testPassword) {
				t.Errorf("%s detail leaks the service password: %q", tc.name, got.Detail)
			}
		})
	}
}

func TestOpenCodeDetectorWrongPassword(t *testing.T) {
	// Server only accepts the correct password; service.json holds a stale
	// one, so the API answers 401.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "correct-password" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":{}}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	writeService(t, dir, srv.URL, "stale-wrong-password")
	d := OpenCodeDetector{StateDir: dir}
	got := d.Check(context.Background(), []Process{{PID: 1, Cmdline: []string{"opencode"}}})
	if !got.Active {
		t.Fatalf("401 should be fail-safe active: %+v", got)
	}
	if !strings.Contains(got.Detail, "opencode detection degraded:") {
		t.Errorf("detail = %q, want degraded prefix", got.Detail)
	}
	if strings.Contains(got.Detail, "stale-wrong-password") || strings.Contains(got.Detail, "correct-password") {
		t.Errorf("detail leaks passwords: %q", got.Detail)
	}
}

func TestOpenCodeDetectorConnectionRefused(t *testing.T) {
	// Start a server, note its URL, then close it: the detector must fail
	// safe while a service process is present.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	dir := t.TempDir()
	writeService(t, dir, url, testPassword)
	d := OpenCodeDetector{StateDir: dir}
	got := d.Check(context.Background(), []Process{
		{PID: 6, Cmdline: []string{"/path/opencode.exe", "serve", "--service"}},
	})
	if !got.Active {
		t.Fatalf("closed server with service process should be fail-safe active: %+v", got)
	}
	if !strings.Contains(got.Detail, "opencode detection degraded:") {
		t.Errorf("detail = %q, want degraded prefix", got.Detail)
	}
}

func TestOpenCodeDetectorNoProcessesIgnoresStaleState(t *testing.T) {
	// Point service.json at a closed server: if the detector queried it,
	// the result would be degraded active instead of inactive.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("detector queried the API with no OpenCode processes")
	}))
	url := srv.URL
	srv.Close()

	dir := t.TempDir()
	writeService(t, dir, url, testPassword)
	d := OpenCodeDetector{StateDir: dir}
	got := d.Check(context.Background(), nil)
	if got.Active {
		t.Errorf("no OpenCode processes should be inactive: %+v", got)
	}
	if got.Detail != "no active opencode processes" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active opencode processes")
	}
}

func TestOpenCodeDetectorRequestShape(t *testing.T) {
	srv, reqs := testServer(t, http.StatusOK, `{"data":{}}`)
	dir := t.TempDir()
	writeService(t, dir, srv.URL+"/", testPassword) // trailing slash must be trimmed

	d := OpenCodeDetector{StateDir: dir}
	got := d.Check(context.Background(), []Process{{PID: 1, Cmdline: []string{"opencode"}}})
	if got.Active {
		t.Fatalf("expected inactive: %+v", got)
	}
	if len(*reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(*reqs))
	}
	r := (*reqs)[0]
	if r.Method != http.MethodGet {
		t.Errorf("method = %q, want GET", r.Method)
	}
	if r.URL.Path != "/api/session/active" {
		t.Errorf("path = %q, want /api/session/active", r.URL.Path)
	}
	if user, pass, ok := r.BasicAuth(); !ok || user != "opencode" || pass != testPassword {
		t.Errorf("BasicAuth = (%q, %q, %v), want (opencode, %q, true)", user, pass, ok, testPassword)
	}
	if accept := r.Header.Get("Accept"); accept != "application/json" {
		t.Errorf("Accept = %q, want application/json", accept)
	}
}

func TestOpenCodeDetectorDefaultStateDir(t *testing.T) {
	srv, _ := testServer(t, http.StatusOK, `{"data":{"ses_1":{}}}`)
	dir := t.TempDir()
	// XDG_STATE_HOME/opencode is the default state directory.
	stateDir := filepath.Join(dir, "opencode")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeService(t, stateDir, srv.URL, testPassword)
	t.Setenv("XDG_STATE_HOME", dir)

	d := OpenCodeDetector{}
	got := d.Check(context.Background(), []Process{{PID: 1, Cmdline: []string{"opencode"}}})
	if !got.Active {
		t.Fatalf("XDG_STATE_HOME service.json should be used: %+v", got)
	}
	if !strings.Contains(got.Detail, "opencode agent running") {
		t.Errorf("detail = %q", got.Detail)
	}
}
