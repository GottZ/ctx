// creates.go — what became of a create whose answer did not come (issue #839).
//
// A push marks a draft before it sends the create (mark.go, store.MarkCreate), so
// a run that ended between the two and the number, or whose answer was lost, leaves
// a draft that says so. Two look for its entity: a pull that lists one with a mark
// some draft waits for, before it applies the page, and a push before it sends such
// a draft again. Both go through settleCreates.
package forge

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// createTimeout is how long one create takes at most, from before its mark is
// written: the question which repository it is (askedBeforeAWrite) and the POST.
// The POST ends with it, and a mark that is older has no request on its way.
const createTimeout = 2 * requestTimeout

// markedEntity is an issue or a comment of the forge that names a mark.
type markedEntity struct {
	mark      string
	id, issue int64 // issue: the number of a comment's issue, 0 for an issue
	at        time.Time
}

// markedIn are the entities of a page's issues or comments, and of what the client
// could not read of it, that name a mark. An entry without a number or id is none.
func markedIn(issues []IssueRemote, comments []CommentRemote, unread []refusedEntity) (found []markedEntity) {
	add := func(marks []string, e markedEntity) {
		for _, mark := range marks {
			if e.mark = mark; e.id > 0 {
				found = append(found, e)
			}
		}
	}
	for _, iss := range issues {
		add(marksIn(iss.Body), markedEntity{id: iss.Number, at: iss.UpdatedAt})
	}
	for _, c := range comments {
		add(marksIn(c.Body), markedEntity{id: c.ID, issue: c.IssueNumber, at: c.UpdatedAt})
	}
	for _, r := range unread {
		add(r.marks, markedEntity{id: r.id, issue: r.issue, at: r.at})
	}
	return found
}

// settled is what settleCreates found out.
type settled struct {
	// absent are the marks the forge holds no entity with: their creates made
	// nothing, and nothing is on its way.
	absent map[string]bool
	// found is how many drafts have their number now, from the earliest stamp
	// of their entities on.
	found int
	from  time.Time
}

// settleCreates gives the drafts of project that wait for the outcome of a create
// with one of marks the number of the entity the forge made, as the push does with
// the answer: base is the version that was sent, and the pull decides over what the
// forge holds since. listed are entities the caller has seen already.
//
// The mark is in the body, and whoever copies the body copies it. So the forge is
// asked for every entity with it, and the one with the lowest number is the draft's:
// no copy is older than what it was copied from. Issues are read from the newest
// one back to where the fetch leg stood when the create was marked, comments on the
// draft's own issue. Nothing is asked where no draft waits for one of marks, which
// is so for every entity ctx created whose number is recorded.
//
// A listing that ends early (after bound pages, at a next link it has read already,
// or with a marked entry that has no number) proves no absence.
func settleCreates(ctx context.Context, pool *pgxpool.Pool, client Forge, repo RepoRef, projectID, kind string, marks []string, listed []markedEntity, bound int) (s settled, err error) {
	pending, err := store.PendingCreates(ctx, pool, projectID, kind, marks, createTimeout)
	if err != nil {
		return s, err
	}
	s.absent = map[string]bool{}
	byIssue := map[int64][]store.PendingCreate{}
	for _, p := range pending {
		byIssue[p.Issue] = append(byIssue[p.Issue], p)
	}
	for issue, drafts := range byIssue {
		first := map[string]markedEntity{}
		note := func(entities []markedEntity) {
			for _, e := range entities {
				if f, ok := first[e.mark]; e.issue == issue && (!ok || e.id < f.id) {
					first[e.mark] = e
				}
			}
		}
		note(listed)
		early := "the draft's comment is on no issue of the forge"
		if kind == entityKindIssue {
			since := drafts[0].Since
			for _, p := range drafts {
				if p.Since.Before(since) {
					since = p.Since
				}
			}
			early, err = eachNewIssue(ctx, client, repo, since, bound, note)
		} else if issue > 0 {
			early, err = eachCommentOn(ctx, client, repo, issue, bound, note)
		}
		if err != nil {
			return s, err
		}
		for _, p := range drafts {
			e, ok := first[p.Mark]
			switch {
			case ok:
				numbered, err := giveNumber(ctx, pool, projectID, kind, p, e.id)
				if err != nil {
					return s, err
				}
				if numbered {
					if s.found++; s.found == 1 || e.at.Before(s.from) {
						s.from = e.at
					}
				}
			case early != "":
				slog.Warn("forge: the listing that was to show what became of a create ended early; the draft waits for the next sync", "project", projectID, "kind", kind, "block", p.BlockID, "reason", early)
			case p.Over:
				s.absent[p.Mark] = true
			}
		}
	}
	return s, nil
}

// giveNumber records that the forge created entity id for the draft of p. The
// block can have moved on since it was sent: nothing says that it did not, so it
// stays a push candidate, and the next look at it finds it in sync.
func giveNumber(ctx context.Context, pool *pgxpool.Pool, projectID, kind string, p store.PendingCreate, id int64) (bool, error) {
	maps, err := store.GetSyncMapsByForge(ctx, pool, projectID, kind, []int64{id})
	if err != nil {
		return false, err
	}
	if m, mapped := maps[id]; mapped {
		if m.BlockID != p.BlockID { // a release before the marks pulled it
			slog.Warn("forge: the forge's entity for a draft is another block's already; the draft is not sent again: archive it, or delete the other block",
				"project", projectID, "kind", kind, "id", id, "draft", p.BlockID, "block", m.BlockID)
		}
		return false, nil
	}
	moved := func(*store.Block) string { return "" }
	if kind == entityKindIssue {
		err = store.FinalizePushCreateIssue(ctx, pool, projectID, p.BlockID, id, p.Hash, p.Fields, nil, moved)
	} else {
		err = store.FinalizePushCreateComment(ctx, pool, projectID, p.BlockID, id, p.Hash, p.Fields, nil, moved)
	}
	if err != nil {
		return false, err
	}
	slog.Info("forge: found what the forge created for a draft whose number was not recorded", "project", projectID, "kind", kind, "id", id, "block", p.BlockID)
	return true, nil
}

// eachNewIssue hands note the marked issues of the repository, the newest first,
// down to the page that reaches behind since, and says why that was not all of them,
// "" where it was.
func eachNewIssue(ctx context.Context, client Forge, repo RepoRef, since time.Time, bound int, note func([]markedEntity)) (early string, err error) {
	page, err := client.ListIssuesNewest(ctx, repo)
	seen := map[string]bool{}
	for n := 1; ; n++ {
		if err != nil {
			return "", err
		}
		note(markedIn(page.Issues, nil, page.Unread))
		if nameless(page.Unread) {
			early = "an entry with a mark has no number the client can read"
		}
		if page.NextURL == "" || !page.Oldest.IsZero() && page.Oldest.Before(since) {
			return early, nil
		}
		if cut := cutShort(seen, page.NextURL, n, bound); cut != "" {
			return cut, nil
		}
		page, err = client.ListIssuesPage(ctx, page.NextURL)
	}
}

// eachCommentOn is eachNewIssue for the comments of issue. One the repository does
// not hold has none, and the push asks what became of it.
func eachCommentOn(ctx context.Context, client Forge, repo RepoRef, issue int64, bound int, note func([]markedEntity)) (early string, err error) {
	page, err := client.ListIssueComments(ctx, repo, issue)
	if status := statusError(0); errors.As(err, &status) && (status == http.StatusNotFound || status == http.StatusGone) {
		return "", nil
	}
	seen := map[string]bool{}
	for n := 1; ; n++ {
		if err != nil {
			return "", err
		}
		on := markedIn(nil, page.Comments, page.Unread)
		for i := range on {
			on[i].issue = issue
		}
		note(on)
		if nameless(page.Unread) {
			early = "an entry with a mark has no number the client can read"
		}
		if page.NextURL == "" {
			return early, nil
		}
		if cut := cutShort(seen, page.NextURL, n, bound); cut != "" {
			return cut, nil
		}
		page, err = client.ListCommentsPage(ctx, page.NextURL)
	}
}

// cutShort is why nextPageAllowed refuses the next page, "" where it does not.
func cutShort(seen map[string]bool, next string, n, bound int) string {
	if err := nextPageAllowed(seen, next, n, bound); err != nil {
		return err.Error()
	}
	return ""
}

// nameless says whether one of the entries the client could not read has a mark and
// no number: what it was created for has its entity, and nothing tells which it is.
func nameless(unread []refusedEntity) bool {
	for _, r := range unread {
		if r.id <= 0 && len(r.marks) > 0 {
			return true
		}
	}
	return false
}

// settleListed settles the creates whose entities a page of the pull lists, before
// the page is applied: the pull would make a second block of each (issue #839).
func (m *SyncManager) settleListed(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, kind string, listed []markedEntity) error {
	marks := make([]string, len(listed))
	for i, e := range listed {
		marks[i] = e.mark
	}
	_, err := settleCreates(ctx, m.pool, client, repo, project.ID, kind, marks, listed, m.legBound())
	return err
}

// sendable is what a push may send of the candidates list names: a draft that waits
// for the outcome of a create is sent again only where that made nothing. One whose
// entity is found is a candidate like any other then, and the next pull lists the
// entity, which no pull has seen, or it would have found it.
func sendable[C any](ctx context.Context, p *Pusher, project store.ProjectRow, client Forge, repo RepoRef, kind string, res *PushResult,
	list func(context.Context, *pgxpool.Pool, string, int) ([]C, error), draft func(*C) (mark, blockID string)) ([]C, error) {

	all, err := list(ctx, p.pool, project.ID, pushBatchLimit)
	if err != nil {
		return nil, err
	}
	var marks []string
	for i := range all {
		if mark, _ := draft(&all[i]); mark != "" {
			marks = append(marks, mark)
		}
	}
	if len(marks) == 0 {
		return all, nil
	}
	s, err := settleCreates(ctx, p.pool, client, repo, project.ID, kind, marks, nil, maxPagesPerLeg)
	if s.found > 0 {
		err = errors.Join(err, p.relist(context.WithoutCancel(ctx), project.ID, legOf(kind), s.from))
	}
	if err != nil {
		return nil, err
	}
	if s.found > 0 {
		if all, err = list(ctx, p.pool, project.ID, pushBatchLimit); err != nil {
			return nil, err
		}
	}
	out := all[:0]
	for i := range all {
		if mark, blockID := draft(&all[i]); mark != "" && !s.absent[mark] {
			noteSkip(res, blockID, store.PushSkipCreating)
			continue
		}
		out = append(out, all[i])
	}
	return out, nil
}

// relist has the next run list the leg from at on.
func (p *Pusher) relist(ctx context.Context, projectID, leg string, at time.Time) error {
	return pgxdb.Write(ctx, p.pool, pgxdb.Stages{Begin: "forge: relist begin", Commit: "forge: relist commit"}, func(tx pgx.Tx) error {
		ok, err := store.LockProjectForCursor(ctx, tx, projectID)
		if err != nil || !ok {
			return err
		}
		return store.HoldFetchCursor(ctx, tx, projectID, leg, at)
	})
}
