// Video activity detection via MPRIS players and Hyprland windows.
package detect

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/rafaelromao/suspender/internal/activity"
)

// VideoDetector detects video/media playback: MPRIS players that are playing
// (excluding known audio-only players) and Hyprland windows of video players
// or browsers showing video sites.
type VideoDetector struct {
	Runner CommandRunner
}

// videoClient is one window entry from `hyprctl clients -j`.
type videoClient struct {
	Class          string `json:"class"`
	Title          string `json:"title"`
	Fullscreen     int    `json:"fullscreen"`
	InhibitingIdle bool   `json:"inhibitingIdle"`
}

// videoAudioOnly are lowercase MPRIS identity fragments that mark a playing
// player as audio-only rather than video.
var videoAudioOnly = []string{
	"spotify", "rhythmbox", "audacious", "strawberry", "elisa", "clementine",
	"lollypop", "ncspot", "cmus", "mpd", "quodlibet", "qmmp", "deadbeef",
}

// videoWindowClasses are window classes treated as video players.
var videoWindowClasses = []string{
	"mpv", "vlc", "org.videolan.vlc", "celluloid", "io.github.celluloid_player.celluloid",
	"totem", "org.gnome.totem", "haruna", "org.kde.haruna", "kodi", "org.xbmc.kodi",
	"plex", "plexmediaplayer", "jellyfin", "smplayer", "mplayer", "dragonplayer",
	"org.kde.dragonplayer",
}

// videoBrowserClasses are browser window classes whose fullscreen state
// matters only when the title points at a video site.
var videoBrowserClasses = []string{
	"brave-browser", "brave", "chromium", "google-chrome", "chrome",
	"firefox", "zen", "vivaldi", "opera", "microsoft-edge",
}

// videoSiteRE matches video-site keywords in browser window titles. The
// standalone keywords use word boundaries so ordinary words such as
// "Maximize" do not match.
var videoSiteRE = regexp.MustCompile(
	`(?i)\b(max|youtube|netflix|twitch|vimeo|hulu|plex|jellyfin|crunchyroll|peacock|bilibili|rumble|odysee|streamable|kick\.com)\b|prime video|disney\+|hbo max|paramount\+`)

// Check reports whether video/media activity is present.
func (d VideoDetector) Check(ctx context.Context) activity.DetectorResult {
	runner := d.Runner
	if runner == nil {
		runner = ExecRunner{}
	}

	players, scanErr := scanMPRIS(ctx, runner)
	res := videoCheckWithPlayers(ctx, runner, players)
	if res.Active {
		return res
	}
	if scanErr != nil {
		// Fail-safe: MPRIS scanning degraded and nothing else proved video
		// activity — report degraded detection instead of silence.
		return activity.DetectorResult{
			Active: true,
			Detail: "video detection degraded: " + scanErr.Error(),
		}
	}
	return res
}

// videoCheckWithPlayers reports video/media activity given an already scanned
// list of MPRIS players. It does not rescan MPRIS, so callers that scanned
// once (VideoDetector.Check, MediaDetector) share a single scan.
func videoCheckWithPlayers(ctx context.Context, runner CommandRunner, players []MPRISPlayer) activity.DetectorResult {
	inactive := activity.DetectorResult{Active: false, Detail: "no active video"}

	// MPRIS wins outright: any playing player that is not audio-only is video.
	for _, p := range players {
		if !strings.EqualFold(p.Status, "Playing") {
			continue
		}
		identity := p.Identity
		if identity == "" {
			identity = p.Name
		}
		if videoIsAudioOnly(identity) {
			continue
		}
		return activity.DetectorResult{Active: true, Detail: "MPRIS playing: " + identity}
	}

	// Hyprland windows.
	out, err := runner.Run(ctx, "hyprctl", "clients", "-j")
	if err != nil {
		// Any failure to list windows — including a missing hyprctl binary —
		// means windows cannot be inspected while a compositor is present, so
		// detection degrades instead of going silent. Without Hyprland, window
		// detection is optional and stays inactive.
		if hyprlandAvailable() {
			return activity.DetectorResult{
				Active: true,
				Detail: "video detection degraded: hyprctl clients: " + err.Error(),
			}
		}
		return inactive // not running under Hyprland
	}
	var clients []videoClient
	if err := json.Unmarshal(out, &clients); err != nil {
		// A listing that cannot be parsed is not evidence of inactivity.
		return activity.DetectorResult{
			Active: true,
			Detail: "video detection degraded: hyprctl clients: " + err.Error(),
		}
	}
	// Collect the windows that show video. A window inhibiting idle is
	// independent evidence: return it immediately, never suppressed by a
	// paused player of the same app.
	type videoCandidate struct {
		client videoClient
		detail string
	}
	var candidates []videoCandidate
	for _, c := range clients {
		detail, ok := videoMatch(c)
		if !ok {
			continue
		}
		if c.InhibitingIdle {
			return activity.DetectorResult{Active: true, Detail: detail}
		}
		candidates = append(candidates, videoCandidate{client: c, detail: detail})
	}

	// A paused/stopped player that plausibly owns a window's app takes
	// precedence over fullscreen-only heuristics — but only for a single
	// candidate window of its class. With several candidates of the same class
	// it is ambiguous which window belongs to the paused player, so detection
	// fails safe to active instead of suppressing every candidate.
	for _, cand := range candidates {
		if pausedPlayerMatches(cand.client.Class, players) {
			sameClass := 0
			for _, other := range candidates {
				if strings.EqualFold(other.client.Class, cand.client.Class) {
					sameClass++
				}
			}
			if sameClass > 1 {
				return activity.DetectorResult{Active: true, Detail: cand.detail}
			}
			continue // exactly one candidate of this class: the paused player wins
		}
		return activity.DetectorResult{Active: true, Detail: cand.detail}
	}
	return inactive
}

// hyprlandAvailable reports whether a Hyprland compositor is plausibly
// running: HYPRLAND_INSTANCE_SIGNATURE is set in the environment, or an
// instance socket exists under `<runtimeDir>/hypr/`.
func hyprlandAvailable() bool {
	if os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") != "" {
		return true
	}
	return resolveHyprlandSignature(runtimeDir()) != ""
}

// pausedPlayerMatches reports whether a non-playing (paused or stopped) MPRIS
// player plausibly owns a window of the given class. The class is matched
// against each such player's identity and the suffix of its bus name after
// the last '.' using lowercase alphanumeric containment in either direction,
// with both strings at least two characters long. For example, the window
// class "brave-browser" matches identity "Brave" or bus suffix "brave", and
// "Mozilla Firefox" matches identity "firefox".
func pausedPlayerMatches(class string, players []MPRISPlayer) bool {
	normClass := normalizeAlnum(class)
	if len(normClass) < 2 {
		return false
	}
	for _, p := range players {
		if strings.EqualFold(p.Status, "Playing") {
			continue
		}
		for _, candidate := range []string{p.Identity, busNameSuffix(p.Name)} {
			norm := normalizeAlnum(candidate)
			if len(norm) < 2 {
				continue
			}
			if strings.Contains(normClass, norm) || strings.Contains(norm, normClass) {
				return true
			}
		}
	}
	return false
}

// normalizeAlnum lowercases s and drops every character that is not an ASCII
// letter or digit.
func normalizeAlnum(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// busNameSuffix returns the part of a D-Bus bus name after the last '.', or
// the whole name when it contains no '.'.
func busNameSuffix(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i+1:]
	}
	return name
}

// videoIsAudioOnly reports whether a (lowercased) MPRIS identity matches a
// known audio-only player as a case-insensitive substring.
func videoIsAudioOnly(identity string) bool {
	lower := strings.ToLower(identity)
	for _, audio := range videoAudioOnly {
		if strings.Contains(lower, audio) {
			return true
		}
	}
	return false
}

// videoMatch reports the active detail for a Hyprland window, if it shows
// video: a video player window that is fullscreen or inhibiting idle, or a
// browser window that is inhibiting idle or is fullscreen on a video site.
func videoMatch(c videoClient) (string, bool) {
	class := strings.ToLower(c.Class)

	for _, video := range videoWindowClasses {
		if class == video || strings.Contains(class, video) {
			if c.Fullscreen != 0 || c.InhibitingIdle {
				return videoWindowDetail(c), true
			}
			break // matched a video player class but window is not showing video
		}
	}

	for _, browser := range videoBrowserClasses {
		if strings.Contains(class, browser) {
			if c.InhibitingIdle || (c.Fullscreen != 0 && videoSiteRE.MatchString(c.Title)) {
				return videoWindowDetail(c), true
			}
			break
		}
	}
	return "", false
}

// videoWindowDetail renders the active detail for a matched window, with the
// title truncated to 80 characters.
func videoWindowDetail(c videoClient) string {
	title := []rune(c.Title)
	if len(title) > 80 {
		title = title[:80]
	}
	return fmt.Sprintf("video window: %s — %s", c.Class, string(title))
}
