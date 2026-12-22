package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/store"
)

// Only what the database says about the one entity lets the pull go on: a
// server that is going down answers the next one no better.
func TestEntityRefused(t *testing.T) {
	for code, want := range map[string]bool{
		"22021": true, "22P05": true, "23505": true, "23514": true, "23503": false, "40P01": true, "40001": true, "54000": true, "55P03": true, "P0001": true,
		"08006": false, "25006": false, "42703": false, "53100": false, "53300": false, "57014": false, "57P01": false, "XX000": false, "": false,
	} {
		if got := entityRefused(fmt.Errorf("store: %w", &pgconn.PgError{Code: code})); got != want {
			t.Errorf("SQLSTATE %q: %v, want %v", code, got, want)
		}
	}
	if !entityRefused(fmt.Errorf("store: %w", &store.BlockIdentityTakenError{})) {
		t.Error("a title taken while the comment was made ends the page")
	}
	for _, err := range []error{context.DeadlineExceeded, errors.New("conn closed")} {
		if entityRefused(err) {
			t.Errorf("%v counts as an entity's own", err)
		}
	}
}

// What the client can tell of an entry it cannot read: which it is and where
// the next listing finds it again.
func TestUnreadableEntriesOfAListing(t *testing.T) {
	const at = `"updated_at":"2026-01-02T00:00:00Z"`
	stamp := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	entries := `{"%[1]s":1,"body":1},{"%[1]s":2,"body":"b",` + at + `},{"%[1]s":3,"body":1,"updated_at":"2026-01-03T00:00:00Z"},{"%[1]s":4,"updated_at":"soon"},5`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/issues" {
			_, _ = fmt.Fprintf(w, `[`+entries+`,{"number":6,"body":1,"pull_request":{}},{"number":7,"body":1,"pull_request":null},{"number":8,"body":1,"pull_request":"yes"}]`, "number")
			return
		}
		_, _ = fmt.Fprintf(w, `[`+entries+`]`, "id")
	}))
	defer srv.Close()
	c := &githubClient{http: srv.Client()}
	repo := RepoRef{Owner: "o", Repo: "r", APIBase: srv.URL}

	check := func(kind string, got []refusedEntity, more ...refusedEntity) {
		t.Helper()
		want := append([]refusedEntity{{id: 1}, {id: 3, at: stamp.AddDate(0, 0, 1)}, {id: 4, at: stamp}, {at: stamp}}, more...)
		if len(got) != len(want) {
			t.Fatalf("%s: %v, want %d", kind, got, len(want))
		}
		for i, w := range want {
			if g := got[i]; g.kind != kind || g.id != w.id || !g.at.Equal(w.at) || g.err == nil || strings.Contains(g.err.Error(), "soon") {
				t.Errorf("%s: entry %d is %+v, want id %d at %v", kind, i, g, w.id, w.at)
			}
		}
	}
	issues, err := c.ListIssuesSince(context.Background(), repo, time.Time{}, "")
	if err != nil || len(issues.Issues) != 1 || issues.Issues[0].Number != 2 || issues.PRsSkipped != 1 {
		t.Errorf("the issues: %+v %v", issues, err)
	}
	check(entityKindIssue, issues.Unread, refusedEntity{id: 7, at: stamp}, refusedEntity{id: 8, at: stamp})
	comments, err := c.ListCommentsSince(context.Background(), repo, time.Time{}, "")
	if err != nil || len(comments.Comments) != 1 || comments.Comments[0].ID != 2 {
		t.Errorf("the comments: %+v %v", comments, err)
	}
	check(entityKindComment, comments.Unread)
}
