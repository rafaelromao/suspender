// Audio activity detection via MPRIS, PulseAudio sinks and sink inputs.
package detect

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
)

const (
	defaultSampleDuration = 300 * time.Millisecond
	defaultSampleRate     = 8000

	// audibleThreshold is the minimum absolute amplitude (of a full-scale
	// int16) counted as signal.
	audibleThreshold = 8

	maxRunningSinks = 16
)

// AudioDetector reports whether any audio is currently audible.
// It checks MPRIS players first, then running PulseAudio sinks sampled with
// parec, and finally falls back to uncorked sink inputs when parec produced
// no audio for any sink (e.g. parec is not installed).
type AudioDetector struct {
	Runner         CommandRunner // defaults to ExecRunner when nil
	SampleDuration time.Duration // per-sink capture window; defaults to 300ms
	SampleRate     int           // parec sample rate; defaults to 8000
}

// Check reports whether audio is audible right now.
func (d AudioDetector) Check(ctx context.Context) activity.DetectorResult {
	runner := d.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	sampleDuration := d.SampleDuration
	if sampleDuration <= 0 {
		sampleDuration = defaultSampleDuration
	}
	rate := d.SampleRate
	if rate <= 0 {
		rate = defaultSampleRate
	}

	players, scanErr := scanMPRIS(ctx, runner)
	result := audioCheckWithPlayers(ctx, runner, players, sampleDuration, rate)

	// Fail-safe: MPRIS scanning degraded (a bus error while the user session
	// bus is present, or an unreadable player status) and nothing was found
	// audible — report degraded activity instead of silence.
	if !result.Active && scanErr != nil {
		return activity.DetectorResult{
			Active: true,
			Detail: "audio detection degraded: " + scanErr.Error(),
		}
	}
	return result
}

// audioCheckWithPlayers reports whether audio is audible given an already
// scanned list of MPRIS players. It does not rescan MPRIS, so callers that
// scanned once (AudioDetector.Check, MediaDetector) share a single scan.
func audioCheckWithPlayers(ctx context.Context, runner CommandRunner, players []MPRISPlayer, sampleDuration time.Duration, rate int) activity.DetectorResult {
	// MPRIS wins outright: any player that is playing is activity.
	for _, p := range players {
		if strings.EqualFold(p.Status, "Playing") {
			return activity.DetectorResult{Active: true, Detail: "MPRIS playing: " + p.Identity}
		}
	}

	// List sinks.
	out, err := runner.Run(ctx, "pactl", "list", "short", "sinks")
	if err != nil {
		// Any pactl failure while an audio server is plausibly present is
		// degraded detection (a missing pactl binary included: the audio
		// integration may simply be uninstalled). Without a server socket it
		// is plain inactivity.
		if audioServerPresent() {
			return activity.DetectorResult{
				Active: true,
				Detail: "audio detection degraded: pactl list sinks: " + err.Error(),
			}
		}
		return activity.DetectorResult{Active: false, Detail: "no active audio"}
	}
	if len(strings.TrimSpace(string(out))) == 0 {
		return activity.DetectorResult{Active: false, Detail: "no active audio"}
	}
	sinks := runningSinks(string(out))
	if len(sinks) == 0 {
		return activity.DetectorResult{Active: false, Detail: "no active audio"}
	}

	// Sample each running sink's monitor source. parec runs until the sample
	// window expires, so a timeout error with captured bytes is normal. Any
	// sink that yields no PCM bytes (missing parec, immediate failure,
	// timeout before data) is a capture failure.
	failedCapture := false
	for _, sink := range sinks {
		sampleCtx, cancel := context.WithTimeout(ctx, sampleDuration)
		pcm, _ := runner.Run(sampleCtx, "parec",
			"--device="+sink+".monitor",
			"--format=s16le",
			"--rate="+strconv.Itoa(rate),
			"--channels=1",
			"--latency-msec=20",
		)
		cancel()
		if len(pcm) > 0 {
			if hasAudibleSignal(pcm, audibleThreshold) {
				return activity.DetectorResult{Active: true, Detail: "audio signal on " + sink}
			}
		} else {
			failedCapture = true
		}
	}

	if failedCapture {
		// parec yielded nothing for at least one sink (missing binary or
		// immediate failure): fall back once to sink input state.
		fallback, fbErr := sinkInputFallback(ctx, runner)
		if fallback.Active {
			return fallback
		}
		if fbErr != nil && audioServerPresent() {
			return activity.DetectorResult{
				Active: true,
				Detail: "audio detection degraded: sink-input fallback: " + fbErr.Error(),
			}
		}
		return activity.DetectorResult{Active: false, Detail: "no audible audio"}
	}
	return activity.DetectorResult{Active: false, Detail: "no audible audio"}
}

// audioServerPresent reports whether a PulseAudio/PipeWire server socket is
// plausibly present in the runtime directory (`pulse/native` or `pipewire-0`).
func audioServerPresent() bool {
	dir := runtimeDir()
	for _, name := range []string{"pulse/native", "pipewire-0"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// runningSinks parses `pactl list short sinks` output and returns the names
// of sinks in RUNNING state, capped at maxRunningSinks. Fields are
// whitespace separated; the sink name is field 1 and the state the last one.
func runningSinks(out string) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if fields[len(fields)-1] == "RUNNING" {
			names = append(names, fields[1])
			if len(names) >= maxRunningSinks {
				break
			}
		}
	}
	return names
}

// sinkInputFallback inspects `pactl list sink-inputs` when parec captured no
// audio for some sink: a sink input that is neither corked nor muted counts as
// audible activity. The error is non-nil when the pactl command itself fails
// (callers can combine it with audioServerPresent to detect degradation).
func sinkInputFallback(ctx context.Context, runner CommandRunner) (activity.DetectorResult, error) {
	inactive := activity.DetectorResult{Active: false, Detail: "no audible audio"}
	if ctx.Err() != nil {
		return inactive, nil
	}
	out, err := runner.Run(ctx, "pactl", "list", "sink-inputs")
	if err != nil {
		return inactive, err
	}
	if len(strings.TrimSpace(string(out))) == 0 {
		return inactive, nil
	}
	for _, block := range strings.Split(string(out), "\n\n") {
		if !strings.Contains(block, "Corked: no") || strings.Contains(block, "Mute: yes") {
			continue
		}
		name := inputName(block)
		if name == "" {
			name = "unknown"
		}
		return activity.DetectorResult{Active: true, Detail: "uncorked sink input: " + name}, nil
	}
	return inactive, nil
}

// inputName extracts the value of application.name (or media.name when
// absent) from a `pactl list sink-inputs` block, stripping surrounding
// quotes. It returns "" when neither property is present.
func inputName(block string) string {
	for _, key := range []string{"application.name", "media.name"} {
		prefix := key + " = "
		for _, line := range strings.Split(block, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, prefix) {
				continue
			}
			val := strings.TrimSpace(trimmed[len(prefix):])
			if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
				return val[1 : len(val)-1]
			}
			return val
		}
	}
	return ""
}

// hasAudibleSignal reports whether a little-endian signed 16-bit mono PCM
// buffer contains at least one sample whose absolute value exceeds threshold.
// Buffers shorter than two bytes are always false.
func hasAudibleSignal(pcm []byte, threshold int) bool {
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(pcm[i : i+2])))
		if v < 0 {
			v = -v
		}
		if v > threshold {
			return true
		}
	}
	return false
}
