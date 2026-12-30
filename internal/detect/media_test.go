package detect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMediaScanMPRISOnce covers the point of MediaDetector: the player list
// is scanned once and shared by the audio and video sub-checks.
func TestMediaScanMPRISOnce(t *testing.T) {
	videoIsolate(t)
	r := &videoFakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {},
		cmdKey("pactl", "list", "short", "sinks"):                       {},
		cmdKey("hyprctl", "clients", "-j"):                              {out: []byte("[]")},
	}}
	audio, video := (MediaDetector{Runner: r}).Check(context.Background())
	if audio.Active || video.Active {
		t.Fatalf("expected both inactive, got audio %+v video %+v", audio, video)
	}
	if n := strings.Count(strings.Join(r.calls, "\n"), "busctl --user list"); n != 1 {
		t.Errorf("busctl --user list ran %d times, want 1 (calls: %v)", n, r.calls)
	}
}

// TestMediaScanDegradedWithBus covers a degraded MPRIS scan while a user
// session bus socket is present: the video side fails safe to degraded
// active; the audio side has no shared evidence and stays inactive.
func TestMediaScanDegradedWithBus(t *testing.T) {
	dir := videoIsolate(t)
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := &videoFakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {
			err: errors.New("bus is gone"),
		},
		cmdKey("pactl", "list", "short", "sinks"): {},
		cmdKey("hyprctl", "clients", "-j"):        {out: []byte("[]")},
	}}
	audio, video := (MediaDetector{Runner: r}).Check(context.Background())
	if audio.Active {
		t.Fatalf("audio has no other evidence, got %+v", audio)
	}
	if want := "no active audio"; audio.Detail != want {
		t.Errorf("audio detail = %q, want %q", audio.Detail, want)
	}
	if !video.Active {
		t.Fatalf("expected degraded video active, got %+v", video)
	}
	if want := "video detection degraded: mpris detection degraded: bus is gone"; video.Detail != want {
		t.Errorf("video detail = %q, want %q", video.Detail, want)
	}
}

// TestMediaScanDegradedWithoutBus covers the same busctl failure without a
// user session bus socket: MPRIS is merely unavailable, not degraded, so
// both detectors report plain inactivity.
func TestMediaScanDegradedWithoutBus(t *testing.T) {
	videoIsolate(t)
	r := &videoFakeRunner{results: map[string]fakeResult{
		cmdKey("busctl", "--user", "list", "--no-pager", "--no-legend"): {
			err: errors.New("bus is gone"),
		},
		cmdKey("pactl", "list", "short", "sinks"): {},
		cmdKey("hyprctl", "clients", "-j"):        {out: []byte("[]")},
	}}
	audio, video := (MediaDetector{Runner: r}).Check(context.Background())
	if audio.Active {
		t.Fatalf("no bus socket means no degradation, got audio %+v", audio)
	}
	if want := "no active audio"; audio.Detail != want {
		t.Errorf("audio detail = %q, want %q", audio.Detail, want)
	}
	if video.Active {
		t.Fatalf("no bus socket means no degradation, got video %+v", video)
	}
	if want := "no active video"; video.Detail != want {
		t.Errorf("video detail = %q, want %q", video.Detail, want)
	}
}

// TestMediaSharedPausedPlayer covers a paused player seen by both detectors
// through the single scan: it does not make audio audible, and it suppresses
// the paused player's own window on the video side.
func TestMediaSharedPausedPlayer(t *testing.T) {
	videoIsolate(t)
	r := &videoFakeRunner{results: map[string]fakeResult{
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
		cmdKey("pactl", "list", "short", "sinks"): {},
		cmdKey("hyprctl", "clients", "-j"): {out: videoClientsJSON(
			`{"class":"mpv","title":"some video.mkv","fullscreen":1,"inhibitingIdle":false}`,
		)},
	}}
	audio, video := (MediaDetector{Runner: r}).Check(context.Background())
	if audio.Active {
		t.Fatalf("paused MPRIS player must not be active audio, got %+v", audio)
	}
	if video.Active {
		t.Fatalf("paused mpv player must suppress its own window, got %+v", video)
	}
	if n := strings.Count(strings.Join(r.calls, "\n"), "busctl --user list"); n != 1 {
		t.Errorf("busctl --user list ran %d times, want 1 (calls: %v)", n, r.calls)
	}
}
