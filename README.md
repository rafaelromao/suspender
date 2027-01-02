# suspender

A Linux CLI that keeps your computer awake while you are using it — or while an AI agent is working — and suspends it when it has been idle.

`suspender` checks for computer activity every 10 minutes (by default). If two consecutive checks find no activity, it runs `systemctl suspend`. Activity includes keyboard/mouse/touch input, playing audio, playing video, and running AI agent sessions such as OpenCode, Claude Code, and Sandman.

## How it works

The daemon loop works as follows:

1. Waits one full interval before the first check (no immediate suspend on start).
2. Each check is scheduled against a deadline, and every external command is bounded by a timeout (default 5s; an earlier parent deadline still wins): detector collection is bounded at 15s and the suspend command at 30s, so a hung detector or a stuck `systemctl suspend` cannot stall the loop.
3. Before collecting, the check consumes the input events seen since the previous check. Input is rechecked after collection and again immediately before any suspend decision, so input arriving during detector work still prevents the suspend.
4. Any detected activity resets the consecutive-idle counter to 0.
5. Two consecutive checks with no activity runs `systemctl suspend`. After a successful suspend the idle counter resets; an unattended wake still requires two fresh consecutive idle checks before suspending again.

The idle state is persisted atomically to `$XDG_STATE_HOME/suspender/state.json` (falling back to `~/.local/state/suspender/state.json`), giving `suspender status` and the logs a record of the daemon's activity. Restarting the daemon resets the consecutive-idle counter for safety. A per-user runtime lock at `$XDG_RUNTIME_DIR/suspender.lock` (falling back to `$TMPDIR/suspender-<uid>.lock`) prevents duplicate daemons; it is independent of `--state-file`. `SIGINT` and `SIGTERM` are handled for clean shutdown.

Use `--dry-run` if you want to watch what would happen without any risk of suspending.

## Installation

Requirements:

- Linux with systemd (`systemctl suspend`)
- Go 1.22+ (to build from source; standard library only, no external dependencies)
- Optional: PipeWire/PulseAudio (`pactl`, `parec`), MPRIS (`busctl`), Hyprland (`hyprctl`)

For the input detector to read `/dev/input/event*`, your user must be in the `input` group:

```bash
sudo usermod -aG input "$USER"
```

Log out and back in (or reboot) for the group change to take effect.

Build and install:

```bash
git clone https://github.com/rafaelromao/suspender
cd suspender
make build      # produces bin/suspender
make test
make install   # installs to ~/.local/bin by default; sudo make install PREFIX=/usr/local for a system-wide install
```

`make install` copies the binary to `$(PREFIX)/bin/suspender` (default `~/.local/bin`). `make uninstall` and `make clean` are also available.

Once published, you can also install with:

```bash
go install github.com/rafaelromao/suspender@latest
```

## Usage

### Daemon

```bash
suspender run [--interval 10m] [--threshold 2] [--dry-run] [--state-file PATH]
```

Running `suspender` with no arguments is equivalent to `suspender run`.

- `--interval` — time between activity checks (default `10m`)
- `--threshold` — consecutive idle checks before suspending (default `2`)
- `--dry-run` — log that it would suspend, but never suspend
- `--state-file` — override the default state file path

### One-shot diagnostic

```bash
suspender check [--json] [--input-window 300ms]
```

Samples input devices for `--input-window`, runs all detectors once, and prints a table (or JSON with `--json`). This is diagnostic only: it does **not** modify the daemon state and never suspends.

### Status

```bash
suspender status [--json] [--state-file PATH]
```

Prints the last state persisted by the daemon: idle counter, last check time, and detector details. When no state has been recorded yet, `status --json` prints JSON `null`.

### Systemd user service

```bash
suspender service install [--enable] [--now]
suspender service uninstall
```

`install` writes the unit to `$XDG_CONFIG_HOME/systemd/user/suspender.service` (default `~/.config/systemd/user/suspender.service`) and runs `systemctl --user daemon-reload`. With `--enable` it also enables the unit; `--now` implies enable and starts it immediately.

Optional flags:

- `--unit-path PATH` — write the unit to a different path. The path must be absolute, end in `.service`, and be inside systemd's user unit directory (`$XDG_CONFIG_HOME/systemd/user`, default `~/.config/systemd/user`). Paths outside it, invalid unit names, non-canonical paths (redundant `.`, `..`, or duplicate separators, e.g. symlink/`..` traversal), and symlinked unit paths are rejected, so a same-named unit outside the directory can no longer be targeted.
- `--binary PATH` — set the binary the unit runs (default: the current suspender executable, with symlinks resolved). Must be an absolute path.

The `suspender` flags can also be passed without the `run` subcommand, e.g. `suspender --dry-run`; add them to the unit's `ExecStart` to run the service with custom flags.

The service is **not** enabled automatically unless you pass `--enable` or `--now`. Typical usage:

```bash
suspender service install --now
journalctl --user -u suspender -f
```

`suspender service uninstall` disables and stops the unit and removes the unit file, propagating failures; if disabling fails the unit file is left in place. Uninstall remains idempotent when the unit file is missing.

### Other commands

```bash
suspender version
suspender help
```

## Activity detectors

### Input

Reads Linux evdev devices (`/dev/input/event*`) directly — the user must be in the `input` group, but no root daemon is required. Detection is capability-aware via evdev ioctls, and only genuine keyboard and pointer devices qualify: keyboards expose `EV_KEY` with common keyboard keys (A, Enter, Space, Shift, Ctrl), and pointers expose `EV_REL` with `BTN_LEFT`/`BTN_RIGHT`, or `EV_ABS` with `BTN_TOUCH`, `BTN_TOOL_FINGER`, `BTN_STYLUS`, `BTN_TOOL_PEN`, or `BTN_LEFT`. Gamepads, joysticks, accelerometers, power-button-only, and headphone-jack devices are ignored.

**Fail-safe:** if zero readable genuine keyboard/pointer devices exist, or monitoring is lost, suspender reports input as active and blocks suspend rather than suspending blindly. This also covers partial loss: if a previously seen category (keyboard or pointer) disappears while the other remains. Reader goroutines are joined on shutdown.

### Audio

- Samples all running sinks (up to 16) via `pactl` + `parec`, looking for actual non-silent PCM signal. This deliberately avoids counting applications (like OpenCode) that hold a silent audio stream open.
- Checks MPRIS `PlaybackStatus=Playing`.
- Falls back to parsing uncorked sink inputs whenever running-sink capture yields no PCM — not only when `parec` is unavailable.
- No audio server socket means inactive, and a missing `pactl` or `busctl` means inactive only when no audio server or user D-Bus session is present. If the corresponding integration is plausibly present, any command failure — including command-not-installed — is fail-safe: audio is reported Active with an `audio detection degraded:` detail. The same applies to MPRIS bus or property failures while a user D-Bus session exists.

### Video

- MPRIS players in `Playing` state for non-audio-only players, detected via `busctl --user` (no `playerctl` dependency).
- An explicit non-playing (paused/stopped) MPRIS state for an app suppresses the corresponding fullscreen-only matching Hyprland window heuristics, but only when that window is the sole candidate window of its class. Windows with independent `InhibitingIdle` evidence are never suppressed, and multiple matching candidate windows of the same class are not suppressed (fail-safe Active).
- On Hyprland: fullscreen browser titles matching video sites, video-player window classes, and idle-inhibited video/browser windows via `hyprctl clients -j`.
- No Hyprland session means inactive, and a missing `hyprctl` means inactive only when no Hyprland socket/signature is present. If Hyprland is plausibly present, any `hyprctl` failure — including command-not-installed — or malformed JSON is fail-safe: video is reported Active with a `video detection degraded:` detail.
- Audio and video share a single MPRIS scan.

### OpenCode

Direct or interpreter-launched (`node`/`nodejs`/`bun`/`deno`/`python`/`python3`) `opencode run ...` foreground processes count as active while alive. An interactive OpenCode TUI process open on its own does **not** count as active. Info subcommands are excluded.

For TUI or background server processes (`serve --service`, `serve --stdio`), suspender reads the OpenCode v2 background service state from `$XDG_STATE_HOME/opencode/service.json` (falling back to `~/.local/state/opencode/service.json`) and queries the server's `GET /api/session/active` endpoint with Basic auth to check whether any agent session is running right now. Non-empty active sessions mean Active with the detail `opencode agent running (N active session(s))`; an empty list means inactive — `opencode open, no active agent session` when a TUI is open, `no active opencode processes` otherwise. If the service state or API fails while a TUI or server process is present, detection fails safe: OpenCode is reported Active with an `opencode detection degraded:` detail. With no OpenCode processes at all, OpenCode is inactive without querying the service (stale state is ignored). Session ids and titles are never included in detector details.

### Claude

Direct or interpreter-launched `claude`, `claude.exe`, or `claude-code` sessions. MCP helper-only processes and version/help invocations are excluded. Claude remains process-based: any live interactive process counts as active even if the session itself is idle.

### Sandman

A `sandman run` counts as active only while an OpenCode session is actively working; a run without one is inactive, like reviewer runs. `sandman review` still never counts on its own: the persistent review daemon is excluded, because review agents are detected via their OpenCode/Claude child processes.

Detection policy: only processes owned by the current user are inspected (other users are ignored), while same-UID processes — including rootless container agents — are included. Claude remains process-based: any live session process counts as active, a conservative choice even if the session is currently idle. Sandman runs are no longer purely process-based: a `sandman run` counts as active only while an OpenCode session is actively working. An OpenCode TUI process is the exception, judged via the background service API described above. Detector details show the PID and a safe tool label only, never full arguments or prompts. `suspender check` and `suspender status` show each detector's details; the daemon logs show activity reasons and idle progress.

## Safety notes

- Try `suspender check --json` and `suspender run --dry-run` before committing to the real daemon.
- The input detector fails safe: zero readable genuine keyboard/pointer devices — including after devices disconnect or a category is partially lost — means suspend is blocked, not forced.
- Media detection fails safe: if an audio server, user D-Bus session, or Hyprland socket exists but detection fails — including a missing `pactl`, `busctl`, or `hyprctl` — the detector reports degraded activity (Active with a `detection degraded` detail) instead of silence.
- Suspender suspends the computer; it does not lock the screen itself. Rely on your desktop's lock-on-suspend behavior or `hypridle` for that.

## Limitations

- Keyboard/mouse/touch input works on Wayland and X11 via evdev.
- Fullscreen video without MPRIS metadata is only detected on Hyprland.
- Claude detection is process-based: a live session process counts as active even if the session itself is not doing anything. Sandman runs are process-based but gated: they count as active only while an OpenCode session is actively working.
- OpenCode detection beyond processes requires the OpenCode v2 background service HTTP API and state file; if that service is unavailable while a TUI or server process exists, detection fails safe (Active with a `detection degraded` detail).

## Development

```bash
make build   # go build -trimpath -o bin/suspender .
make test    # go test -race ./...
make vet     # go vet ./...
```

## License

MIT. See [LICENSE](LICENSE).