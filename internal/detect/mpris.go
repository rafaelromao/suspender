// MPRIS player discovery over the systemd user session bus.
package detect

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// mprisBusPrefix is the D-Bus name prefix every MPRIS player bus name has.
const mprisBusPrefix = "org.mpris.MediaPlayer2."

// maxMPRISPlayers caps how many bus names are inspected.
const maxMPRISPlayers = 10

// MPRISPlayer is a media player exposed on the user session bus.
type MPRISPlayer struct {
	Name     string // D-Bus bus name, e.g. org.mpris.MediaPlayer2.mpv
	Identity string // human readable identity, e.g. "mpv"
	Status   string // PlaybackStatus, e.g. "Playing" or "Paused"
}

// mprisPlayers lists MPRIS players on the user session bus by querying
// busctl. It ignores any detection degradation and returns the players that
// were discovered.
func mprisPlayers(ctx context.Context, runner CommandRunner) []MPRISPlayer {
	players, _ := scanMPRIS(ctx, runner)
	return players
}

// scanMPRIS lists MPRIS players on the user session bus by querying busctl.
// Bus names are collected from `busctl --user list`, capped at 10, and each
// player's PlaybackStatus is fetched; Identity falls back to the bus name when
// it cannot be fetched. It returns the discovered players plus an error when
// detection degraded: a failing busctl call while a user D-Bus session is
// present, or a player whose PlaybackStatus could not be read (the first such
// failure is reported and the remaining players are still scanned). A nil
// error with nil players means busctl is unavailable, no session bus exists,
// or no players are registered.
func scanMPRIS(ctx context.Context, runner CommandRunner) ([]MPRISPlayer, error) {
	out, err := runner.Run(ctx, "busctl", "--user", "list", "--no-pager", "--no-legend")
	if err != nil {
		// Any busctl failure while a user session bus is plausibly present is
		// degraded detection (a missing busctl binary included: the integration
		// may simply be uninstalled). Without a session bus it is unavailable.
		if userBusPresent() {
			return nil, fmt.Errorf("mpris detection degraded: %w", err)
		}
		return nil, nil // no user session bus: unavailable
	}

	seen := make(map[string]bool)
	names := make([]string, 0, maxMPRISPlayers)
collect:
	for _, line := range strings.Split(string(out), "\n") {
		for _, field := range strings.Fields(line) {
			if !strings.HasPrefix(field, mprisBusPrefix) || seen[field] {
				continue
			}
			seen[field] = true
			names = append(names, field)
			if len(names) >= maxMPRISPlayers {
				break collect
			}
		}
	}
	if len(names) == 0 {
		return nil, nil
	}

	const (
		mprisObj   = "/org/mpris/MediaPlayer2"
		propRoot   = "org.mpris.MediaPlayer2"
		propPlayer = "org.mpris.MediaPlayer2.Player"
	)
	players := make([]MPRISPlayer, 0, len(names))
	var degraded error
	for _, name := range names {
		statusOut, statusErr := runner.Run(ctx, "busctl", "--user", "get-property",
			name, mprisObj, propPlayer, "PlaybackStatus")
		status := parseBusctlString(statusOut)
		if statusErr != nil || status == "" {
			// Unreadable playback status: skip this player but remember the
			// first failure so callers can report degraded detection.
			if degraded == nil {
				degraded = fmt.Errorf("mpris detection degraded: player %s PlaybackStatus: %w", name, errors.Join(statusErr, errNoStatus))
			}
			continue
		}
		identityOut, idErr := runner.Run(ctx, "busctl", "--user", "get-property",
			name, mprisObj, propRoot, "Identity")
		identity := parseBusctlString(identityOut)
		if idErr != nil || identity == "" {
			identity = name // identity is best-effort; never degrades
		}
		players = append(players, MPRISPlayer{Name: name, Identity: identity, Status: status})
	}
	return players, degraded
}

// errNoStatus is a placeholder cause for an unreadable PlaybackStatus value.
var errNoStatus = fmt.Errorf("empty PlaybackStatus value")

// userBusPresent reports whether a user D-Bus session bus is plausibly
// available: DBUS_SESSION_BUS_ADDRESS is set, or a socket file exists at
// `<runtimeDir>/bus`.
func userBusPresent() bool {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
		return true
	}
	_, err := os.Stat(filepath.Join(runtimeDir(), "bus"))
	return err == nil
}

// runtimeDir returns XDG_RUNTIME_DIR, falling back to /run/user/<uid>.
func runtimeDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return dir
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

// parseBusctlString extracts the quoted payload from busctl string output
// such as `s "Playing"`. The payload is returned verbatim (no unescaping).
// It returns "" when the output contains no quoted value.
func parseBusctlString(out []byte) string {
	s := strings.TrimSpace(string(out))
	first := strings.Index(s, `"`)
	if first < 0 {
		return ""
	}
	last := strings.LastIndex(s, `"`)
	if last <= first {
		return ""
	}
	return s[first+1 : last]
}
