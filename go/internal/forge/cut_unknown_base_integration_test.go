//go:build integration

// What the pull holds cut stays unsent where a push left the base unknown (issue
// #509): the snapshot that named the cut fields goes with the base, and the
// block's own note is what is left. A local write that replaces the metadata
// cannot take it, nor write another one (store.issueCtxKeys).
//
//	go test -tags=integration ./internal/forge/ -run TestACutFieldIsNotSentOverAnUnknownBase -count=1 -v
package forge

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/store"
)

func TestACutFieldIsNotSentOverAnUnknownBase(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	all := names(50, 40)
	for _, c := range []struct {
		name, body string
		labels     []string
		most       int // the bound of the metadata, 0 for none
	}{
		{"labels", "b", all, 1024},
		{"body", longBody, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			e := i491Setup(t, "cub"+c.name, "", fakeIssue{Title: "Crane", Body: "a first body"})
			e.gh.edit(t, 5, func(f *fakeIssue) { f.Body, f.Labels = c.body, c.labels })
			if r := e.pullBounded(t, c.most); r.Applied != 1 {
				t.Fatalf("the pull: %+v", r)
			}
			// While the PATCH of a title is on the wire both sides come to a
			// third version, and another instance's pull converges on it.
			e.edit(t, store.IssueUpdate{Title: str("Crane, A")})
			e.gh.seam(func() {
				e.edit(t, store.IssueUpdate{Title: str("Crane, B")})
				e.gh.edit(t, 5, func(f *fakeIssue) { f.Title = "Crane, B" })
				if r := e.pullBounded(t, c.most); r.Conflicts != 0 {
					t.Errorf("the pull of the third version: %+v, want a convergence", r)
				}
			}, nil)
			if r := e.pushOn(t, e.pool); r.Pushed != 1 || r.Conflicts != 1 {
				t.Fatalf("the push: %+v, want the PATCH and the flag over the unknown base", r)
			}
			if base, flagged := e.mapping(t); !flagged || base != store.UnknownBaseHash {
				t.Fatalf("after the push base %q, flagged %v, want unknown and flagged", base, flagged)
			}
			b, _, _ := e.held(t)
			for _, note := range []map[string]any{{"truncated": false, "truncated_fields": []string{"title"}}, {"truncated": false, "truncated_fields": []string{}}, {}} {
				doc := map[string]any{"labels": b.Metadata["labels"], "assignees": b.Metadata["assignees"], "milestone": b.Metadata["milestone"]}
				maps.Copy(doc, note)
				if _, _, err := store.UpdateBlock(ctx, e.pool, e.id(t), store.UpdateBlockData{Metadata: doc}, []string{e.proj.Scope}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.resolverOn(e.pool).ResolveConflict(ctx, e.proj, e.id(t), ResolveLocal, "", store.AuditStamp{}); !errors.Is(err, ErrLocalTruncated) {
				t.Errorf("keeping what ctx holds cut: %v, want ErrLocalTruncated", err)
			}
			e.pushOn(t, e.pool)
			if got := e.gh.issue(t, 5); got.Body != c.body || !slices.Equal(got.Labels, c.labels) {
				t.Errorf("LOST ON THE FORGE: it holds %d labels and a body of %d bytes, want its own %d and %d", len(got.Labels), len(got.Body), len(c.labels), len(c.body))
			}

			// The forge's version is the way out, and the pull after it notes
			// what it cuts anew.
			if r := e.resolve(t, ResolveRemote); !r.Changed {
				t.Fatalf("taking the forge's: %+v", r)
			}
			if r := e.pullBounded(t, c.most); r.Applied != 1 || r.Conflicts != 0 {
				t.Errorf("the pull after it: %+v", r)
			}
			if b, _, _ := e.held(t); b.Title != "#5 Crane, A" || (b.Metadata["truncated"] == true) != (c.most == 0) || (b.Metadata["truncated_fields"] != nil) != (c.most > 0) {
				t.Errorf("the block after it: %q %v", b.Title, b.Metadata)
			}
		})
	}
}
