// Unit gates for the canonical hash projection (design/02 §3.6, W16). No DB —
// these run under `go test -short`. They rope off the two drift traps the I-G
// §7 gate names: the TIMESTAMP trap (updated_at must not enter the hash) and the
// TITLE-PREFIX trap (the "#<nr>" derivat must be stripped before hashing).
package forge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// TestProjection_IssueFieldCount pins the SHAPE of issueProjection. Both
// generations that map onto it write the field list out by hand — ForgeIssueBase
// from the fetched IssueRemote, CtxIssueBase from the stored block — so a field
// added to the struct silently enters the hash on one side only unless someone
// mirrors it in both. Catching that was the sole job of a second, hash-only
// generation of the same mapping this package used to carry purely as a
// differential oracle; the pin binds the check to the CAUSE (the struct) instead
// of to a hand-kept copy of the mapping. When it goes red: add the new field to
// BOTH *IssueBase mappings and to the projection tests below, then bump want.
func TestProjection_IssueFieldCount(t *testing.T) {
	const want = 8 // title, body, state, labels, assignees, milestone, truncated_fields, body_cut (not hashed)
	if got := reflect.TypeOf(issueProjection{}).NumField(); got != want {
		t.Fatalf("issueProjection has %d fields, want %d — mirror the new field in "+
			"ForgeIssueBase AND CtxIssueBase before bumping this pin", got, want)
	}
}

// TestProjection_CutFields: a field ctx holds cut is part of the hash, on both
// sides alike, and an issue held whole hashes as it did before the field
// existed — every mapping recorded until then.
func TestProjection_CutFields(t *testing.T) {
	iss := IssueRemote{Number: 5, Title: "T", Body: "B", State: "open", Labels: []string{"l"}}
	const whole = `{"title":"T","body":"B","state":"open","labels":["l"],"assignees":[],"milestone":""}`
	fields, h, _, _ := ForgeIssueBase(iss)
	if string(fields) != whole {
		t.Errorf("a whole issue projects %s, want %s", fields, whole)
	}
	iss.Cut = []string{"labels"}
	_, cut, _, _ := ForgeIssueBase(iss)
	if cut == h {
		t.Error("the cut is not part of the hash")
	}
	b := &store.Block{Title: "#5 T", Content: "B", Metadata: map[string]any{"forge_state": "open", "labels": []any{"l"}, "truncated_fields": []any{"labels"}}}
	if _, got := CtxIssueBase(b, nil, false); got != cut {
		t.Error("the block's projection of a cut list is not the forge's")
	}
}

// TestProjection_BodyCut: the snapshots of a body that fills the cap say whether
// it is cut, on both sides alike and for issue and comment, those of a shorter
// one nothing, and the hash is the same in every case.
func TestProjection_BodyCut(t *testing.T) {
	full := strings.Repeat("b", store.MaxForgeBodyBytes)
	for _, c := range []struct {
		body string
		cut  bool
		note string
	}{{full + "more", true, `"body_cut":true`}, {full, false, `"body_cut":false`}, {"short", false, ""}} {
		capped, _ := store.CapForgeBody(c.body)
		b := &store.Block{Title: "#5 T", Content: capped, Metadata: map[string]any{"forge_state": "open", "truncated": c.cut}}
		bare := func(p any) string {
			raw, _ := json.Marshal(p)
			sum := sha256.Sum256(raw)
			return hex.EncodeToString(sum[:])
		}
		issue, issueH, _, _ := ForgeIssueBase(IssueRemote{Number: 5, Title: "T", Body: c.body, State: "open"})
		block, blockH := CtxIssueBase(b, nil, false)
		comment, commentH, _, _ := ForgeCommentBase(c.body)
		reply, replyH := CtxCommentBase(b)
		if string(issue) != string(block) || string(comment) != string(reply) {
			t.Errorf("a body of %d bytes: the two sides' snapshots differ", len(c.body))
		}
		for _, fields := range [][]byte{issue, comment} {
			if has := strings.Contains(string(fields), "body_cut"); has != (c.note != "") || !strings.Contains(string(fields), c.note) {
				t.Errorf("a body of %d bytes: the snapshot carries no %q or more", len(c.body), c.note)
			}
		}
		if want := bare(issueProjection{Title: "T", Body: capped, State: "open", Labels: []string{}, Assignees: []string{}}); issueH != want || blockH != want {
			t.Errorf("a body of %d bytes: the note is in the issue's hash", len(c.body))
		}
		if want := bare(commentProjection{Body: capped}); commentH != want || replyH != want {
			t.Errorf("a body of %d bytes: the note is in the comment's hash", len(c.body))
		}
	}
}

// TestProjection_TimestampIndependent (W16): two payloads that differ ONLY in
// updated_at hash identically — a projection that folded the timestamp in would
// re-fire on every re-fetch (the idempotency trap).
func TestProjection_TimestampIndependent(t *testing.T) {
	iss := IssueRemote{Number: 1, Title: "T", Body: "B", State: "open"}
	a := iss
	a.UpdatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b := iss
	b.UpdatedAt = time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	_, ha, _, _ := ForgeIssueBase(a)
	_, hb, _, _ := ForgeIssueBase(b)
	if ha != hb {
		t.Fatalf("projection is timestamp-dependent (W16): %s != %s", ha, hb)
	}
}

// TestProjection_PrefixStripped (§3.6 drift-killer): a stored block titled
// "#12 Fix bug" projects to the SAME hash as the prefix-free forge title
// "Fix bug". A raw-block-title projection would make ctxH != forgeH forever.
func TestProjection_PrefixStripped(t *testing.T) {
	_, forgeH, _, _ := ForgeIssueBase(IssueRemote{Number: 12, Title: "Fix bug", Body: "x", State: "open"})
	b := &store.Block{
		Title: "#12 Fix bug", Content: "x", WorkflowStatus: "backlog",
		Metadata: map[string]any{"forge_state": "open"},
	}
	_, ctxH := CtxIssueBase(b, []string{"done"}, true)
	if ctxH != forgeH {
		t.Fatalf("prefix not stripped ⇒ drift: ctxH=%s forgeH=%s", ctxH, forgeH)
	}
	// The local draft prefix "#L7 " must strip too.
	b.Title = "#L7 Fix bug"
	if _, got := CtxIssueBase(b, []string{"done"}, true); got != forgeH {
		t.Fatalf("local #L prefix not stripped: %s != %s", got, forgeH)
	}
}

// TestProjection_LabelsAssigneesSorted: set order does not change the hash.
func TestProjection_LabelsAssigneesSorted(t *testing.T) {
	_, h1, _, _ := ForgeIssueBase(IssueRemote{Number: 1, Title: "T", State: "open",
		Labels: []string{"b", "a"}, Assignees: []string{"y", "x"}})
	_, h2, _, _ := ForgeIssueBase(IssueRemote{Number: 1, Title: "T", State: "open",
		Labels: []string{"a", "b"}, Assignees: []string{"x", "y"}})
	if h1 != h2 {
		t.Fatalf("label/assignee order changed the hash: %s != %s", h1, h2)
	}
}

// TestProjection_StateFallback: with the registry unresolvable (registryOK=false)
// the ctx state comes from metadata.forge_state — so a freshly-pulled block still
// projects to its forge state (§4.5.4 fail-safe), matching forgeH.
func TestProjection_StateFallback(t *testing.T) {
	_, forgeH, _, _ := ForgeIssueBase(IssueRemote{Number: 3, Title: "T", Body: "B", State: "closed"})
	b := &store.Block{Title: "#3 T", Content: "B", WorkflowStatus: "",
		Metadata: map[string]any{"forge_state": "closed"}}
	if _, got := CtxIssueBase(b, nil, false); got != forgeH {
		t.Fatalf("fallback state projection mismatch: %s != %s", got, forgeH)
	}
}

// TestProjection_TerminalMeansClosed: a terminal workflow_status projects to
// "closed", a non-terminal to "open" (§4.5.4 binary forge state).
func TestProjection_TerminalMeansClosed(t *testing.T) {
	_, closedH, _, _ := ForgeIssueBase(IssueRemote{Number: 4, Title: "T", State: "closed"})
	_, openH, _, _ := ForgeIssueBase(IssueRemote{Number: 4, Title: "T", State: "open"})
	done := &store.Block{Title: "#4 T", WorkflowStatus: "done", Metadata: map[string]any{"forge_state": "open"}}
	if _, got := CtxIssueBase(done, []string{"done"}, true); got != closedH {
		t.Fatalf("terminal status did not project to closed: %s != %s", got, closedH)
	}
	prog := &store.Block{Title: "#4 T", WorkflowStatus: "in-progress", Metadata: map[string]any{"forge_state": "closed"}}
	if _, got := CtxIssueBase(prog, []string{"done"}, true); got != openH {
		t.Fatalf("non-terminal status did not project to open: %s != %s", got, openH)
	}
}

// TestParseIssueRefs pins the §4.5.7 body parser: bare "#<nr>" tokens are refs;
// word-adjacent, entity and double-hash forms are NOT.
func TestParseIssueRefs(t *testing.T) {
	body := "see #12 and #34, not word#5, not &#39; entity, dup #12, ##7 nope, end #8"
	got := parseIssueRefs(body)
	want := map[int64]bool{12: true, 34: true, 8: true}
	if len(got) != len(want) {
		t.Fatalf("refs = %v, want %v", got, want)
	}
	for n := range want {
		if !got[n] {
			t.Fatalf("missing ref #%d in %v", n, got)
		}
	}
	for _, bad := range []int64{5, 39, 7} {
		if got[bad] {
			t.Fatalf("false ref #%d parsed from %q", bad, body)
		}
	}
}
