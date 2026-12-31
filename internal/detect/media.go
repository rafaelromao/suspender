// MediaDetector combines audio and video detection with a single MPRIS scan.
package detect

import (
	"context"
	"time"

	"github.com/rafaelromao/suspender/internal/activity"
)

// MediaDetector reports audio and video activity together. It scans MPRIS
// once and shares the player list with both sub-checks, so a paused player
// can inform both sides (for example suppressing a paused window while an
// audio sink is silent).
type MediaDetector struct {
	Runner         CommandRunner
	SampleDuration time.Duration
	SampleRate     int
}

// Check returns the audio and video detector results.
func (d MediaDetector) Check(ctx context.Context) (audio, video activity.DetectorResult) {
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

	audio = audioCheckWithPlayers(ctx, runner, players, sampleDuration, rate)
	video = videoCheckWithPlayers(ctx, runner, players)
	if scanErr != nil && !video.Active {
		video = activity.DetectorResult{
			Active: true,
			Detail: "video detection degraded: " + scanErr.Error(),
		}
	}
	return audio, video
}
