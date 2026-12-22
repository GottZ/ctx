//go:build integration

// The body of an issue or of a comment the pull holds cut at
// store.MaxForgeBodyBytes is noted as cut wherever the push reads it, and is
// never sent as if it were the whole text the forge holds.
//
//	go test -tags=integration ./internal/forge/ -run 'TestCutBody|TestAWholeBody' -count=1 -v
package forge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/store"
)

// longBody is a body the pull cuts.
var longBody = strings.Repeat("c", store.MaxForgeBodyBytes+5000)

// cutEntity is one entity of the fake forge whose body a test drives: issue
// #5, or comment 77 on it.
type cutEntity struct {
	i491Env
	kind string
	n    int64
}

func eachCutEntity(t *testing.T, slug, body string, run func(t *testing.T, e cutEntity)) {
	for _, kind := range []string{entityKindIssue, entityKindComment} {
		t.Run(kind, func(t *testing.T) {
			if testing.Short() {
				t.Skip("integration test")
			}
			issue := fakeIssue{Title: "Crane", Body: "b"}
			if kind == entityKindIssue {
				issue.Body = body
			}
			e := cutEntity{i491Env: i491Setup(t, slug+kind[:1], "", issue), kind: kind, n: 5}
			if kind == entityKindComment {
				e.n = 77
				e.gh.addComment(77, 5, body)
				if r := e.pullAll(t); r.Applied != 1 {
					t.Fatalf("the pull of the comment: %+v", r)
				}
			}
			run(t, e)
		})
	}
}

// pullAll applies everything the forge lists, issues and comments.
func (e i491Env) pullAll(t *testing.T) ApplyResult {
	t.Helper()
	ctx := context.Background()
	res := e.pullOn(t, e.pool)
	page, err := e.gh.client().ListCommentsSince(ctx, e.gh.repo(), time.Time{}, "")
	if err != nil {
		t.Fatalf("fetch the comments: %v", err)
	}
	r, err := e.applier(e.pool).ApplyComments(ctx, e.proj, page.Comments)
	if err != nil {
		t.Fatalf("pull of the comments: %v", err)
	}
	return ApplyResult{Applied: res.Applied + r.Applied, Conflicts: res.Conflicts + r.Conflicts}
}

func (e cutEntity) block(t *testing.T) (*store.Block, bool) {
	t.Helper()
	_, flagged, b := e.i474mBlock(t, e.kind, e.n)
	return b, flagged
}

// write is a local write of the entity's block by its id (manage update).
func (e cutEntity) write(t *testing.T, d store.UpdateBlockData) {
	t.Helper()
	b, _ := e.block(t)
	if _, _, err := store.UpdateBlock(context.Background(), e.pool, b.ID, d, []string{e.proj.Scope}); err != nil {
		t.Fatalf("local write: %v", err)
	}
}

func (e cutEntity) onForge(t *testing.T) string {
	t.Helper()
	if e.kind == entityKindComment {
		return e.gh.comment(t, e.n).Body
	}
	return e.gh.issue(t, e.n).Body
}

func (e cutEntity) remoteEdit(t *testing.T, body string) {
	t.Helper()
	if e.kind == entityKindComment {
		e.gh.editComment(t, e.n, body)
		return
	}
	e.gh.edit(t, e.n, func(f *fakeIssue) { f.Body = body })
}

func (e cutEntity) resolveTo(direction string) error {
	b := ""
	if err := e.pool.QueryRow(context.Background(), `SELECT block_id::text FROM context_project_sync_map WHERE entity_kind = $1 AND forge_id = $2`, e.kind, e.n).Scan(&b); err != nil {
		return err
	}
	_, err := e.resolverOn(e.pool).ResolveConflict(context.Background(), e.proj, b, direction, "", store.AuditStamp{})
	return err
}

// wantNotSent pushes a local edit of a body held cut: it is flagged, and the
// forge keeps its text.
func (e cutEntity) wantNotSent(t *testing.T, whole string) {
	t.Helper()
	r := e.pushOn(t, e.pool)
	if r.Pushed != 0 || r.Conflicts != 1 {
		t.Errorf("the push of a body held cut: %+v, want the flag and nothing sent", r)
	}
	if got := e.onForge(t); got != whole {
		t.Errorf("the forge holds %d bytes after the push, want its own %d", len(got), len(whole))
	}
}

// fromBefore turns the entity's rows into what an earlier release left: a
// base without the note that the body is cut, and a comment's block without
// one either.
func (e cutEntity) fromBefore(t *testing.T) {
	t.Helper()
	b, _ := e.block(t)
	fields, hash := issueProjectionJSON(issueProjection{Title: "Crane", Body: b.Content, State: "open"})
	if e.kind == entityKindComment {
		fields, hash = commentProjectionJSON(commentProjection{Body: b.Content})
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_project_sync_map
		SET base_hash = $2, metadata = jsonb_build_object('base_fields', $3::jsonb) WHERE block_id = $1::uuid`, b.ID, hash, string(fields)); err != nil {
		t.Fatal(err)
	}
	if e.kind == entityKindComment {
		e.dropNote(t)
	}
}

// baseNote is what the base of the entity's mapping says of its body.
func (e cutEntity) baseNote(t *testing.T) (note string) {
	t.Helper()
	if err := e.pool.QueryRow(context.Background(), `SELECT COALESCE(metadata->'base_fields'->>'body_cut', '') FROM context_project_sync_map WHERE entity_kind = $1 AND forge_id = $2`,
		e.kind, e.n).Scan(&note); err != nil {
		t.Fatal(err)
	}
	return note
}

// dropNote takes the note off the block, as a write that replaced the
// metadata did before the key was ctx's.
func (e cutEntity) dropNote(t *testing.T) {
	t.Helper()
	b, _ := e.block(t)
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_blocks SET metadata = metadata - 'truncated' WHERE id = $1::uuid`, b.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCutBodyIsNotPushed(t *testing.T) {
	eachCutEntity(t, "cbn", longBody, func(t *testing.T, e cutEntity) {
		if b, _ := e.block(t); b.Metadata["truncated"] != true || len(b.Content) != store.MaxForgeBodyBytes {
			t.Errorf("the pull left truncated %v over %d bytes, want the note over the cut text", b.Metadata["truncated"], len(b.Content))
		}
		if r := e.pullAll(t); r.Applied+r.Conflicts != 0 {
			t.Errorf("the same version again: %+v, want nothing", r)
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.wantNotSent(t, longBody)
		if err := e.resolveTo(ResolveLocal); !errors.Is(err, ErrLocalTruncated) {
			t.Errorf("keeping the local text: %v, want ErrLocalTruncated", err)
		}
		if err := e.resolveTo(ResolveRemote); err != nil {
			t.Fatalf("taking the forge's: %v", err)
		}
		e.pullAll(t)
		if b, flagged := e.block(t); flagged || b.Content != longBody[:store.MaxForgeBodyBytes] || b.Metadata["truncated"] != true {
			t.Errorf("after the forge's version was taken: flagged %v, %d bytes, truncated %v", flagged, len(b.Content), b.Metadata["truncated"])
		}
		// A text that fits comes whole, and a local edit of it goes out.
		e.remoteEdit(t, "short")
		e.pullAll(t)
		if b, _ := e.block(t); b.Metadata["truncated"] != false || b.Content != "short" {
			t.Errorf("a text that fits: %q, truncated %v", b.Content, b.Metadata["truncated"])
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.onForge(t) != "a local text" {
			t.Errorf("the push of a whole text: %+v, the forge holds %q", r, e.onForge(t))
		}
	})
}

// What an earlier release stored without the note is recognised: by the push
// alone, and by the next pull that lists the entity, which writes the note and
// leaves an unpushed local change as it is.
func TestCutBodyOfAnEarlierReleaseIsNotPushed(t *testing.T) {
	for name, pull := range map[string]bool{"the push alone": false, "after a pull": true} {
		t.Run(name, func(t *testing.T) {
			eachCutEntity(t, "cbe", longBody, func(t *testing.T, e cutEntity) {
				e.fromBefore(t)
				e.dropNote(t)
				if pull {
					if r := e.pullAll(t); r.Conflicts != 0 {
						t.Errorf("the pull of the same version: %+v, want no flag", r)
					}
					if b, _ := e.block(t); b.Metadata["truncated"] != true {
						t.Errorf("the pull left truncated %v, want the note", b.Metadata["truncated"])
					}
				}
				e.write(t, store.UpdateBlockData{Content: str("a local text")})
				if pull {
					if r := e.pullAll(t); r.Applied+r.Conflicts != 0 {
						t.Errorf("a pull over the unpushed text: %+v, want it left to the push", r)
					}
				}
				e.wantNotSent(t, longBody)
			})
		})
	}
	t.Run("a pull under an unpushed change", func(t *testing.T) {
		eachCutEntity(t, "cbu", longBody, func(t *testing.T, e cutEntity) {
			e.fromBefore(t)
			if e.kind == entityKindIssue {
				// A change beside the body goes out without it, as ever.
				e.edit(t, store.IssueUpdate{Title: str("Heron")})
				if r := e.pullAll(t); r.Applied+r.Conflicts != 0 {
					t.Errorf("the pull over a local title: %+v, want nothing", r)
				}
				if r := e.pushOn(t, e.pool); r.Pushed != 1 || r.Conflicts != 0 {
					t.Errorf("the push of the title: %+v", r)
				}
				if got := e.gh.issue(t, 5); got.Title != "Heron" || got.Body != longBody {
					t.Errorf("the forge holds %q and %d bytes", got.Title, len(got.Body))
				}
				if got := e.baseNote(t); got != "true" {
					t.Errorf("the base the push recorded says body_cut %q, want true", got)
				}
			}
			e.write(t, store.UpdateBlockData{Content: str("a local text")})
			if r := e.pullAll(t); r.Applied+r.Conflicts != 0 {
				t.Errorf("the pull over a local text: %+v, want nothing", r)
			}
			if b, _ := e.block(t); b.Metadata["truncated"] != true || b.Content != "a local text" {
				t.Errorf("the pull left %q, truncated %v", b.Content, b.Metadata["truncated"])
			}
			e.wantNotSent(t, longBody)
		})
	})
}

// A body that fills the cap and grows on the forge is cut to the very text the
// block holds: the note comes all the same.
func TestCutBodyThatLooksUnchangedIsNoted(t *testing.T) {
	eachCutEntity(t, "cbg", longBody[:store.MaxForgeBodyBytes], func(t *testing.T, e cutEntity) {
		if b, _ := e.block(t); b.Metadata["truncated"] != false || e.baseNote(t) != "false" {
			t.Errorf("a body that fills the cap: truncated %v, body_cut %q of the base, want false", b.Metadata["truncated"], e.baseNote(t))
		}
		e.remoteEdit(t, longBody)
		if r := e.pullAll(t); r.Conflicts != 0 {
			t.Errorf("the pull of the grown body: %+v", r)
		}
		if b, _ := e.block(t); b.Metadata["truncated"] != true {
			t.Errorf("after it grew on the forge: truncated %v, want true", b.Metadata["truncated"])
		}
		if got := e.baseNote(t); got != "true" {
			t.Errorf("the base says body_cut %q, want true", got)
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.wantNotSent(t, longBody)
	})
}

// A release before the note computes the hash without it and pushes a comment
// whose base it does not find: what it reads of a cut body is what it wrote.
func TestCutBodyKeepsTheHashOfTheReleaseBefore(t *testing.T) {
	eachCutEntity(t, "cbh", longBody, func(t *testing.T, e cutEntity) {
		cut := longBody[:store.MaxForgeBodyBytes]
		want := any(struct {
			Body string `json:"body"`
		}{cut})
		if e.kind == entityKindIssue {
			want = struct {
				Title     string   `json:"title"`
				Body      string   `json:"body"`
				State     string   `json:"state"`
				Labels    []string `json:"labels"`
				Assignees []string `json:"assignees"`
				Milestone string   `json:"milestone"`
			}{"Crane", cut, "open", []string{}, []string{}, ""}
		}
		raw, _ := json.Marshal(want)
		sum := sha256.Sum256(raw)
		if base, _, _, _ := readMapping(t, e.pool, e.proj.ID, e.kind, e.n); base != hex.EncodeToString(sum[:]) {
			t.Errorf("the base's hash carries the note")
		}
	})
}

// Over an unknown base the texts decide whether both sides agree, not the note
// on the block, which an earlier release left out.
func TestCutBodyOverAnUnknownBaseIsNoted(t *testing.T) {
	eachCutEntity(t, "cbt", longBody, func(t *testing.T, e cutEntity) {
		e.dropNote(t)
		b, _ := e.block(t)
		if _, err := e.pool.Exec(context.Background(), `UPDATE context_project_sync_map SET base_hash = $2, metadata = '{}' WHERE block_id = $1::uuid`, b.ID, store.UnknownBaseHash); err != nil {
			t.Fatal(err)
		}
		if r := e.pullAll(t); r.Conflicts != 0 {
			t.Errorf("the pull: %+v, want no flag over the same text", r)
		}
		if b, flagged := e.block(t); flagged || b.Metadata["truncated"] != true {
			t.Errorf("flagged %v, truncated %v", flagged, b.Metadata["truncated"])
		}
	})
}

// The forge version a flag records can be the cut one: keeping the local text
// would send it over a text ctx has never held whole.
func TestCutBodyInAFlagIsNotOverwritten(t *testing.T) {
	eachCutEntity(t, "cbf", "b", func(t *testing.T, e cutEntity) {
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.remoteEdit(t, longBody)
		if r := e.pullAll(t); r.Conflicts != 1 {
			t.Fatalf("the pull of both sides' change: %+v", r)
		}
		cs, _, err := e.resolverOn(e.pool).ListConflicts(context.Background(), e.proj, "", 0)
		if err != nil || len(cs) != 1 {
			t.Fatalf("the flags: %+v %v", cs, err)
		}
		base, _ := parseIssueProjection(cs[0].Base.Fields)
		seen, _ := parseIssueProjection(cs[0].Forge.Seen.Fields)
		if bodyIsCut(base) || seen.BodyCut == nil || !*seen.BodyCut {
			t.Errorf("held cut: %v of the base and %v of the forge's version, want its body alone", base.BodyCut, seen.BodyCut)
		}
		if err := e.resolveTo(ResolveLocal); !errors.Is(err, ErrLocalTruncated) {
			t.Errorf("keeping the local text: %v, want ErrLocalTruncated", err)
		}
		e.pushOn(t, e.pool)
		if got := e.onForge(t); got != longBody {
			t.Errorf("the forge holds %d bytes, want its own %d", len(got), len(longBody))
		}
	})
}

// Without a base to compare with (store.UnknownBaseHash), or a forge version the
// flag recorded, the block's own note keeps the forge's text.
func TestCutBodyWithoutABaseIsNotPushed(t *testing.T) {
	eachCutEntity(t, "cbo", longBody, func(t *testing.T, e cutEntity) {
		b, _ := e.block(t)
		if _, err := e.pool.Exec(context.Background(), `UPDATE context_project_sync_map SET base_hash = $2, metadata = '{}', conflict = true WHERE block_id = $1::uuid`, b.ID, store.UnknownBaseHash); err != nil {
			t.Fatal(err)
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		if err := e.resolveTo(ResolveLocal); !errors.Is(err, ErrLocalTruncated) {
			t.Errorf("keeping the local text: %v, want ErrLocalTruncated", err)
		}
		if _, err := e.pool.Exec(context.Background(), `UPDATE context_project_sync_map SET conflict = false WHERE block_id = $1::uuid`, b.ID); err != nil {
			t.Fatal(err)
		}
		e.pushOn(t, e.pool)
		if got := e.onForge(t); got != longBody {
			t.Errorf("the forge holds %d bytes after the push, want its own %d", len(got), len(longBody))
		}
	})
}

// A body as long as the cap that is whole is pushed as any other.
func TestAWholeBodyThatFillsTheCapIsPushed(t *testing.T) {
	eachCutEntity(t, "cbw", longBody[:store.MaxForgeBodyBytes], func(t *testing.T, e cutEntity) {
		// Its text goes out, another one as long after it, and a short one.
		for _, text := range []string{strings.Repeat("l", store.MaxForgeBodyBytes), strings.Repeat("m", store.MaxForgeBodyBytes-1), "a local text"} {
			e.write(t, store.UpdateBlockData{Content: &text})
			if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.onForge(t) != text {
				t.Errorf("the push of %d bytes: %+v, the forge holds %d", len(text), r, len(e.onForge(t)))
			}
		}
	})
}

// A release before the note pulls the grown text over this one's rows: it writes
// text and base, and knows nothing of the note an earlier pull left.
func TestCutBodyPulledByTheReleaseBeforeIsNotPushed(t *testing.T) {
	eachCutEntity(t, "cbr", "b", func(t *testing.T, e cutEntity) {
		e.remoteEdit(t, longBody)
		b, _ := e.block(t)
		if _, err := e.pool.Exec(context.Background(), `UPDATE context_blocks SET content = $2 WHERE id = $1::uuid`, b.ID, longBody[:store.MaxForgeBodyBytes]); err != nil {
			t.Fatal(err)
		}
		e.fromBefore(t)
		if _, err := e.pool.Exec(context.Background(), `UPDATE context_blocks SET metadata = metadata || '{"truncated": false}' WHERE id = $1::uuid`, b.ID); err != nil {
			t.Fatal(err)
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.wantNotSent(t, longBody)
	})
}

// Block and forge can meet again on a text that fits: the note goes with the
// cut text, and the next local edit is pushed.
func TestCutBodyNoteGoesWhereBothSidesMeet(t *testing.T) {
	eachCutEntity(t, "cbm", longBody, func(t *testing.T, e cutEntity) {
		e.write(t, store.UpdateBlockData{Content: str("the same short text")})
		e.remoteEdit(t, "the same short text")
		if r := e.pullAll(t); r.Conflicts != 0 {
			t.Errorf("the pull of the text the block holds: %+v", r)
		}
		if b, _ := e.block(t); b.Metadata["truncated"] != false {
			t.Errorf("truncated %v over a whole text", b.Metadata["truncated"])
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.onForge(t) != "a local text" {
			t.Errorf("the push: %+v, the forge holds %q", r, e.onForge(t))
		}
	})
}

// A fetch older than what the mapping records is counted once, also where it
// shows the body of the base to be cut.
func TestCutBodyOfAnOlderFetchIsCounted(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	e := cutEntity{i491Env: i491Setup(t, "cbs", "", fakeIssue{Title: "Crane", Body: longBody}), kind: entityKindIssue, n: 5}
	e.fromBefore(t)
	if _, err := e.pool.Exec(context.Background(), `UPDATE context_project_sync_map SET conflict = true, conflict_at = now() WHERE forge_id = 5`); err != nil {
		t.Fatal(err)
	}
	e.edit(t, store.IssueUpdate{Title: str("Heron")})
	r, err := e.applier(e.pool).ApplyIssues(context.Background(), e.proj, []IssueRemote{{Number: 5, Title: "Before", Body: longBody, State: "open", UpdatedAt: e.gh.issue(t, 5).Updated.Add(-time.Hour)}})
	if err != nil || r.Skipped != 1 {
		t.Errorf("the older fetch: %+v %v, want it counted", r, err)
	}
}

// growing is a body of n bytes that fills the cap, and what the forge holds once
// it grew: cut, it is the same text.
func growing(n int) (whole, grown string) {
	whole = strings.Repeat("c", n)
	return whole, whole + strings.Repeat("\U0001F600", 1000)
}

// The note can come after a push listed the entity and before it holds it: the
// push reads it again under its lock.
func TestCutBodyNotedAfterTheListingIsNotPushed(t *testing.T) {
	for n := store.MaxForgeBodyBytes - utf8.UTFMax + 1; n <= store.MaxForgeBodyBytes; n++ {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			whole, grown := growing(n)
			eachCutEntity(t, "cbl", whole, func(t *testing.T, e cutEntity) {
				e.write(t, store.UpdateBlockData{Content: str("a local text")})
				held, hold := i491HoldStatementPool(t, e.dsn, i491AtThePushLock)
				type out struct {
					res PushResult
					err error
				}
				done := make(chan out, 1)
				go func() {
					r, err := e.pushOnErr(held)
					done <- out{r, err}
				}()
				select {
				case <-hold.entered:
				case o := <-done:
					t.Fatalf("the push ended without taking its lock: %+v %v", o.res, o.err)
				case <-time.After(i452Wait):
					t.Fatal("the push did not come to its lock")
				}
				e.remoteEdit(t, grown)
				if r := e.pullAll(t); r.Applied+r.Conflicts != 0 {
					t.Errorf("the pull of the grown body: %+v, want the note alone", r)
				}
				close(hold.release)
				if o := <-done; o.err != nil || o.res.Pushed != 0 || o.res.Conflicts != 0 || o.res.Skipped != 1 {
					t.Errorf("the push: %+v %v, want the entity left to the next run", o.res, o.err)
				}
				e.wantNotSent(t, grown)
			})
		})
	}
}

// A pull notes the grown body while a PATCH is on the wire. One without the body
// leaves the note in the base it records. One with it leaves a whole text on both
// sides: the note goes with the next pull, and the next edit is pushed.
func TestCutBodyNotedDuringAPush(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	whole, grown := growing(store.MaxForgeBodyBytes)
	setup := func(t *testing.T, change store.IssueUpdate) cutEntity {
		e := cutEntity{i491Env: i491Setup(t, "cbd", "", fakeIssue{Title: "Crane", Body: whole}), kind: entityKindIssue, n: 5}
		e.edit(t, change)
		e.gh.seam(func() {
			e.remoteEdit(t, grown)
			if r := e.pullAll(t); r.Applied+r.Conflicts != 0 {
				t.Errorf("the pull during the push: %+v", r)
			}
		}, nil)
		if r := e.pushOn(t, e.pool); r.Pushed != 1 || r.Conflicts != 0 {
			t.Errorf("the push: %+v", r)
		}
		return e
	}
	t.Run("of the title", func(t *testing.T) {
		e := setup(t, store.IssueUpdate{Title: str("Heron")})
		if got := e.baseNote(t); got != "true" {
			t.Errorf("the base says body_cut %q, want true", got)
		}
		e.dropNote(t)
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.wantNotSent(t, grown)
	})
	for name, first := range map[string]func(cutEntity, *testing.T){
		"of the body": func(e cutEntity, t *testing.T) { e.pullAll(t) },
		"of the body, and an edit before the next pull": func(cutEntity, *testing.T) {},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t, store.IssueUpdate{Content: str("a local text")})
			first(e, t)
			e.write(t, store.UpdateBlockData{Content: str("another local text")})
			if r := e.pullAll(t); r.Applied+r.Conflicts != 0 {
				t.Errorf("the next pull: %+v, want nothing", r)
			}
			if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.onForge(t) != "another local text" {
				t.Errorf("the next push: %+v, the forge holds %q", r, e.onForge(t))
			}
		})
	}
}

// A push that landed can be undone on the forge by a longer text that starts as
// the listed one did, before the push records its write: the flag it leaves says
// that this one is cut.
func TestCutBodyGrownBehindAPushIsNotOverwritten(t *testing.T) {
	whole, grown := growing(store.MaxForgeBodyBytes)
	eachCutEntity(t, "cbp", whole, func(t *testing.T, e cutEntity) {
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		after := func() {
			e.remoteEdit(t, grown)
			e.pullAll(t)
		}
		e.gh.commentSeam(after)
		if e.kind == entityKindIssue {
			e.gh.seam(nil, after)
		}
		if r := e.pushOn(t, e.pool); r.Pushed != 1 || r.Conflicts != 1 {
			t.Errorf("the push: %+v, want it flagged", r)
		}
		if err := e.resolveTo(ResolveLocal); !errors.Is(err, ErrLocalTruncated) {
			t.Errorf("keeping the local text: %v, want ErrLocalTruncated", err)
		}
		e.pushOn(t, e.pool)
		if got := e.onForge(t); got != grown {
			t.Errorf("the forge holds %d bytes, want its own %d", len(got), len(grown))
		}
	})
}

// The note of a version the forge has replaced by one that fits does not keep
// local out, and goes with it.
func TestCutBodyOfAReplacedVersionLetsLocalThrough(t *testing.T) {
	eachCutEntity(t, "cbv", longBody, func(t *testing.T, e cutEntity) {
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.remoteEdit(t, "a short one")
		if r := e.pullAll(t); r.Conflicts != 1 {
			t.Fatalf("the pull of both sides' change: %+v", r)
		}
		if err := e.resolveTo(ResolveLocal); err != nil {
			t.Fatalf("keeping the local text: %v", err)
		}
		if b, flagged := e.block(t); flagged || b.Metadata["truncated"] != false {
			t.Errorf("after it: flagged %v, truncated %v", flagged, b.Metadata["truncated"])
		}
		for _, text := range []string{"a local text", "another local text"} {
			e.write(t, store.UpdateBlockData{Content: &text})
			e.pullAll(t)
			if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.onForge(t) != text {
				t.Errorf("the push of %q: %+v, the forge holds %q", text, r, e.onForge(t))
			}
		}
	})
}

// What local lets through is a text written here over one ctx has seen whole:
// not where the forge's grew again since, and not the cut text itself, which the
// block still holds under another change.
func TestCutBodyIsNotKeptByLocal(t *testing.T) {
	t.Run("the forge's grew again", func(t *testing.T) {
		eachCutEntity(t, "cbx", longBody, func(t *testing.T, e cutEntity) {
			e.write(t, store.UpdateBlockData{Content: str("a local text")})
			e.remoteEdit(t, "a short one")
			e.pullAll(t)
			e.remoteEdit(t, longBody+"and more")
			e.pullAll(t)
			if err := e.resolveTo(ResolveLocal); !errors.Is(err, ErrLocalTruncated) {
				t.Errorf("keeping the local text: %v, want ErrLocalTruncated", err)
			}
			e.pushOn(t, e.pool)
			if got := e.onForge(t); got != longBody+"and more" {
				t.Errorf("the forge holds %d bytes", len(got))
			}
		})
	})
	cut := func(t *testing.T) cutEntity {
		if testing.Short() {
			t.Skip("integration test")
		}
		e := cutEntity{i491Env: i491Setup(t, "cby", "", fakeIssue{Title: "Crane", Body: longBody}), kind: entityKindIssue, n: 5}
		e.edit(t, store.IssueUpdate{Title: str("Heron")})
		return e
	}
	t.Run("the block's is the cut one", func(t *testing.T) {
		e := cut(t)
		e.remoteEdit(t, "a short one")
		if r := e.pullAll(t); r.Conflicts != 1 {
			t.Fatalf("the pull: %+v", r)
		}
		if err := e.resolveTo(ResolveLocal); !errors.Is(err, ErrLocalTruncated) {
			t.Errorf("keeping the cut text: %v, want ErrLocalTruncated", err)
		}
		e.pushOn(t, e.pool)
		if got := e.onForge(t); got != "a short one" {
			t.Errorf("the forge holds %d bytes, want its own text", len(got))
		}
	})
	t.Run("both hold the cut one", func(t *testing.T) {
		e := cut(t)
		e.gh.edit(t, 5, func(f *fakeIssue) { f.Title = "Ibis" })
		if r := e.pullAll(t); r.Conflicts != 1 {
			t.Fatalf("the pull: %+v", r)
		}
		if err := e.resolveTo(ResolveLocal); err != nil {
			t.Fatalf("keeping the local title: %v", err)
		}
		if b, _ := e.block(t); b.Metadata["truncated"] != true || e.baseNote(t) != "true" {
			t.Errorf("after it: truncated %v, body_cut %q of the base", b.Metadata["truncated"], e.baseNote(t))
		}
		if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.gh.issue(t, 5).Title != "Heron" || e.onForge(t) != longBody {
			t.Errorf("the push of the title: %+v, the forge holds %q and %d bytes", r, e.gh.issue(t, 5).Title, len(e.onForge(t)))
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.wantNotSent(t, longBody)
	})
}

// Two versions of one second carry one stamp. A cut one is kept on the flag
// whichever came first: local is not let through for the one that fits.
func TestCutBodyOfTheSameSecondIsKeptOnTheFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for name, later := range map[string]string{"the text it had": longBody, "another long one": strings.Repeat("d", store.MaxForgeBodyBytes+5000)} {
		t.Run(name, func(t *testing.T) {
			e := cutEntity{i491Env: i491Setup(t, "cbz", "", fakeIssue{Title: "Crane", Body: longBody}), kind: entityKindIssue, n: 5}
			e.write(t, store.UpdateBlockData{Content: str("a local text")})
			e.remoteEdit(t, "a short one")
			if r := e.pullAll(t); r.Conflicts != 1 {
				t.Fatalf("the pull: %+v", r)
			}
			e.gh.editInSecond(t, 5, func(f *fakeIssue) { f.Body = later })
			e.pullAll(t)
			if err := e.resolveTo(ResolveLocal); !errors.Is(err, ErrLocalTruncated) {
				t.Errorf("keeping the local text: %v, want ErrLocalTruncated", err)
			}
			e.pushOn(t, e.pool)
			if got := e.onForge(t); got != later {
				t.Errorf("the forge holds %d bytes, want its own %d", len(got), len(later))
			}
		})
	}
	t.Run("behind the same start", func(t *testing.T) {
		whole, grown := growing(store.MaxForgeBodyBytes)
		e := cutEntity{i491Env: i491Setup(t, "cbz", "", fakeIssue{Title: "Crane", Body: whole}), kind: entityKindIssue, n: 5}
		e.edit(t, store.IssueUpdate{Title: str("Heron")})
		e.gh.edit(t, 5, func(f *fakeIssue) { f.Title = "Ibis" })
		if r := e.pullAll(t); r.Conflicts != 1 {
			t.Fatalf("the pull: %+v", r)
		}
		e.gh.editInSecond(t, 5, func(f *fakeIssue) { f.Body = grown })
		e.pullAll(t)
		if err := e.resolveTo(ResolveLocal); err != nil {
			t.Fatalf("keeping the local title: %v", err)
		}
		if b, _ := e.block(t); b.Metadata["truncated"] != true || e.baseNote(t) != "true" {
			t.Errorf("after it: truncated %v, body_cut %q of the base", b.Metadata["truncated"], e.baseNote(t))
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.pushOn(t, e.pool)
		if got := e.onForge(t); got != grown {
			t.Errorf("the forge holds %d bytes, want its own %d", len(got), len(grown))
		}
	})
}

// A pull that fetched before the body grew, and writes after another one noted
// it, does not take the note back, also where it grew within the second.
func TestCutBodyNoteOutlivesAnOlderFetch(t *testing.T) {
	whole, grown := growing(store.MaxForgeBodyBytes)
	outlives := func(t *testing.T, e cutEntity, grow func()) {
		e.remoteEdit(t, whole) // the fetch is newer than what the mapping records
		issues, comments := e.fetch(t), e.fetchComments(t)
		grow()
		e.pullAll(t)
		if _, err := e.applier(e.pool).ApplyIssues(context.Background(), e.proj, issues); err != nil {
			t.Fatal(err)
		}
		e.pullComments(t, comments)
		if b, _ := e.block(t); b.Metadata["truncated"] != true || e.baseNote(t) != "true" {
			t.Errorf("after the older fetch: truncated %v, body_cut %q of the base", b.Metadata["truncated"], e.baseNote(t))
		}
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.wantNotSent(t, grown)
	}
	eachCutEntity(t, "cbk", whole, func(t *testing.T, e cutEntity) {
		outlives(t, e, func() { e.remoteEdit(t, grown) })
	})
	t.Run("within the second", func(t *testing.T) {
		if testing.Short() {
			t.Skip("integration test")
		}
		e := cutEntity{i491Env: i491Setup(t, "cbk", "", fakeIssue{Title: "Crane", Body: whole}), kind: entityKindIssue, n: 5}
		outlives(t, e, func() { e.gh.editInSecond(t, 5, func(f *fakeIssue) { f.Body = grown }) })
	})
}

// A newer version that is the kept text and no more takes it back.
func TestCutBodyNoteGoesWithANewerWholeBody(t *testing.T) {
	whole, grown := growing(store.MaxForgeBodyBytes)
	eachCutEntity(t, "cbg", grown, func(t *testing.T, e cutEntity) {
		e.remoteEdit(t, whole)
		e.pullAll(t)
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.onForge(t) != "a local text" {
			t.Errorf("the push: %+v, the forge holds %d bytes", r, len(e.onForge(t)))
		}
	})
}

// Nor does it with another title of that second, which the pull writes.
func TestCutBodyNoteOutlivesAnOlderFetchWithATitle(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	whole, grown := growing(store.MaxForgeBodyBytes)
	e := cutEntity{i491Env: i491Setup(t, "cbh", "", fakeIssue{Title: "Crane", Body: whole}), kind: entityKindIssue, n: 5}
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Title = "Ibis" })
	older := e.fetch(t)
	e.gh.editInSecond(t, 5, func(f *fakeIssue) { f.Title, f.Body = "Crane", grown })
	e.pullAll(t)
	if _, err := e.applier(e.pool).ApplyIssues(context.Background(), e.proj, older); err != nil {
		t.Fatal(err)
	}
	if b, _ := e.block(t); b.Title != "#5 Ibis" || b.Metadata["truncated"] != true || e.baseNote(t) != "true" {
		t.Errorf("after the older fetch: %q, truncated %v, body_cut %q of the base", b.Title, b.Metadata["truncated"], e.baseNote(t))
	}
}

// Nor does it where a flag goes with it: the block holds the text again both sides
// had, and the fetch is from the same second as the longer one.
func TestCutBodyNoteOutlivesAnOlderFetchUnderAFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	whole, grown := growing(store.MaxForgeBodyBytes)
	e := cutEntity{i491Env: i491Setup(t, "cbj", "", fakeIssue{Title: "Crane", Body: whole}), kind: entityKindIssue, n: 5}
	older := e.fetch(t)
	e.gh.editInSecond(t, 5, func(f *fakeIssue) { f.Body = grown })
	e.pullAll(t)
	e.write(t, store.UpdateBlockData{Content: str("a local text")})
	e.wantNotSent(t, grown)
	e.write(t, store.UpdateBlockData{Content: &whole})
	if _, err := e.applier(e.pool).ApplyIssues(context.Background(), e.proj, older); err != nil {
		t.Fatal(err)
	}
	if b, flagged := e.block(t); flagged || b.Metadata["truncated"] != true || e.baseNote(t) != "true" {
		t.Errorf("after the older fetch: flagged %v, truncated %v, body_cut %q of the base", flagged, b.Metadata["truncated"], e.baseNote(t))
	}
	e.write(t, store.UpdateBlockData{Content: str("a local text")})
	e.wantNotSent(t, grown)
}

// What a push takes for cut because an earlier release did not say is no note: the
// pull of that very version corrects it.
func TestCutBodyTakenForCutIsCorrected(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	whole, _ := growing(store.MaxForgeBodyBytes)
	e := cutEntity{i491Env: i491Setup(t, "cba", "", fakeIssue{Title: "Crane", Body: whole}), kind: entityKindIssue, n: 5}
	e.fromBefore(t)
	e.edit(t, store.IssueUpdate{Title: str("Heron")})
	if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.baseNote(t) != "true" {
		t.Fatalf("the push of the title: %+v, body_cut %q of the base", r, e.baseNote(t))
	}
	e.pullAll(t)
	e.write(t, store.UpdateBlockData{Content: str("a local text")})
	if r := e.pushOn(t, e.pool); r.Pushed != 1 || e.onForge(t) != "a local text" {
		t.Errorf("the push of the text: %+v, the forge holds %d bytes", r, len(e.onForge(t)))
	}
}

// Nor does local open the push gate of a remote resolution over a cut version no
// pull has written yet.
func TestCutBodyBehindTheGateIsNotOverwritten(t *testing.T) {
	eachCutEntity(t, "cbq", "b", func(t *testing.T, e cutEntity) {
		e.write(t, store.UpdateBlockData{Content: str("a local text")})
		e.remoteEdit(t, longBody)
		if r := e.pullAll(t); r.Conflicts != 1 {
			t.Fatalf("the pull: %+v", r)
		}
		if err := e.resolveTo(ResolveRemote); err != nil {
			t.Fatalf("taking the forge's: %v", err)
		}
		e.write(t, store.UpdateBlockData{Content: str("another local text")})
		if err := e.resolveTo(ResolveLocal); !errors.Is(err, ErrLocalTruncated) {
			t.Errorf("keeping the local text after all: %v, want ErrLocalTruncated", err)
		}
		e.pushOn(t, e.pool)
		if got := e.onForge(t); got != longBody {
			t.Errorf("the forge holds %d bytes, want its own %d", len(got), len(longBody))
		}
	})
}
