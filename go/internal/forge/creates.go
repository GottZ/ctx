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
	"slices"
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
	author    int64
}

// canBeOf says whether e can be what the create of p made. The mark is in the open
// from then on, and who may write an entity can put it there: into one of his own,
// or one that was there before. So it is an entity of the account that sent the
// create, on the issue it was sent to, and none that was there before: its number is
// higher than those the project knew when the create was marked. Where the forge does
// not say whose e or the token is, that counts for it.
func (e markedEntity) canBeOf(p store.PendingCreate) bool {
	return e.mark == p.Mark && e.issue == p.Issue && e.id > p.Above &&
		(e.author == 0 || p.By == 0 || e.author == p.By)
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
		add(marksIn(iss.Body), markedEntity{id: iss.Number, at: iss.UpdatedAt, author: iss.Author})
	}
	for _, c := range comments {
		add(marksIn(c.Body), markedEntity{id: c.ID, issue: c.IssueNumber, at: c.UpdatedAt, author: c.Author})
	}
	for _, r := range unread {
		add(r.marks, markedEntity{id: r.id, issue: r.issue, at: r.at, author: r.author})
	}
	return found
}

// settled is what settleCreates found out.
type settled struct {
	// absent are the marks the forge holds no entity with: their creates made
	// nothing, and nothing is on its way.
	absent map[string]bool
	// undecided are those of a search that did not come to its end.
	undecided map[string]bool
	// found is how many drafts have their number now.
	found int
}

// settleCreates gives the drafts of project that wait for the outcome of a create
// with one of marks the number of the entity the forge made, as the push does with
// the answer: base is the version that was sent, and the pull decides over what the
// forge holds since. listed are entities the caller has seen already.
//
// The mark is in the body, and whoever copies the body copies it. So the forge is
// asked for every entity with it, and of those that can be the create's (canBeOf)
// the one with the lowest number is the draft's: no copy is older than what it was
// copied from. Issues are read from the newest one back to where the fetch leg stood
// when the create was marked, comments on the issue it was sent to. Nothing is asked
// where no draft waits for one of marks, which is so for every entity ctx created
// whose number is recorded.
//
// A listing that ends early (after bound pages, at a next link it has read already,
// or with a marked entry that has no number) decides nothing: neither that there is no
// entity, nor that the lowest number it showed is the lowest there is. hold is a
// push's, nil for a pull: it has the next pull list the entity of a draft that gets its
// number here, and runs before the number is written, so nothing ends between the two.
// A pull whose search fails goes on without it, but for a limit of the rate.
func settleCreates(ctx context.Context, pool *pgxpool.Pool, client Forge, repo RepoRef, projectID, kind string, marks []string, listed []markedEntity, bound int, hold func(context.Context, time.Time) error) (s settled, err error) {
	pending, err := store.PendingCreates(ctx, pool, projectID, kind, marks, createTimeout)
	if err != nil {
		return s, err
	}
	s.absent, s.undecided = map[string]bool{}, map[string]bool{}
	byIssue := map[int64][]store.PendingCreate{}
	for _, p := range pending {
		if p.Found > 0 { // while it is another block's there is nothing to look for
			other, err := heldByAnother(ctx, pool, projectID, kind, p, p.Found)
			if err != nil {
				return s, err
			}
			if other {
				continue
			}
		}
		byIssue[p.Issue] = append(byIssue[p.Issue], p)
	}
	for issue, drafts := range byIssue {
		first := map[string]markedEntity{}
		note := func(entities []markedEntity) {
			for _, p := range drafts {
				for _, e := range entities {
					if f, ok := first[p.Mark]; e.canBeOf(p) && (!ok || e.id < f.id) {
						first[p.Mark] = e
					}
				}
			}
		}
		note(listed)
		var early string
		if kind == entityKindIssue {
			since := drafts[0].Since
			for _, p := range drafts {
				if p.Since.Before(since) {
					since = p.Since
				}
			}
			early, err = eachNewIssue(ctx, client, repo, since, bound, note)
		} else {
			early, err = eachCommentOn(ctx, client, repo, issue, bound, note)
		}
		if err != nil {
			if limited := (*RateLimitError)(nil); hold != nil || ctx.Err() != nil || errors.As(err, &limited) {
				return s, err
			}
			early = sanitizeErr(err)
		}
		for _, p := range drafts {
			e, ok := first[p.Mark]
			switch {
			case early != "":
				s.undecided[p.Mark] = true
				slog.Warn("forge: the listing that was to show what became of a create ended early; the draft waits for the next sync", "project", projectID, "kind", kind, "block", p.BlockID, "reason", early)
			case ok:
				numbered, err := giveNumber(ctx, pool, projectID, kind, p, e, hold)
				if err != nil {
					return s, err
				}
				if numbered {
					s.found++
				}
			case p.Over:
				s.absent[p.Mark] = true
			}
		}
	}
	return s, nil
}

// heldByAnother says whether entity id is mapped to another block than the draft of p:
// a release before the marks pulled it. The draft waits for as long as it is.
func heldByAnother(ctx context.Context, pool *pgxpool.Pool, projectID, kind string, p store.PendingCreate, id int64) (bool, error) {
	maps, err := store.GetSyncMapsByForge(ctx, pool, projectID, kind, []int64{id})
	m, mapped := maps[id]
	if err != nil || !mapped || m.BlockID == p.BlockID {
		return false, err
	}
	slog.Warn("forge: the forge's entity for a draft is another block's already; the draft is not sent again: archive it, or purge the other block (archived, that one keeps the entity)",
		"project", projectID, "kind", kind, "id", id, "draft", p.BlockID, "block", m.BlockID)
	return true, nil
}

// giveNumber records that the forge created e for the draft of p (store.RecordFound).
// A title that is another block's keeps the block's old one, as after an answer that
// came.
func giveNumber(ctx context.Context, pool *pgxpool.Pool, projectID, kind string, p store.PendingCreate, e markedEntity, hold func(context.Context, time.Time) error) (bool, error) {
	other, err := heldByAnother(ctx, pool, projectID, kind, p, e.id)
	if err != nil {
		return false, err
	}
	if other {
		return false, store.NoteCreated(ctx, pool, p.BlockID, p.Mark, e.id)
	}
	if hold != nil {
		if err := hold(ctx, e.at); err != nil {
			return false, err
		}
	}
	recorded, err := store.RecordFound(ctx, pool, projectID, kind, p, e.id)
	switch {
	case !recorded:
		return false, err
	case err != nil:
		slog.Warn("forge: the number of what the forge created for a draft is recorded, its block is not renamed", "project", projectID, "kind", kind, "id", e.id, "block", p.BlockID, "error", err)
	default:
		slog.Info("forge: found what the forge created for a draft whose number was not recorded", "project", projectID, "kind", kind, "id", e.id, "block", p.BlockID)
	}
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
// not hold has none, and the push asks what became of it. Any other answer that is
// no listing is about this one issue and ends no leg.
func eachCommentOn(ctx context.Context, client Forge, repo RepoRef, issue int64, bound int, note func([]markedEntity)) (early string, err error) {
	page, err := client.ListIssueComments(ctx, repo, issue)
	seen := map[string]bool{}
	for n := 1; ; n++ {
		if status := statusError(0); errors.As(err, &status) {
			if status == http.StatusNotFound || status == http.StatusGone {
				return early, nil
			}
			return status.Error(), nil
		}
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

// errUndecided is why a pull does not take an entity in whose mark a draft waits for,
// while the forge does not show which entity is the draft's.
var errUndecided = errors.New("forge: whether it is what a draft's create made is not known yet")

// settleIssues settles the creates whose entities page lists, before the page is
// applied: the pull would make a second block of each (issue #839). An entity whose
// mark stays undecided is one the pull cannot take in in this run, like one the client
// cannot read; the rest of the page is applied.
func (m *SyncManager) settleIssues(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, page IssuePage) (IssuePage, error) {
	undecided, err := m.settleListed(ctx, project, client, repo, entityKindIssue, markedIn(page.Issues, nil, page.Unread))
	if err != nil || len(undecided) == 0 {
		return page, err
	}
	var rest []IssueRemote
	for _, iss := range page.Issues {
		if namesOneOf(iss.Body, undecided) {
			page.Unread = append(page.Unread, refusedEntity{kind: entityKindIssue, id: iss.Number, at: iss.UpdatedAt, err: errUndecided})
			continue
		}
		rest = append(rest, iss)
	}
	page.Issues = rest
	return page, nil
}

// settleComments is settleIssues for a page of comments.
func (m *SyncManager) settleComments(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, page CommentPage) (CommentPage, error) {
	undecided, err := m.settleListed(ctx, project, client, repo, entityKindComment, markedIn(nil, page.Comments, page.Unread))
	if err != nil || len(undecided) == 0 {
		return page, err
	}
	var rest []CommentRemote
	for _, c := range page.Comments {
		if namesOneOf(c.Body, undecided) {
			page.Unread = append(page.Unread, refusedEntity{kind: entityKindComment, id: c.ID, at: c.UpdatedAt, err: errUndecided})
			continue
		}
		rest = append(rest, c)
	}
	page.Comments = rest
	return page, nil
}

func namesOneOf(body string, marks map[string]bool) bool {
	return slices.ContainsFunc(marksIn(body), func(mark string) bool { return marks[mark] })
}

func (m *SyncManager) settleListed(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, kind string, listed []markedEntity) (undecided map[string]bool, err error) {
	marks := make([]string, len(listed))
	for i, e := range listed {
		marks[i] = e.mark
	}
	s, err := settleCreates(ctx, m.pool, client, repo, project.ID, kind, marks, listed, m.legBound(), nil)
	return s.undecided, err
}

// lookFor looks for the entity of a draft's earlier create, whose mark its listing
// read, and says whether the draft may be sent again: only where that create made
// nothing. A draft whose entity is found has its number then, and that is all: no pull
// has seen the entity, or it would have found it, so the next one lists it and
// decides, and nothing is sent over what stands there before that
// (PushResult.leaves). New comments on an issue it found are no edit of it.
func (p *Pusher) lookFor(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, kind, mark string, res *PushResult) (again bool, err error) {
	s, err := settleCreates(ctx, p.pool, client, repo, project.ID, kind, []string{mark}, nil, maxPagesPerLeg, func(ctx context.Context, at time.Time) error {
		return p.relist(ctx, project.ID, legOf(kind), at)
	})
	res.found += s.found
	return err == nil && s.absent[mark], err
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
