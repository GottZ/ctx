//go:build integration

package forge

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestPulledIssuesAndCommentsKeepTheDatesOfTheirBody (#451): a pulled
// issue or comment holds the dates of its body from the pull on, and those of
// the new body after a pull that replaced it. RED before: none until ctxd
// started again, and the ones of the body before for good.
func TestPulledIssuesAndCommentsKeepTheDatesOfTheirBody(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	proj := seedIFProject(t, pool, "igdates")
	a := applierWithRegistry(pool)
	issue := IssueRemote{Number: 7, Title: "Release", Body: "planned for 2031-02-03", State: "open", UpdatedAt: time.Unix(1000, 0).UTC()}
	comment := CommentRemote{ID: 70, IssueNumber: 7, Body: "or 2031-03-04?", UpdatedAt: time.Unix(1000, 0).UTC()}
	pull := func(what string, days, commentDays []string) {
		t.Helper()
		if res, err := a.ApplyIssues(ctx, proj, []IssueRemote{issue}); err != nil || res.Applied != 1 {
			t.Fatalf("%s: issue: %+v %v", what, res, err)
		}
		if res, err := a.ApplyComments(ctx, proj, []CommentRemote{comment}); err != nil || res.Applied != 1 {
			t.Fatalf("%s: comment: %+v %v", what, res, err)
		}
		_, _, id, _ := readMapping(t, pool, proj.ID, "issue", 7)
		testdb.WantBlockDates(t, pool, id, what+", the issue", days)
		_, _, id, _ = readMapping(t, pool, proj.ID, "comment", 70)
		testdb.WantBlockDates(t, pool, id, what+", the comment", commentDays)
	}
	pull("pulled", []string{"2031-02-03"}, []string{"2031-03-04"})

	issue.Body, issue.UpdatedAt = "moved to 2032-05-04", time.Unix(2000, 0).UTC()
	comment.Body, comment.UpdatedAt = "fine, 2032-05-04 and 2032-05-05", time.Unix(2000, 0).UTC()
	pull("pulled again", []string{"2032-05-04"}, []string{"2032-05-04", "2032-05-05"})
}
