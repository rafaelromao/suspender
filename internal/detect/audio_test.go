package detect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeRunner is a CommandRunner backed by canned results keyed by the full
// command line, recording every invocation in calls.
type fakeRunner struct {
	results map[string]fakeResult
	calls   []string
}

type fakeResult struct {
	out []byte
	err error
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	key := cmdKey(name, args...)
	f.calls = append(f.calls, key)
	if r, ok := f.results[key]; ok {
		return r.out, r.err
	}
	return nil, fmt.Errorf("unexpected command: %s", key)
}

func cmdKey(name string, args ...string) string {
	return strings.Join(append([]string{name}, args...), " ")
}

// isolateRuntime makes runtime-directory and D-Bus lookups deterministic:
// XDG_RUNTIME_DIR points at an empty temp dir (no audio server socket, no
// session bus socket) and DBUS_SESSION_BUS_ADDRESS is cleared.
func isolateRuntime(t *testing.T) string {
	t.Helper()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	return dir
}

// audioSinkLine renders one RUNNING sink row of `pactl list short sinks`.
func audioSinkLine(name string) string {
	return fmt.Sprintf("   0\t%s\tmodule-always-sink\tfloat32le\t48000Hz\tRUNNING\t\n", name)
}

// parecKey builds the exact parec command line for a sink monitor.
func parecKey(sink string) string {
	return "parec --device=" + sink + ".monitor --format=s16le --rate=8000 --channels=1 --latency-msec=20"
}

// pcmSamples renders int16 samples as little-endian mono PCM.
func pcmSamples(vals ...int16) []byte {
	buf := make([]byte, 2*len(vals))
	for i, v := range vals {
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

const (
	testSink     = "alsa_output.pci-0000_00_1f.3.analog-stereo"
	testParecKey = "parec --device=" + testSink + ".monitor --format=s16le --rate=8000 --channels=1 --latency-msec=20"
)

func TestCheckMPRISPlayingSkipsParec(t *testing.T) {
	isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {
			out: []byte("UNIQUE 1.0 :1.42\n" +
				"UNIQUE 1.1 :1.55 org.mpris.MediaPlayer2.vlc\n" +
				"UNIQUE 1.2 :1.60 org.gnome.Settings\n"),
		},
		cmdKey("busctl", "--user", "get-property", "org.mpris.MediaPlayer2.vlc",
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2.Player", "PlaybackStatus"): {
			out: []byte(`s "Playing"`),
		},
		cmdKey("busctl", "--user", "get-property", "org.mpris.MediaPlayer2.vlc",
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2", "Identity"): {
			out: []byte(`s "VLC media player"`),
		},
	}}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active, got %+v", got)
	}
	if got.Detail != "MPRIS playing: VLC media player" {
		t.Errorf("detail = %q, want %q", got.Detail, "MPRIS playing: VLC media player")
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "parec") {
			t.Errorf("parec must not run when MPRIS is playing: %s", c)
		}
	}
}

func TestCheckMPRISPausedFallsThrough(t *testing.T) {
	isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {
			out: []byte("UNIQUE 1.1 :1.55 org.mpris.MediaPlayer2.mpv\n"),
		},
		cmdKey("busctl", "--user", "get-property", "org.mpris.MediaPlayer2.mpv",
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2.Player", "PlaybackStatus"): {
			out: []byte(`s "Paused"`),
		},
		cmdKey("busctl", "--user", "get-property", "org.mpris.MediaPlayer2.mpv",
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2", "Identity"): {
			out: []byte(`s "mpv"`),
		},
		cmdKey("pactl", "list", "short", "sinks"): {err: errors.New("command not found")},
	}}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("paused MPRIS player must not be active, got %+v", got)
	}
	if got.Detail != "no active audio" {
		t.Errorf("detail = %q", got.Detail)
	}
}

// TestCheckSilentSinkIsInactive is the OpenCode silent-stream case: the sink
// runs and parec captures bytes, but the samples are all zero.
func TestCheckSilentSinkIsInactive(t *testing.T) {
	isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"): {
			out: []byte(fmt.Sprintf("   0\t%s\tmodule-always-sink\tfloat32le\t48000Hz\tRUNNING\t\n", testSink)),
		},
		testParecKey: {
			out: pcmSamples(make([]int16, 100)...),
			err: context.DeadlineExceeded, // killed at the sample window is normal
		},
	}}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("expected inactive, got %+v", got)
	}
	if got.Detail != "no audible audio" {
		t.Errorf("detail = %q, want %q", got.Detail, "no audible audio")
	}
	for _, c := range r.calls {
		if strings.Contains(c, "sink-inputs") {
			t.Errorf("no fallback expected when parec produced bytes: %s", c)
		}
	}
}

func TestCheckAudibleSinkIsActive(t *testing.T) {
	isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"): {
			out: []byte(fmt.Sprintf("   0\t%s\tmodule-always-sink\tfloat32le\t48000Hz\tRUNNING\t\n", testSink)),
		},
		testParecKey: {
			out: pcmSamples(0, 256, -300, 0),
			err: context.DeadlineExceeded,
		},
	}}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active, got %+v", got)
	}
	if !strings.Contains(got.Detail, "audio signal on "+testSink) {
		t.Errorf("detail = %q, want it to contain %q", got.Detail, "audio signal on "+testSink)
	}
}

func TestCheckParecMissingFallsBackToSinkInputs(t *testing.T) {
	isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"): {
			out: []byte(fmt.Sprintf("   0\t%s\tmodule-always-sink\tfloat32le\t48000Hz\tRUNNING\t\n", testSink)),
		},
		testParecKey: {err: exec.ErrNotFound},
		cmdKey("pactl", "list", "sink-inputs"): {
			out: []byte("Sink Input #42\n" +
				"\tDriver: PipeWire\n" +
				"Sink Input #43\n" +
				"\tState: RUNNING\n" +
				" application.name = \"firefox\"\n" +
				"\tmedia.name = \"Mozilla Firefox\"\n" +
				"\tCorked: no\n" +
				"\tMute: no\n"),
		},
	}}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active via fallback, got %+v", got)
	}
	if got.Detail != "uncorked sink input: firefox" {
		t.Errorf("detail = %q, want %q", got.Detail, "uncorked sink input: firefox")
	}
	if n := strings.Count(strings.Join(r.calls, "\n"), "pactl list sink-inputs"); n != 1 {
		t.Errorf("sink-inputs queried %d times, want 1", n)
	}
}

func TestCheckCorkedOrMutedSinkInputsInactive(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"corked", "Sink Input #42\n application.name = \"firefox\"\n\tCorked: yes\n\tMute: no\n"},
		{"muted", "Sink Input #42\n application.name = \"firefox\"\n\tCorked: no\n\tMute: yes\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isolateRuntime(t)
			r := &fakeRunner{results: map[string]fakeResult{
				cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
				cmdKey("pactl", "list", "short", "sinks"): {
					out: []byte(fmt.Sprintf("   0\t%s\tmodule-always-sink\tfloat32le\t48000Hz\tRUNNING\t\n", testSink)),
				},
				testParecKey:                           {err: exec.ErrNotFound},
				cmdKey("pactl", "list", "sink-inputs"): {out: []byte(tc.input)},
			}}
			got := (AudioDetector{Runner: r}).Check(context.Background())
			if got.Active {
				t.Fatalf("expected inactive, got %+v", got)
			}
			if got.Detail != "no audible audio" {
				t.Errorf("detail = %q, want %q", got.Detail, "no audible audio")
			}
		})
	}
}

func TestCheckNoAudioSourcesInactive(t *testing.T) {
	tests := []struct {
		name    string
		results map[string]fakeResult
	}{
		{
			name: "pactl error",
			results: map[string]fakeResult{
				cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
				cmdKey("pactl", "list", "short", "sinks"):                       {err: errors.New("connection refused")},
			},
		},
		{
			name: "no sinks",
			results: map[string]fakeResult{
				cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
				cmdKey("pactl", "list", "short", "sinks"):                       {},
			},
		},
		{
			name: "busctl missing",
			results: map[string]fakeResult{
				cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {err: exec.ErrNotFound},
				cmdKey("pactl", "list", "short", "sinks"):                       {err: exec.ErrNotFound},
			},
		},
		{
			name: "no running sinks",
			results: map[string]fakeResult{
				cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
				cmdKey("pactl", "list", "short", "sinks"): {
					out: []byte(fmt.Sprintf("   0\t%s\tmodule-always-sink\tfloat32le\t48000Hz\tSUSPENDED\t\n", testSink)),
				},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isolateRuntime(t)
			got := (AudioDetector{Runner: &fakeRunner{results: tc.results}}).Check(context.Background())
			if got.Active {
				t.Fatalf("expected inactive, got %+v", got)
			}
			if got.Detail != "no active audio" {
				t.Errorf("detail = %q, want %q", got.Detail, "no active audio")
			}
		})
	}
}

func TestCheckCancelledContextSkipsFallback(t *testing.T) {
	isolateRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"): {
			out: []byte(fmt.Sprintf("   0\t%s\tmodule-always-sink\tfloat32le\t48000Hz\tRUNNING\t\n", testSink)),
		},
		testParecKey: {err: context.DeadlineExceeded},
	}}
	got := (AudioDetector{Runner: r}).Check(ctx)
	if got.Active {
		t.Fatalf("expected inactive, got %+v", got)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "sink-inputs") {
			t.Errorf("no fallback on cancelled context: %s", c)
		}
	}
}

func TestHasAudibleSignal(t *testing.T) {
	tests := []struct {
		name string
		pcm  []byte
		want bool
	}{
		{"empty", nil, false},
		{"odd byte", []byte{0x10}, false},
		{"zeros", make([]byte, 10), false},
		{"below threshold", pcmSamples(8, -8, 0), false},
		{"negative below threshold", pcmSamples(-7, -8), false},
		{"above threshold", pcmSamples(9, 0, -100), true},
		{"negative sample", pcmSamples(-32768, 0), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasAudibleSignal(tc.pcm, 8); got != tc.want {
				t.Errorf("hasAudibleSignal(%d bytes) = %v, want %v", len(tc.pcm), got, tc.want)
			}
		})
	}
}

func TestParseBusctlString(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{`s "Playing"`, "Playing"},
		{"  s \"mpv\"  ", "mpv"},
		{`s ""`, ""},
		{"Playing", ""}, // no quotes: no value
		{"", ""},
	}
	for _, tc := range tests {
		if got := parseBusctlString([]byte(tc.in)); got != tc.want {
			t.Errorf("parseBusctlString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveHyprlandSignature(t *testing.T) {
	dir := t.TempDir()

	if got := resolveHyprlandSignature(""); got != "" {
		t.Errorf("empty runtime dir: got %q, want \"\"", got)
	}
	if got := resolveHyprlandSignature(filepath.Join(dir, "missing")); got != "" {
		t.Errorf("missing hypr dir: got %q, want \"\"", got)
	}

	// A directory without the socket file must be ignored even when newest.
	noSocket := filepath.Join(dir, "hypr", "no_socket")
	if err := os.MkdirAll(noSocket, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(noSocket, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}

	newest := filepath.Join(dir, "hypr", "20250101_101010_1234_deadbeef")
	if err := os.MkdirAll(newest, 0o755); err != nil {
		t.Fatal(err)
	}
	newestSock := filepath.Join(newest, "0.socket.sock")
	if err := os.WriteFile(newestSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	old := filepath.Join(dir, "hypr", "20240101_000000_0000_cafe")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSock := filepath.Join(old, "0.socket.sock")
	if err := os.WriteFile(oldSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(oldSock, past, past); err != nil {
		t.Fatal(err)
	}

	if got := resolveHyprlandSignature(dir); got != "20250101_101010_1234_deadbeef" {
		t.Errorf("got %q, want newest instance with socket", got)
	}
}

func TestExecRunnerReturnsCapturedOutputOnError(t *testing.T) {
	out, err := (ExecRunner{}).Run(context.Background(), "sh", "-c", "echo hi; exit 1")
	if err == nil {
		t.Fatal("expected error from failing command")
	}
	if !strings.Contains(err.Error(), "sh") {
		t.Errorf("error = %q, want it to mention the command name", err)
	}
	if !strings.Contains(string(out), "hi") {
		t.Errorf("stdout = %q, want it to contain %q", out, "hi")
	}
}

func TestExecRunnerBoundsCommandWithoutDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A caller deadline earlier than the built-in bound must win.
	ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := (ExecRunner{}).Run(ctx, "sleep", "5")
	if err == nil {
		t.Fatal("expected error from timed-out command")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("command ran %v; caller deadline not honoured", elapsed)
	}
}

func TestExecRunnerBoundsCommandWithLateParentDeadline(t *testing.T) {
	// The built-in bound applies even when the caller context carries a much
	// later deadline: temporarily shrink the bound to 200ms and confirm a
	// `sleep 5` is killed far sooner than the parent deadline.
	orig := commandTimeout
	commandTimeout = 200 * time.Millisecond
	t.Cleanup(func() { commandTimeout = orig })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_, err := (ExecRunner{}).Run(ctx, "sleep", "5")
	if err == nil {
		t.Fatal("expected error from bounded command")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("command ran %v; commandTimeout bound not honoured", elapsed)
	}
}

func TestCheckMissingBusctlDegradesWhenUserBusPresent(t *testing.T) {
	dir := isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {
			err: fmt.Errorf("busctl: %w", exec.ErrNotFound),
		},
		cmdKey("pactl", "list", "short", "sinks"): {},
	}}

	// A user bus socket makes the missing-busctl failure degraded.
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected degraded active with user bus present, got %+v", got)
	}
	if !strings.Contains(got.Detail, "audio detection degraded") {
		t.Errorf("detail = %q, want degraded detail", got.Detail)
	}

	// No bus socket and no DBUS address: unavailable, not degraded.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	got = (AudioDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("expected inactive without user bus, got %+v", got)
	}
	if got.Detail != "no active audio" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active audio")
	}
}

func TestCheckMissingPactlDegradesWhenAudioServerPresent(t *testing.T) {
	dir := isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"): {
			err: fmt.Errorf("pactl: %w", exec.ErrNotFound),
		},
	}}

	// An audio server socket makes the missing-pactl failure degraded.
	if err := os.WriteFile(filepath.Join(dir, "pipewire-0"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected degraded active with audio server socket, got %+v", got)
	}
	if !strings.Contains(got.Detail, "audio detection degraded: pactl list sinks") {
		t.Errorf("detail = %q, want degraded pactl detail", got.Detail)
	}

	// No audio server socket: stays inactive.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	got = (AudioDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("expected inactive without audio server socket, got %+v", got)
	}
	if got.Detail != "no active audio" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active audio")
	}
}

func TestCheckMissingParecAndPactlDegradesWithAudioServer(t *testing.T) {
	dir := isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"): {
			out: []byte(audioSinkLine(testSink)),
		},
		testParecKey:                           {err: fmt.Errorf("parec: %w", exec.ErrNotFound)},
		cmdKey("pactl", "list", "sink-inputs"): {err: fmt.Errorf("pactl: %w", exec.ErrNotFound)},
	}}

	// An audio server socket makes the fallback failure degraded.
	if err := os.MkdirAll(filepath.Join(dir, "pulse"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pulse", "native"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected degraded active with audio server socket, got %+v", got)
	}
	if !strings.Contains(got.Detail, "audio detection degraded: sink-input fallback") {
		t.Errorf("detail = %q, want degraded sink-input fallback detail", got.Detail)
	}

	// No audio server socket: stays inactive.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	got = (AudioDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("expected inactive without audio server socket, got %+v", got)
	}
	if got.Detail != "no audible audio" {
		t.Errorf("detail = %q, want %q", got.Detail, "no audible audio")
	}
}

func TestCheckPactlErrorDegradedWhenAudioServerPresent(t *testing.T) {
	dir := isolateRuntime(t)
	if err := os.WriteFile(filepath.Join(dir, "pipewire-0"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"):                       {err: errors.New("connection refused")},
	}}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected degraded active with audio server socket, got %+v", got)
	}
	if !strings.Contains(got.Detail, "audio detection degraded") ||
		!strings.Contains(got.Detail, "pactl list sinks") {
		t.Errorf("detail = %q, want degraded pactl detail", got.Detail)
	}

	// Same failure without an audio server socket stays inactive.
	empty := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", empty)
	got = (AudioDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("expected inactive without audio server socket, got %+v", got)
	}
	if got.Detail != "no active audio" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active audio")
	}
}

func TestCheckPartialCaptureFailureFallsBackToSinkInputs(t *testing.T) {
	isolateRuntime(t)
	secondSink := "alsa_output.pci-0000_00_1f.3.hdmi-stereo"
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"): {
			out: []byte(audioSinkLine(testSink) + audioSinkLine(secondSink)),
		},
		testParecKey:         {out: pcmSamples(make([]int16, 50)...)}, // silent but captured
		parecKey(secondSink): {err: exec.ErrNotFound},                 // capture failure
		cmdKey("pactl", "list", "sink-inputs"): {
			out: []byte("Sink Input #42\n\tCorked: no\n\tMute: no\n application.name = \"firefox\"\n"),
		},
	}}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active via fallback after partial capture failure, got %+v", got)
	}
	if got.Detail != "uncorked sink input: firefox" {
		t.Errorf("detail = %q, want %q", got.Detail, "uncorked sink input: firefox")
	}
}

func TestCheckSignalOnFifthSinkAboveOldCap(t *testing.T) {
	isolateRuntime(t)
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
	}
	var sinks strings.Builder
	for i := 1; i <= 5; i++ {
		sink := fmt.Sprintf("alsa_output.sink%d", i)
		results[parecKey(sink)] = fakeResult{
			out: pcmSamples(make([]int16, 20)...), // silent for sinks 1..4
		}
		sinks.WriteString(audioSinkLine(sink))
	}
	signalSink := "alsa_output.sink5"
	results[parecKey(signalSink)] = fakeResult{out: pcmSamples(0, 512, -512)}
	results[cmdKey("pactl", "list", "short", "sinks")] = fakeResult{out: []byte(sinks.String())}

	got := (AudioDetector{Runner: &fakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active on 5th sink (no cap at 4), got %+v", got)
	}
	if !strings.Contains(got.Detail, "audio signal on "+signalSink) {
		t.Errorf("detail = %q, want signal on %q", got.Detail, signalSink)
	}
}

func TestCheckFallbackCommandFailureDegradedOnlyWithAudioServer(t *testing.T) {
	dir := isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"): {
			out: []byte(audioSinkLine(testSink)),
		},
		testParecKey:                           {err: exec.ErrNotFound}, // capture failure
		cmdKey("pactl", "list", "sink-inputs"): {err: errors.New("daemon not running")},
	}}

	// With an audio server socket the fallback failure is degraded activity.
	if err := os.MkdirAll(filepath.Join(dir, "pulse"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pulse", "native"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected degraded active on fallback failure with audio server, got %+v", got)
	}
	if !strings.Contains(got.Detail, "audio detection degraded: sink-input fallback") {
		t.Errorf("detail = %q, want degraded sink-input fallback detail", got.Detail)
	}

	// Without the socket the fallback failure stays inactive.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	got = (AudioDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("expected inactive without audio server socket, got %+v", got)
	}
	if got.Detail != "no audible audio" {
		t.Errorf("detail = %q, want %q", got.Detail, "no audible audio")
	}
}

func TestCheckMPRISScanDegradedOnlyWithUserBus(t *testing.T) {
	dir := isolateRuntime(t)
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {err: errors.New("bus not reachable")},
		cmdKey("pactl", "list", "short", "sinks"):                       {},
	}}

	// A user bus socket in the runtime dir makes the busctl failure degraded.
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected degraded active with user bus present, got %+v", got)
	}
	if !strings.Contains(got.Detail, "audio detection degraded") {
		t.Errorf("detail = %q, want degraded detail", got.Detail)
	}

	// No bus socket and no DBUS address: unavailable, not degraded.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	got = (AudioDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("expected inactive without user bus, got %+v", got)
	}
	if got.Detail != "no active audio" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active audio")
	}
}

func TestCheckMPRISStatusErrorDoesNotMaskPlaying(t *testing.T) {
	isolateRuntime(t)
	broken := "org.mpris.MediaPlayer2.broken"
	playing := "org.mpris.MediaPlayer2.mpv"
	r := &fakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {
			out: []byte("UNIQUE 1.1 :1.55 " + broken + "\nUNIQUE 1.2 :1.60 " + playing + "\n"),
		},
		cmdKey("busctl", "--user", "get-property", broken,
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2.Player", "PlaybackStatus"): {
			err: errors.New("service vanished"),
		},
		cmdKey("busctl", "--user", "get-property", playing,
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2.Player", "PlaybackStatus"): {
			out: []byte(`s "Playing"`),
		},
		cmdKey("busctl", "--user", "get-property", playing,
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2", "Identity"): {
			out: []byte(`s "mpv"`),
		},
	}}
	got := (AudioDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active despite status error on another player, got %+v", got)
	}
	if got.Detail != "MPRIS playing: mpv" {
		t.Errorf("detail = %q, want %q", got.Detail, "MPRIS playing: mpv")
	}
}
