// Package activity aggregates detector results into a point-in-time snapshot.
package activity

import "time"

// DetectorResult is the outcome of a single activity detector.
type DetectorResult struct {
	Active bool   `json:"active"`
	Detail string `json:"detail,omitempty"`
}

// Snapshot is a point-in-time view of all activity detectors.
type Snapshot struct {
	Time     time.Time      `json:"time"`
	Input    DetectorResult `json:"input"`
	Audio    DetectorResult `json:"audio"`
	Video    DetectorResult `json:"video"`
	OpenCode DetectorResult `json:"opencode"`
	Claude   DetectorResult `json:"claude"`
	Sandman  DetectorResult `json:"sandman"`
}

// Any reports whether any detector is active.
func (s Snapshot) Any() bool {
	for _, d := range s.all() {
		if d.Active {
			return true
		}
	}
	return false
}

// Reasons returns the names of active detectors in fixed order:
// input, audio, video, opencode, claude, sandman. The result is empty but
// non-nil when no detector is active.
func (s Snapshot) Reasons() []string {
	results := s.all()
	reasons := make([]string, 0, len(results))
	for i, d := range results {
		if d.Active {
			reasons = append(reasons, detectorNames[i])
		}
	}
	return reasons
}

var detectorNames = [6]string{"input", "audio", "video", "opencode", "claude", "sandman"}

func (s Snapshot) all() [6]DetectorResult {
	return [6]DetectorResult{s.Input, s.Audio, s.Video, s.OpenCode, s.Claude, s.Sandman}
}
