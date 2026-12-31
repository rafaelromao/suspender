package detect

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// videoFakeRunner is a CommandRunner backed by canned results keyed by the
// full command line, recording every invocation in calls.
type videoFakeRunner struct {
	results map[string]fakeResult
	calls   []string
}

func (f *videoFakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	key := cmdKey(name, args...)
	f.calls = append(f.calls, key)
	if r, ok := f.results[key]; ok {
		return r.out, r.err
	}
	return nil, fmt.Errorf("unexpected command: %s", key)
}

// videoIsolate makes runtime-directory, D-Bus and Hyprland lookups
// deterministic: XDG_RUNTIME_DIR points at an empty temp dir (no session bus
// socket, no Hyprland sockets), DBUS_SESSION_BUS_ADDRESS and
// HYPRLAND_INSTANCE_SIGNATURE are cleared. It returns the runtime dir so
// tests can plant Hyprland signature files.
func videoIsolate(t *testing.T) string {
	t.Helper()
	dir := isolateRuntime(t)
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")
	return dir
}

// plantHyprlandSignature creates `<dir>/hypr/<sig>/1.socket.sock` so
// resolveHyprlandSignature finds a running compositor.
func plantHyprlandSignature(t *testing.T, dir, sig string) {
	t.Helper()
	sub := filepath.Join(dir, "hypr", sig)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(sub, "1.socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// videoMPRISResults returns canned busctl output for a single MPRIS player.
func videoMPRISResults(playerName, identity, status string) map[string]fakeResult {
	return map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {
			out: []byte("UNIQUE 1.1 :1.55 " + playerName + "\n"),
		},
		cmdKey("busctl", "--user", "get-property", playerName,
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2.Player", "PlaybackStatus"): {
			out: []byte(`s "` + status + `"`),
		},
		cmdKey("busctl", "--user", "get-property", playerName,
			"/org/mpris/MediaPlayer2", "org.mpris.MediaPlayer2", "Identity"): {
			out: []byte(`s "` + identity + `"`),
		},
	}
}

// videoClientsJSON renders hyprctl clients output for the given windows.
func videoClientsJSON(windows ...string) []byte {
	s := "["
	for i, w := range windows {
		if i > 0 {
			s += ","
		}
		s += w
	}
	return []byte(s + "]")
}

func TestVideoMPRISPlaying(t *testing.T) {
	videoIsolate(t)
	results := videoMPRISResults("org.mpris.MediaPlayer2.mpv", "mpv", "Playing")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{out: []byte("[]")}
	r := &videoFakeRunner{results: results}
	got := (VideoDetector{Runner: r}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active, got %+v", got)
	}
	if got.Detail != "MPRIS playing: mpv" {
		t.Errorf("detail = %q, want %q", got.Detail, "MPRIS playing: mpv")
	}
}

func TestVideoMPRISPlayingSpotifyInactive(t *testing.T) {
	videoIsolate(t)
	results := videoMPRISResults("org.mpris.MediaPlayer2.spotify", "Spotify", "Playing")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{out: []byte("[]")}
	r := &videoFakeRunner{results: results}
	got := (VideoDetector{Runner: r}).Check(context.Background())
	if got.Active {
		t.Fatalf("audio-only MPRIS player must not be active, got %+v", got)
	}
	if got.Detail != "no active video" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active video")
	}
}

func TestVideoMPRISPaused(t *testing.T) {
	videoIsolate(t)
	results := videoMPRISResults("org.mpris.MediaPlayer2.mpv", "mpv", "Paused")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{out: []byte("[]")}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if got.Active {
		t.Fatalf("paused MPRIS player must not be active, got %+v", got)
	}
	if got.Detail != "no active video" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active video")
	}
}

func TestVideoHyprlandFullscreenBrowserVideoSite(t *testing.T) {
	videoIsolate(t)
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("hyprctl", "clients", "-j"): {out: videoClientsJSON(
			`{"class":"brave-browser","title":"Video - YouTube - Brave","fullscreen":1,"inhibitingIdle":false}`,
		)},
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active, got %+v", got)
	}
	want := "video window: brave-browser — Video - YouTube - Brave"
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}

func TestVideoHyprlandFullscreenBrowserNoVideoSite(t *testing.T) {
	videoIsolate(t)
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("hyprctl", "clients", "-j"): {out: videoClientsJSON(
			`{"class":"brave-browser","title":"Design Tradeoffs - Brave","fullscreen":1,"inhibitingIdle":false}`,
		)},
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if got.Active {
		t.Fatalf("fullscreen browser without video site must be inactive, got %+v", got)
	}
	if got.Detail != "no active video" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active video")
	}
}

func TestVideoHyprlandWindowedBrowserInhibitingIdle(t *testing.T) {
	videoIsolate(t)
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("hyprctl", "clients", "-j"): {out: videoClientsJSON(
			`{"class":"brave","title":"Some Page - Brave","fullscreen":0,"inhibitingIdle":true}`,
		)},
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active via inhibitingIdle, got %+v", got)
	}
	want := "video window: brave — Some Page - Brave"
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}

func TestVideoHyprlandFullscreenBrowserMaximizeTitle(t *testing.T) {
	videoIsolate(t)
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("hyprctl", "clients", "-j"): {out: videoClientsJSON(
			`{"class":"firefox","title":"Maximize - Firefox","fullscreen":1,"inhibitingIdle":false}`,
		)},
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if got.Active {
		t.Fatalf(`"Maximize" must not match the "max" keyword: %+v`, got)
	}
}

func TestVideoHyprlandNonVideoClass(t *testing.T) {
	videoIsolate(t)
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("hyprctl", "clients", "-j"): {out: videoClientsJSON(
			`{"class":"Ghostty","title":"zsh","fullscreen":1,"inhibitingIdle":false}`,
		)},
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if got.Active {
		t.Fatalf("non-matching class must be inactive, got %+v", got)
	}
	if got.Detail != "no active video" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active video")
	}
}

func TestVideoHyprlandMPV(t *testing.T) {
	t.Run("fullscreen", func(t *testing.T) {
		videoIsolate(t)
		results := map[string]fakeResult{
			cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
			cmdKey("hyprctl", "clients", "-j"): {out: videoClientsJSON(
				`{"class":"mpv","title":"some video.mkv","fullscreen":1,"inhibitingIdle":false}`,
			)},
		}
		got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
		if !got.Active {
			t.Fatalf("expected active, got %+v", got)
		}
		want := "video window: mpv — some video.mkv"
		if got.Detail != want {
			t.Errorf("detail = %q, want %q", got.Detail, want)
		}
	})
	t.Run("windowed not inhibiting", func(t *testing.T) {
		videoIsolate(t)
		results := map[string]fakeResult{
			cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
			cmdKey("hyprctl", "clients", "-j"): {out: videoClientsJSON(
				`{"class":"mpv","title":"some video.mkv","fullscreen":0,"inhibitingIdle":false}`,
			)},
		}
		got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
		if got.Active {
			t.Fatalf("windowed mpv without inhibitingIdle must be inactive, got %+v", got)
		}
		if got.Detail != "no active video" {
			t.Errorf("detail = %q, want %q", got.Detail, "no active video")
		}
	})
}

// TestVideoHyprctlMissingWithHyprlandDegraded covers a missing hyprctl binary
// while a Hyprland compositor is present: windows cannot be inspected, so
// detection degrades to active like any other hyprctl failure.
func TestVideoHyprctlMissingWithHyprlandDegraded(t *testing.T) {
	dir := videoIsolate(t)
	plantHyprlandSignature(t, dir, "s123")
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("hyprctl", "clients", "-j"):                              {err: exec.ErrNotFound},
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("missing hyprctl with Hyprland must be degraded active, got %+v", got)
	}
	want := "video detection degraded: hyprctl clients: " + exec.ErrNotFound.Error()
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}

// TestVideoHyprctlErrorNoHyprlandInactive covers hyprctl failures outside
// Hyprland: no compositor to detect windows through, so inactive — including
// a missing hyprctl binary, where window detection is optional.
func TestVideoHyprctlErrorNoHyprlandInactive(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"generic error", errors.New("connection refused")},
		{"missing hyprctl", exec.ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			videoIsolate(t)
			results := map[string]fakeResult{
				cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
				cmdKey("hyprctl", "clients", "-j"):                              {err: tc.err},
			}
			got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
			if got.Active {
				t.Fatalf("hyprctl error without Hyprland must be inactive, got %+v", got)
			}
			if got.Detail != "no active video" {
				t.Errorf("detail = %q, want %q", got.Detail, "no active video")
			}
		})
	}
}

// TestVideoHyprctlErrorWithHyprlandDegraded covers a generic hyprctl failure
// while a Hyprland compositor is present: windows cannot be inspected, so
// detection degrades to active.
func TestVideoHyprctlErrorWithHyprlandDegraded(t *testing.T) {
	tests := []struct {
		name   string
		plant  bool
		setEnv bool
	}{
		{"instance signature env", false, true},
		{"instance signature file", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := videoIsolate(t)
			if tc.plant {
				plantHyprlandSignature(t, dir, "s123")
			}
			if tc.setEnv {
				t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "s123")
			}
			results := map[string]fakeResult{
				cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
				cmdKey("hyprctl", "clients", "-j"):                              {err: errors.New("connection refused")},
			}
			got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
			if !got.Active {
				t.Fatalf("expected degraded active, got %+v", got)
			}
			want := "video detection degraded: hyprctl clients: connection refused"
			if got.Detail != want {
				t.Errorf("detail = %q, want %q", got.Detail, want)
			}
		})
	}
}

// TestVideoMalformedClientsJSONDegraded covers unparseable hyprctl output:
// it is not evidence of inactivity, so detection degrades to active.
func TestVideoMalformedClientsJSONDegraded(t *testing.T) {
	videoIsolate(t)
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("hyprctl", "clients", "-j"):                              {out: []byte("not json at all")},
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("malformed clients JSON must be degraded active, got %+v", got)
	}
	if !strings.HasPrefix(got.Detail, "video detection degraded: hyprctl clients: ") {
		t.Errorf("detail = %q, want prefix %q", got.Detail, "video detection degraded: hyprctl clients: ")
	}
}

// TestVideoPausedPlayerSuppressesMatchingWindows covers the paused-player
// match: a paused/stopped player whose identity or bus-name suffix matches
// the window class takes precedence over the window state.
func TestVideoPausedPlayerSuppressesMatchingWindows(t *testing.T) {
	tests := []struct {
		name     string
		player   string // MPRIS bus name
		identity string
		class    string // window class
		title    string
	}{
		{"paused mpv by identity", "org.mpris.MediaPlayer2.mpv", "mpv", "mpv", "some video.mkv"},
		{"paused mpv by bus-name suffix", "org.mpris.MediaPlayer2.mpv", "", "mpv", "some video.mkv"},
		{"paused brave by identity", "org.mpris.MediaPlayer2.brave", "Brave", "brave-browser", "Video - YouTube - Brave"},
		{"paused brave by bus-name suffix", "org.mpris.MediaPlayer2.brave-browser", "", "Brave Browser", "Video - YouTube - Brave"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			videoIsolate(t)
			results := videoMPRISResults(tc.player, tc.identity, "Paused")
			// The window would be active on its own (fullscreen video window).
			results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{
				out: videoClientsJSON(`{"class":"` + tc.class + `","title":"` + tc.title + `","fullscreen":1,"inhibitingIdle":false}`),
			}
			got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
			if got.Active {
				t.Fatalf("paused player must suppress its window, got %+v", got)
			}
			if got.Detail != "no active video" {
				t.Errorf("detail = %q, want %q", got.Detail, "no active video")
			}
		})
	}
}

// TestVideoPausedPlayerDifferentAppDoesNotSuppress covers a paused player of
// one app leaving another app's video window active.
func TestVideoPausedPlayerDifferentAppDoesNotSuppress(t *testing.T) {
	videoIsolate(t)
	results := videoMPRISResults("org.mpris.MediaPlayer2.mpv", "mpv", "Paused")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{
		out: videoClientsJSON(
			`{"class":"firefox","title":"Video - YouTube - Firefox","fullscreen":1,"inhibitingIdle":false}`,
		),
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("paused mpv must not suppress a firefox video window, got %+v", got)
	}
	want := "video window: firefox — Video - YouTube - Firefox"
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}

// TestVideoPausedPlayerDoesNotSuppressInhibitingIdleWindow covers independent
// idle-inhibition evidence: a window inhibiting idle is active on its own, so
// a paused player of the same app must not suppress it.
func TestVideoPausedPlayerDoesNotSuppressInhibitingIdleWindow(t *testing.T) {
	videoIsolate(t)
	results := videoMPRISResults("org.mpris.MediaPlayer2.brave", "Brave", "Paused")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{
		out: videoClientsJSON(
			`{"class":"brave-browser","title":"Video - YouTube - Brave","fullscreen":1,"inhibitingIdle":true}`,
		),
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("inhibitingIdle window must stay active despite a paused player, got %+v", got)
	}
	want := "video window: brave-browser — Video - YouTube - Brave"
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}

// TestVideoPausedPlayerDoesNotSuppressInhibitingIdleVideoPlayer covers a
// video player class window inhibiting idle with a paused player of the same
// app: idle inhibition is independent evidence and stays active.
func TestVideoPausedPlayerDoesNotSuppressInhibitingIdleVideoPlayer(t *testing.T) {
	videoIsolate(t)
	results := videoMPRISResults("org.mpris.MediaPlayer2.mpv", "mpv", "Paused")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{
		out: videoClientsJSON(
			`{"class":"mpv","title":"some video.mkv","fullscreen":0,"inhibitingIdle":true}`,
		),
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("inhibitingIdle video window must stay active despite a paused player, got %+v", got)
	}
	want := "video window: mpv — some video.mkv"
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}

// TestVideoPausedPlayerAmbiguousWindowsNotSuppressed covers two candidate
// windows of the same class: with a paused player it is ambiguous which
// window belongs to it, so detection fails safe to active instead of
// suppressing every candidate.
func TestVideoPausedPlayerAmbiguousWindowsNotSuppressed(t *testing.T) {
	videoIsolate(t)
	results := videoMPRISResults("org.mpris.MediaPlayer2.brave", "Brave", "Paused")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{
		out: videoClientsJSON(
			`{"class":"brave-browser","title":"Video - YouTube - Brave","fullscreen":1,"inhibitingIdle":false}`,
			`{"class":"brave-browser","title":"Another Video - YouTube - Brave","fullscreen":1,"inhibitingIdle":false}`,
		),
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("ambiguous candidate windows must not be suppressed, got %+v", got)
	}
	want := "video window: brave-browser — Video - YouTube - Brave"
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}

// TestVideoPausedPlayerSingleCandidateSuppressed covers a single candidate
// window next to a non-matching ordinary window: the paused player still wins.
func TestVideoPausedPlayerSingleCandidateSuppressed(t *testing.T) {
	videoIsolate(t)
	results := videoMPRISResults("org.mpris.MediaPlayer2.brave", "Brave", "Paused")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{
		out: videoClientsJSON(
			`{"class":"brave-browser","title":"Video - YouTube - Brave","fullscreen":1,"inhibitingIdle":false}`,
			`{"class":"brave-browser","title":"Docs - Brave","fullscreen":0,"inhibitingIdle":false}`,
		),
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if got.Active {
		t.Fatalf("single candidate window must be suppressed by its paused player, got %+v", got)
	}
	if got.Detail != "no active video" {
		t.Errorf("detail = %q, want %q", got.Detail, "no active video")
	}
}

// TestVideoPlayingPlayerDoesNotSuppressWindows covers a playing player: it
// stays authoritative for its own playback, but windows of other apps are
// still evaluated normally.
func TestVideoPlayingPlayerDoesNotSuppressWindows(t *testing.T) {
	videoIsolate(t)
	// Spotify is audio-only for video purposes, so the window decides.
	results := videoMPRISResults("org.mpris.MediaPlayer2.spotify", "Spotify", "Playing")
	results[cmdKey("hyprctl", "clients", "-j")] = fakeResult{
		out: videoClientsJSON(
			`{"class":"brave-browser","title":"Video - YouTube - Brave","fullscreen":1,"inhibitingIdle":false}`,
		),
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("expected active via window, got %+v", got)
	}
	want := "video window: brave-browser — Video - YouTube - Brave"
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}

// TestVideoScanDegradedInactiveFailsafe covers a degraded MPRIS scan with no
// other evidence of video: detection fails safe to degraded active.
func TestVideoScanDegradedInactiveFailsafe(t *testing.T) {
	dir := videoIsolate(t)
	results := map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {
			err: errors.New("bus is gone"),
		},
		cmdKey("hyprctl", "clients", "-j"): {out: []byte("[]")},
	}
	// A user session bus socket makes the busctl failure a degradation.
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := (VideoDetector{Runner: &videoFakeRunner{results: results}}).Check(context.Background())
	if !got.Active {
		t.Fatalf("degraded MPRIS scan must fail safe to active, got %+v", got)
	}
	want := "video detection degraded: mpris detection degraded: bus is gone"
	if got.Detail != want {
		t.Errorf("detail = %q, want %q", got.Detail, want)
	}
}
