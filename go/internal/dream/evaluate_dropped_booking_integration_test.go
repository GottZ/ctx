//go:build integration

// Issue #619, a decision: an answer whose links all fail the answer filter —
// too weak for their write gate, or to a block the prompt did not show — is
// booked like the answer that names no link, a completed eval on the inert
// back-off, with commentary after its JSON or without. The measurement behind
// it is at noteDroppedInvalid. Rig: links_version_integration_test.go.
package dream_test

import (
	"testing"
	"time"
)

func TestDreamAnswerWithoutAUsableLinkIsBookedInert(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(rig *lvRig) string
	}{
		{"below the gate", func(rig *lvRig) string {
			return `[{"target_id":"` + rig.other + `","type":"topical","confidence":0.45}]`
		}},
		{"below the gate, then commentary", func(rig *lvRig) string {
			return `[{"target_id":"` + rig.other + `","type":"topical","confidence":0.45}]` + "\n\nReasoning: only a loose thematic overlap."
		}},
		{"a target the prompt did not show, then commentary", func(*lvRig) string {
			return `[{"target_id":"01a00000-0000-7000-8000-000000000001","type":"topical","confidence":0.95}]` + "\n\nReasoning: both name the crane."
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLVRig(t)
			rig.answer(crEvalMarker, func() (string, error) { return tc.answer(rig), nil })
			if c := rig.start().wait(t); c.err != nil || c.written != 0 {
				t.Fatalf("cycle: written=%d err=%v, want a completed cycle without a link", c.written, c.err)
			}
			if b := rig.booking(t); b.evalCount != 1 || !b.inert || b.cooldown < 24*time.Hour {
				t.Errorf("the source is booked %+v, want one completed eval on the inert back-off", b)
			}
			if p := rig.pick(t); p != nil {
				t.Errorf("%q is due right after the cycle", p.Title)
			}
		})
	}
}
