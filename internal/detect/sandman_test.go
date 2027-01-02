package detect

import (
	"testing"

	"github.com/rafaelromao/suspender/internal/activity"
)

// TestGateSandmanOnOpenCode covers the rule that a Sandman run only counts as
// activity while an OpenCode session is actively working: a run with no
// active OpenCode session must not keep the machine awake, the same rule that
// already applies to reviewer runs.
func TestGateSandmanOnOpenCode(t *testing.T) {
	runActive := activity.DetectorResult{Active: true, Detail: "pid 10: sandman run"}
	runInactive := activity.DetectorResult{Detail: "no active sandman processes"}
	openCodeActive := activity.DetectorResult{Active: true, Detail: "opencode agent running (1 active session)"}
	openCodeInactive := activity.DetectorResult{Detail: "no active opencode processes"}

	tests := []struct {
		name     string
		sandman  activity.DetectorResult
		openCode activity.DetectorResult
		want     activity.DetectorResult
	}{
		{
			name:     "run with active opencode session stays active",
			sandman:  runActive,
			openCode: openCodeActive,
			want:     runActive,
		},
		{
			name:     "run without active opencode session is inactive",
			sandman:  runActive,
			openCode: openCodeInactive,
			want:     activity.DetectorResult{Detail: "sandman run without active opencode session"},
		},
		{
			name:     "no sandman process stays inactive without opencode session",
			sandman:  runInactive,
			openCode: openCodeInactive,
			want:     runInactive,
		},
		{
			name:     "no sandman process stays inactive with opencode session",
			sandman:  runInactive,
			openCode: openCodeActive,
			want:     runInactive,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := GateSandmanOnOpenCode(tc.sandman, tc.openCode); got != tc.want {
				t.Errorf("GateSandmanOnOpenCode(%+v, %+v) = %+v, want %+v",
					tc.sandman, tc.openCode, got, tc.want)
			}
		})
	}
}