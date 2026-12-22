//go:build integration

// Issue #569, review of PR #804: the pull writes labels, assignees, the
// milestone and the state of a fetched issue into its block's metadata, a
// tenant admin chooses the forge (forge.api_base), and nothing but the 32 MiB
// of a response bounded them — an issue with 20 labels of 1 MiB made a block of
// 20 971 753 bytes under a bound of 1 048 576. The pull cuts them at
// writes.block_metadata_max_bytes and never fails over it.
//
//	go test -tags=integration ./internal/forge/ -run 'TestPull(Cuts|KeepsAGitHub)|TestCut|TestLocalWrites' -count=1 -v
package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// unbounded is the metadata bound of an instance that switched it off.
func unbounded() int { return 0 }

// defaultBound is the default of writes.block_metadata_max_bytes, which this
// package does not import.
const defaultBound = 1 << 20

func (e i491Env) pullBounded(t *testing.T, most int) ApplyResult {
	t.Helper()
	r, err := NewApplier(e.pool, e.reg.SnapshotForTenant, func() int { return most }).ApplyIssues(context.Background(), e.proj, e.fetch(t))
	if err != nil {
		t.Fatalf("a pull under a bound of %d: %v", most, err)
	}
	return r
}

// held is the block of issue #5 and the bytes of its metadata and of its
// mapping's.
func (e i491Env) held(t *testing.T) (b *store.Block, block, mapping int) {
	t.Helper()
	if err := e.pool.QueryRow(context.Background(), `SELECT octet_length(b.metadata::text), octet_length(m.metadata::text)
		FROM context_blocks b JOIN context_project_sync_map m ON m.block_id = b.id WHERE b.id = $1::uuid`, e.id(t)).Scan(&block, &mapping); err != nil {
		t.Fatalf("read: %v", err)
	}
	return getBlock(t, e.pool, e.proj.Scope, e.id(t)), block, mapping
}

func names(n, size int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%03d%s", i, strings.Repeat("l", size-3))
	}
	return out
}

func TestPullCutsWhatItTakesIntoTheMetadata(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for most, issue := range map[int]fakeIssue{
		defaultBound: {Title: "Crane", Body: "b", Labels: names(20, 1<<20), Assignees: names(3, 100)},
		4096:         {Title: "Crane", Body: "b", Labels: names(50, 100), Assignees: names(10, 30)},
	} {
		t.Run(fmt.Sprint(most), func(t *testing.T) {
			e := i491Setup(t, "pcm", "", fakeIssue{Title: "Crane", Body: "b"})
			e.gh.edit(t, 5, func(f *fakeIssue) { f.Labels, f.Assignees = issue.Labels, issue.Assignees })
			if r := e.pullBounded(t, most); r.Applied != 1 || r.Conflicts != 0 {
				t.Fatalf("the pull: %+v", r)
			}
			b, size, mapping := e.held(t)
			labels := metaStrings(b.Metadata, "labels")
			if size > most || len(labels) == 0 && most == 4096 || !slices.Equal(labels, issue.Labels[:len(labels)]) {
				t.Errorf("the block holds %d bytes of metadata and %d labels, want a start of the forge's within %d", size, len(labels), most)
			}
			if mapping > most+1024 {
				t.Errorf("the mapping keeps %d bytes", mapping)
			}
			if got := metaStrings(b.Metadata, "assignees"); !slices.Equal(got, issue.Assignees) {
				t.Errorf("assignees %d, want all: they come before the labels", len(got))
			}
			if got := metaStrings(b.Metadata, store.ForgeTruncatedFields); !slices.Equal(got, []string{"labels"}) {
				t.Errorf("the cut fields are named %v, want the labels", got)
			}
			// The same version again is no change: block, base and fetch are cut alike.
			if r := e.pullBounded(t, most); r.Applied+r.Conflicts != 0 {
				t.Errorf("the next pull of the same version: %+v, want nothing", r)
			}
			// Labels that fit again come whole, and the note goes.
			e.gh.edit(t, 5, func(f *fakeIssue) {
				if f.Labels = []string{"bug"}; most == 4096 {
					f.Body = "with a new text"
				}
			})
			if r := e.pullBounded(t, most); r.Applied != 1 {
				t.Fatalf("the pull of fewer labels: %+v", r)
			}
			b, _, _ = e.held(t)
			if _, noted := b.Metadata[store.ForgeTruncatedFields]; noted || !slices.Equal(metaStrings(b.Metadata, "labels"), []string{"bug"}) {
				t.Errorf("after the forge dropped them: %v", b.Metadata)
			}
		})
	}
}

// Every value the pull writes, each alone as large as a response, on a create
// and on an update, a conflict's snapshot in the mapping included.
func TestPullCutsEveryField(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const most = 4096
	huge := strings.Repeat("ä\"\n", 1<<20)
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	fields := map[string]func(*IssueRemote){
		"title":     func(i *IssueRemote) { i.Title = huge },
		"state":     func(i *IssueRemote) { i.State = huge },
		"milestone": func(i *IssueRemote) { i.Milestone = huge },
		"assignees": func(i *IssueRemote) { i.Assignees = []string{"a", huge} },
		"labels":    func(i *IssueRemote) { i.Labels = []string{"l", huge} },
	}
	e := i491Setup(t, "pce", "", fakeIssue{Title: "Crane", Body: "b"})
	apply := NewApplier(e.pool, e.reg.SnapshotForTenant, func() int { return most })
	n := int64(10)
	for name, set := range fields {
		n++
		iss := IssueRemote{Number: n, Title: "Issue", Body: "b", State: "open", UpdatedAt: at}
		pull := func(what string, applied, conflicts int) {
			t.Helper()
			r, err := apply.ApplyIssues(context.Background(), e.proj, []IssueRemote{iss})
			if err != nil || r.Applied != applied || r.Conflicts != conflicts {
				t.Fatalf("%s, %s: %+v %v", name, what, r, err)
			}
			var block, mapping int
			var noted []string
			if err := e.pool.QueryRow(context.Background(), `SELECT octet_length(b.metadata::text), octet_length(m.metadata::text),
				ARRAY(SELECT jsonb_array_elements_text(b.metadata->'truncated_fields'))
				FROM context_blocks b JOIN context_project_sync_map m ON m.block_id = b.id WHERE m.forge_id = $1`, n).Scan(&block, &mapping, &noted); err != nil {
				t.Fatalf("%s, %s: read: %v", name, what, err)
			}
			if block > most || mapping > 4*most || !slices.Equal(noted, []string{name}) {
				t.Errorf("%s, %s: %d bytes in the block, %d in the mapping, noted %v — want at most %d and %d, and the field named", name, what, block, mapping, noted, most, 4*most)
			}
		}
		set(&iss)
		pull("created", 1, 0)
		iss.Body, iss.UpdatedAt = "b2", iss.UpdatedAt.Add(time.Minute)
		pull("updated", 1, 0)
		if _, err := e.pool.Exec(context.Background(), `UPDATE context_blocks SET content = 'local', updated_at = now()
			WHERE id = (SELECT block_id FROM context_project_sync_map WHERE forge_id = $1)`, n); err != nil {
			t.Fatal(err)
		}
		iss.Body, iss.UpdatedAt = "b3", iss.UpdatedAt.Add(time.Minute)
		pull("flagged", 0, 1)
	}
}

// What GitHub itself allows — 100 labels of 50 characters, 10 assignees of 39,
// a milestone and a title of 255 — passes the default bound whole.
func TestPullKeepsAGitHubIssueWhole(t *testing.T) {
	iss := IssueRemote{Number: 1, Title: strings.Repeat("😀", 256), State: "closed", Milestone: strings.Repeat("😀", 255),
		Labels: names(100, 50), Assignees: names(10, 39)}
	for i := range iss.Labels {
		iss.Labels[i] = strings.ReplaceAll(iss.Labels[i], "l", "😀")
	}
	for _, most := range []int{defaultBound, 0} {
		got := capIssue(iss, most)
		a, _ := json.Marshal(iss)
		b, _ := json.Marshal(got)
		if len(got.Cut) != 0 || string(a) != string(b) {
			t.Errorf("under a bound of %d: cut %v", most, got.Cut)
		}
	}
	// A bound below what the keys take by themselves cuts the values and
	// keeps the state the block's status hangs on.
	if got := capIssue(iss, 1); got.State != "closed" || len(got.Labels)+len(got.Assignees)+len(got.Milestone) != 0 || !slices.Equal(got.Cut, []string{"milestone", "assignees", "labels"}) {
		t.Errorf("under a bound of 1: state %q, cut %v", got.State, got.Cut)
	}
}

// A field the pull stored cut is never pushed: the forge would lose what ctx
// cut. A local change of it is flagged, and only the forge's version resolves
// the flag; a change beside it goes out without it.
func TestCutFieldsAreNotPushed(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const most = 1024
	e := i491Setup(t, "cnp", "", fakeIssue{Title: "Crane", Body: "b"})
	all := names(50, 40)
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Labels = all })
	if r := e.pullBounded(t, most); r.Applied != 1 {
		t.Fatalf("the pull: %+v", r)
	}
	e.edit(t, store.IssueUpdate{Content: str("a local body")})
	if r := e.pushOn(t, e.pool); r.Pushed != 1 || r.Conflicts != 0 {
		t.Fatalf("the push of a body: %+v", r)
	}
	b, _, _ := e.held(t)
	e.edit(t, store.IssueUpdate{Metadata: map[string]any{"labels": append(metaStrings(b.Metadata, "labels"), "local")}})
	if r := e.pushOn(t, e.pool); r.Pushed != 0 || r.Conflicts != 1 {
		t.Fatalf("the push of a cut list: %+v, want the flag and no PATCH", r)
	}
	for _, p := range e.gh.landed() {
		if _, sent := p.Fields["labels"]; sent {
			t.Errorf("a PATCH carried the labels: %s", p.Fields["labels"])
		}
	}
	if got := e.gh.issue(t, 5); got.Body != "a local body" || !slices.Equal(got.Labels, all) {
		t.Errorf("the forge holds %d labels, body %q — want all %d and the pushed body", len(got.Labels), got.Body, len(all))
	}
	if _, err := e.resolverOn(e.pool).ResolveConflict(context.Background(), e.proj, e.id(t), ResolveLocal, "", store.AuditStamp{}); !errors.Is(err, ErrLocalTruncated) {
		t.Errorf("keeping the cut list: %v, want ErrLocalTruncated", err)
	}
	if r := e.resolve(t, ResolveRemote); !r.Changed {
		t.Fatalf("taking the forge's: %+v", r)
	}
	if r := e.pullBounded(t, most); r.Applied != 1 {
		t.Errorf("the pull after it: %+v", r)
	}
	if b, _, _ := e.held(t); slices.Contains(metaStrings(b.Metadata, "labels"), "local") {
		t.Errorf("the local list stands after the forge's version was taken")
	}
}

// The cut is part of what the pull compares: a longer list cut to the very
// names the block holds is a change, and the note comes with it. A local write
// that drops the note with the rest of the metadata does not end the cut.
func TestCutNoteStandsWhateverNamesItLeaves(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const most = 4096
	whole := names(30, 100)
	for name, change := range map[string]func(e i491Env){
		"the forge's list grew past the bound, the names held did not change": func(e i491Env) {
			e.edit(t, store.IssueUpdate{Metadata: map[string]any{"labels": append(slices.Clone(whole), "local")}})
		},
		"a local write replaced the metadata": func(e i491Env) {
			b, _, _ := e.held(t)
			md := b.Metadata
			delete(md, store.ForgeTruncatedFields)
			md["labels"] = []string{"local"}
			if _, _, err := store.UpdateBlock(context.Background(), e.pool, e.id(t), store.UpdateBlockData{Metadata: md}, []string{e.proj.Scope}); err != nil {
				t.Fatal(err)
			}
		},
		"a local write took the note off, a later one changed the list": func(e i491Env) {
			for _, md := range []map[string]any{{store.ForgeTruncatedFields: nil}, {"labels": []string{"local"}}} {
				if _, _, err := store.UpdateBlock(context.Background(), e.pool, e.id(t), store.UpdateBlockData{MetadataMerge: md}, []string{e.proj.Scope}); err != nil {
					t.Fatal(err)
				}
				e.pushOn(t, e.pool)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := i491Setup(t, "cns", "", fakeIssue{Title: "Crane", Body: "b", Labels: whole})
			long := append(slices.Clone(whole), strings.Repeat("x", 1000))
			e.gh.edit(t, 5, func(f *fakeIssue) { f.Labels = long })
			if r := e.pullBounded(t, most); r.Applied != 1 {
				t.Fatalf("the pull of the longer list: %+v", r)
			}
			if b, _, _ := e.held(t); !slices.Equal(metaStrings(b.Metadata, "labels"), whole) || !slices.Equal(metaStrings(b.Metadata, store.ForgeTruncatedFields), []string{"labels"}) {
				t.Fatalf("the block holds %d labels, noted %v", len(metaStrings(b.Metadata, "labels")), b.Metadata[store.ForgeTruncatedFields])
			}
			change(e)
			e.pushOn(t, e.pool)
			if got := e.gh.issue(t, 5).Labels; !slices.Equal(got, long) {
				t.Errorf("the forge holds %d labels after the push, want its %d", len(got), len(long))
			}
			if _, flagged := e.mapping(t); !flagged {
				t.Errorf("no flag over a changed cut list")
			}
		})
	}
}

// A local write beside the pull's keys is held to the bound by itself: emptying
// them, putting its own in their place and letting the pull write them again
// grew the block by a bound a round, each write no larger than the one before.
func TestLocalWritesBesideThePullKeepTheirBound(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const most = 4096
	e := i491Setup(t, "lwb", "", fakeIssue{Title: "Crane", Body: "b"})
	bounded := store.WithBlockBounds(context.Background(), store.BlockBounds{MetadataBytes: most})
	var sizes []int
	refused := 0
	for round := range 6 {
		e.gh.edit(t, 5, func(f *fakeIssue) { f.Labels = names(30, 100) })
		if r := e.pullBounded(t, most); r.Applied != 1 || r.Conflicts != 0 {
			t.Fatalf("round %d, the pull: %+v", round, r)
		}
		_, _, err := store.UpdateBlock(bounded, e.pool, e.id(t), store.UpdateBlockData{MetadataMerge: map[string]any{
			"labels": []string{}, fmt.Sprint("x", round): strings.Repeat("m", 3000)}}, []string{e.proj.Scope})
		var bound *store.BlockBoundError
		switch {
		case errors.As(err, &bound):
			refused++
			e.edit(t, store.IssueUpdate{Metadata: map[string]any{"labels": []string{}}})
		case err != nil:
			t.Fatal(err)
		}
		e.pushOn(t, e.pool) // the forge holds the emptied list, and the next round fills it
		_, size, _ := e.held(t)
		sizes = append(sizes, size)
	}
	if last := sizes[len(sizes)-1]; last > most || refused != 5 {
		t.Errorf("the local part grew by round to %v bytes, %d writes refused — want the first alone within %d", sizes, refused, most)
	}
}

func TestCutFieldDiverged(t *testing.T) {
	base := issueProjection{Title: "t", State: "open", Labels: []string{"l"}, Assignees: []string{"a"}, Milestone: "m"}
	for field, change := range map[string]func(*issueProjection){
		"title":     func(p *issueProjection) { p.Title = "t2" },
		"labels":    func(p *issueProjection) { p.Labels = []string{"l", "l2"} },
		"assignees": func(p *issueProjection) { p.Assignees = nil },
		"state":     func(p *issueProjection) { p.State = "closed" },
		"milestone": func(p *issueProjection) { p.Milestone = "" },
	} {
		pushed := field == "title" || field == "labels" || field == "assignees"
		changed := base
		change(&changed)
		for side, pair := range map[string][2]issueProjection{"the base": {base, changed}, "the block": {base, changed}} {
			b, c := pair[0], pair[1]
			if side == "the base" {
				b.Cut = []string{field}
			} else {
				c.Cut = []string{field}
			}
			if got := cutFieldDiverged(b, true, c); got != pushed {
				t.Errorf("%s changed, cut in %s: %v, want %v", field, side, got, pushed)
			}
			same := c
			same.Title, same.State, same.Labels, same.Assignees, same.Milestone = b.Title, b.State, b.Labels, b.Assignees, b.Milestone
			if cutFieldDiverged(b, true, same) {
				t.Errorf("%s unchanged, cut in %s: diverged", field, side)
			}
			if got := cutFieldDiverged(b, false, c); got != pushed {
				t.Errorf("%s without a snapshot: %v, want %v", field, got, pushed)
			}
		}
		if cutFieldDiverged(base, true, changed) {
			t.Errorf("%s changed, cut in neither: diverged", field)
		}
	}
}

// The gate of a remote resolution does not open for a local change of a cut
// list either.
func TestCutListKeepsTheGateShut(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const most = 1024
	e := i491Setup(t, "clg", "", fakeIssue{Title: "Crane", Body: "b"})
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Labels = names(50, 40) })
	e.pullBounded(t, most)
	e.edit(t, store.IssueUpdate{Content: str("local")})
	e.gh.edit(t, 5, func(f *fakeIssue) { f.Body = "forge" })
	if r := e.pullBounded(t, most); r.Conflicts != 1 {
		t.Fatalf("the pull of both sides' change: %+v", r)
	}
	if r := e.resolve(t, ResolveRemote); !r.Changed {
		t.Fatalf("resolve remote: %+v", r)
	}
	e.edit(t, store.IssueUpdate{Metadata: map[string]any{"labels": []string{"local"}}})
	if _, err := e.resolverOn(e.pool).ResolveConflict(context.Background(), e.proj, e.id(t), ResolveLocal, "", store.AuditStamp{}); !errors.Is(err, ErrLocalTruncated) {
		t.Errorf("opening the gate over a cut list: %v, want ErrLocalTruncated", err)
	}
}
