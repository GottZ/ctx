// push.go — the I-H PUSH pass (Achse 02, Welle I-H; design/02 §4.5.2,
// §5.6, §6.1). It is the mirror of the I-G Pull-APPLY: I-G reconciles forge→ctx
// and leaves the ctx-ahead branch untouched (apply.go: "push is I-H"); this pass
// drains exactly those ctx-ahead entities back onto the forge.
//
// A mapping reaches the push because, after the pull leg ran, its block still
// projects to a hash != base_hash and it is NOT conflict-flagged — i.e. the pull
// already set base := forgeH (or would have conflicted) for anything the forge
// changed, so a surviving base != ctxH is, by construction, ctx-ahead
// (base == forgeH). The push therefore needs NO extra fetch to decide direction.
//
// Cases (§4.5.2):
//   - forge_id == 0  ⇒ CREATE: POST the issue, write forge_id, rename
//     "#L<seq>"→"#<nr>" + cascade comment titles + base := ctxH (one Tx).
//   - forge_id  > 0  ⇒ UPDATE: a FIELD-DIFF PATCH (only diverged fields; a status
//     flip never carries the body). A truncated body is HARD-excluded — if the
//     (truncated) body is what diverged, the entity is flagged conflict, never
//     written (data-loss guard: the 50 KB cap would overwrite a 64 KB forge body).
//     The same holds for a comment.
//   - comments push AFTER their issue (CreateComment needs the forge number).
//
// GATES (§5.6, §6.1): push_enabled=false ⇒ 0 wire writes; conflict ⇒ 0 wire
// writes; every content-POST passes the token-scoped throttle (allow()) — an
// empty bucket STOPS the pass (batch-wise, the rest drain next run).
//
// What a pass leaves unsent it names (PushResult.said, issue #839): the rest
// behind an empty bucket, what the forge refuses as it is, and the new comments
// that wait for their issue.
package forge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pushBatchLimit bounds the candidates enumerated per run (§6, 10k+ issues/repo).
// The throttle caps the actual wire rate; this caps the DB enumeration so one run
// is bounded work. Remaining candidates drain on the next run.
const pushBatchLimit = 500

// PushResult is what the push pass reports back to the sync run.
type PushResult struct {
	Pushed    int  // entities written to the forge (create + update + comment)
	Conflicts int  // mappings flagged: a truncated body that diverged (never written), or a base another instance moved during the push
	Skipped   int  // entities left to the next run: another instance's push held them, wrote them since the listing, or a pull flagged them since (a DEBUG line names which, issue #491)
	Throttled bool // the token bucket ran dry — the pass stopped early
	Failed    int  // entities the forge did not take, the pass went on behind them (Pusher.notTaken)
	Left      int  // entities still to be sent when the pass ended before its end: the bucket ran dry, a listing was full, or an error
	Refused   int  // entities the forge refuses as they are, those of this pass and of earlier ones (refusedAgain)
	Waiting   int  // new comments whose issue is not at the forge or stands behind the push gate

	firstFailed string   // the first of Failed
	said        []string // what Left, Refused and Waiting are, for last_error
	full        bool     // a listing had more than it takes
	late        bool     // the run's time ended before the new comments on issues created last
	skipped     []string // the blocks of Skipped: the pass leaves them alone from then on (leaves)
	found       int      // drafts of earlier runs that got the number of their entity (lookFor)
	refused     []string // the blocks of Failed that stand behind the others now
}

// Pusher owns the I-H push pass. It holds the pool (candidate enumeration +
// finalise/advance writes) and the registry snapshot (for the ctx state
// derivation, mirror of the Applier).
type Pusher struct {
	pool     *pgxpool.Pool
	snapshot SnapshotFunc
	clock    func() time.Time
}

// NewPusher builds the push pass. snapshot resolves the issue workflow per scope
// (a nil/registry-less resolve degrades the state derivation to metadata, exactly
// like the pull — §4.5.4).
func NewPusher(pool *pgxpool.Pool, snapshot SnapshotFunc) *Pusher {
	return &Pusher{pool: pool, snapshot: snapshot, clock: time.Now}
}

// PushProject drains ctx-ahead entities for one project. allow() gates each
// content-POST (the token bucket, bound by the caller to the credential key).
// push_enabled=false ⇒ 0 wire writes (the fail-closed §5.6 gate). client carries
// the push methods; repo is the resolved owner/repo.
func (p *Pusher) PushProject(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, allow func() bool) (PushResult, error) {
	var res PushResult
	if !project.PushEnabled {
		return res, nil // §5.6: pull-only until an explicit tenant-admin toggle
	}
	err := p.drain(ctx, project, askedBeforeAWrite(ctx, client, repo, project), repo, allow, &res)
	p.countLeft(ctx, project.ID, err != nil, &res)
	return res, err
}

// drain is the pass: the issues before the comments, so a freshly created number
// is visible, and what the forge refuses as it is behind both.
func (p *Pusher) drain(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, allow func() bool, res *PushResult) error {
	pol := resolveIssuePolicy(p.snapshot(ctx, project.Scope))
	issues, err := store.ListIssuePushCandidates(ctx, p.pool, project.ID, pushBatchLimit)
	if err != nil {
		return err
	}
	res.full = len(issues) == pushBatchLimit
	for i := range issues {
		if cont, err := p.pushIssue(ctx, project, client, repo, pol, allow, &issues[i], res); err != nil || !cont {
			return err // nil: throttled — stop, next run continues
		}
	}
	comments := func() (bool, error) {
		comments, err := store.ListCommentPushCandidates(ctx, p.pool, project.ID, pushBatchLimit)
		if err != nil {
			return false, err
		}
		res.full = res.full || len(comments) == pushBatchLimit
		for i := range comments {
			if cont, err := p.pushComment(ctx, project, client, repo, allow, &comments[i], res); err != nil || !cont {
				return false, err
			}
		}
		return true, nil
	}
	if cont, err := comments(); err != nil || !cont {
		return err
	}
	created, err := p.refusedAgain(ctx, project, client, repo, pol, allow, res)
	if err != nil || !created || res.Throttled {
		return err
	}
	if res.late = ctx.Err() != nil; !res.late {
		_, err = comments() // on the issues that have their number now
	}
	return err
}

// refusedAgain asks the forge again for what it refused in earlier runs, the one
// asked for longest ago first, and goes on for as long as it takes them: a rule of
// the forge that changed lets all of them out in one run, and one that did not
// costs each run a single write. One it refuses again goes to the end of the
// order, and so does one whose write ended the run, so each has its turn (issue
// #839). A run whose deadline has passed asks for none. Before, every run sent all of them,
// ahead of everything else, and thirty took the whole rate of the token. created
// says that an issue has its number by it, taken now or found (lookFor).
func (p *Pusher) refusedAgain(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, pol issueTypePolicy,
	allow func() bool, res *PushResult) (created bool, err error) {

	again := func(r store.RefusedPush) (bool, error) {
		if r.EntityKind == entityKindIssue {
			c, err := store.IssuePushCandidateOf(ctx, p.pool, project.ID, r.BlockID)
			if err != nil || len(c) == 0 {
				return err == nil, err // none any more
			}
			return p.pushIssue(ctx, project, client, repo, pol, allow, &c[0], res)
		}
		c, err := store.CommentPushCandidateOf(ctx, p.pool, project.ID, r.BlockID)
		if err != nil || len(c) == 0 {
			return err == nil, err
		}
		return p.pushComment(ctx, project, client, repo, allow, &c[0], res)
	}
	over := func() bool { return ctx.Err() != nil }
	if over() {
		return false, nil // the run's time ended with its last write, which cut nothing
	}
	refused, err := store.ListRefusedPushes(ctx, p.pool, project.ID, res.refused, pushBatchLimit)
	if err != nil {
		return false, err
	}
	for _, r := range refused {
		numbered, failed := res.Pushed+res.found, res.Failed
		cont, err := again(r)
		created = created || r.EntityKind == entityKindIssue && res.Pushed+res.found > numbered
		if err != nil {
			return created, errors.Join(err, store.PushRefusedLast(context.WithoutCancel(ctx), p.pool, r.BlockID))
		}
		if !cont || res.Failed > failed || over() {
			break
		}
	}
	return created, nil
}

// countLeft counts and names what the pass leaves unsent; failed says that an
// error ended it, which is what the run says then. It is the run's bookkeeping: also
// of a pass that failed, not bound by the run's deadline, and its own failure ends
// no run. Of a pass that came to its end nothing is Left: a write that came in behind
// its listing is the next run's anyway.
func (p *Pusher) countLeft(ctx context.Context, projectID string, failed bool, res *PushResult) {
	left, err := store.CountPushLeft(context.WithoutCancel(ctx), p.pool, projectID, res.skipped)
	if err != nil {
		slog.Warn("forge: what the push left unsent is not counted", "project", projectID, "error", err)
		return
	}
	res.Refused, res.Waiting = left.Refused, left.NoIssue+left.Gated
	if failed || res.Throttled || res.full || res.late {
		res.Left = left.Rest
	}
	if res.Left > 0 && !failed {
		why := fmt.Sprintf("one sync looks at %d issues and %d comments at most", pushBatchLimit, pushBatchLimit)
		if res.late {
			why = "the time of the sync was over"
		}
		if res.Throttled {
			why = fmt.Sprintf("the rate of its token, %d writes a minute, was used up", contentPOSTsPerMin)
		}
		res.said = append(res.said, fmt.Sprintf("forge: the push ended with %d written issues and comments left, for %s; the next syncs go on with them", res.Left, why))
	}
	if res.Refused > 0 {
		res.said = append(res.said, fmt.Sprintf("forge: the forge refuses %d issues and comments as they are, block %s among them; they no longer hold up what else is to be sent: each sync asks again for the one asked for longest ago, and for the next as long as the forge takes them; changing the block sends it at once, archiving it ends it", res.Refused, left.RefusedBlock))
	}
	if res.Waiting > 0 {
		res.said = append(res.said, fmt.Sprintf("forge: %d new comments wait unsent, block %s among them (whose issue is not at the forge: %d, whose issue stands behind the push gate: %d); they go out once the forge has the issue and a pull has taken in its version, archiving their blocks ends the wait", res.Waiting, left.WaitingBlock, left.NoIssue, left.Gated))
	}
}

// leaves says whether the pass left the entity of blockID to the next run already.
// It comes to some a second time: it lists the comments again behind issues it
// created last (drain), and asks for the refused after everything else. What it left
// stays left: an entity it has just found at the forge (lookFor) no pull has seen, and
// an edit of it could go over one that is there.
func (res *PushResult) leaves(blockID string) bool { return slices.Contains(res.skipped, blockID) }

// pushIssue pushes one candidate issue. Returns cont=false when the throttle ran
// dry (the caller stops the pass).
func (p *Pusher) pushIssue(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef,
	pol issueTypePolicy, allow func() bool, c *store.IssuePushCandidate, res *PushResult) (bool, error) {

	if res.leaves(c.Block.ID) {
		return true, nil
	}
	ctxFields, ctxH := pol.ctxIssueBase(&c.Block, c.BaseFields)
	base, baseOK := parseIssueProjection(c.BaseFields)
	baseCut := bodyIsCut(base)
	projected := func(b *store.Block) string {
		_, h := pol.ctxIssueBase(b, c.BaseFields)
		return h
	}
	rec := pushRecord{blockID: c.Block.ID, listed: c.BaseHash, ctxH: ctxH, ctxFields: ctxFields, projected: projected,
		projectID: project.ID, leg: legOf(entityKindIssue)}
	if ctxH == c.BaseHash {
		// In sync (a write that left the projection alone, or an edit undone
		// since a PATCH): 0 wire, but the row was listed, so it leaves the
		// candidates through the bound advance (issue #452) — otherwise it
		// stays listed for good and, past pushBatchLimit, keeps later
		// candidates out of the listing.
		skip, err := p.section(ctx, c.Block.ID, c.BaseHash, baseCut, nil, rec.advance(false))
		noteSkip(res, c.Block.ID, skip)
		err = rec.settle(ctx, p.pool, res, err)
		return true, err
	}
	ctxProj, _ := parseIssueProjection(ctxFields)

	if c.ForgeID == 0 {
		return p.createIssue(ctx, project, client, repo, pol, allow, c, ctxProj, ctxH, ctxFields, projected, res)
	}

	truncated := metaBool(c.Block.Metadata, store.ForgeTruncated) || baseCut
	patch, conflict := diffIssue(base, baseOK, ctxProj, truncated)
	if conflict || cutFieldDiverged(base, baseOK, ctxProj) {
		if err := store.FlagPushConflict(ctx, p.pool, c.Block.ID, p.clock()); err != nil {
			return false, err
		}
		res.Conflicts++
		return true, nil // 0 wire writes
	}
	if patch.empty() {
		// Only a never-pushed field (milestone) diverged: advance base, 0 wire.
		skip, err := p.section(ctx, c.Block.ID, c.BaseHash, baseCut, nil, rec.advance(false))
		noteSkip(res, c.Block.ID, skip)
		err = rec.settle(ctx, p.pool, res, err)
		return true, err
	}
	cont, err := p.wireSection(ctx, c.Block.ID, c.BaseHash, baseCut, allow, res, func(ctx context.Context) error {
		var err error
		if rec.stamp, err = client.UpdateIssue(ctx, repo, c.ForgeID, patch); err == nil {
			noteNoStamp(c.Block.ID, "issue update", rec.stamp)
		}
		return err
	}, rec.advance(true))
	if err = rec.settle(ctx, p.pool, res, err); err != nil {
		own := store.SyncMap{BlockID: c.Block.ID, BaseHash: c.BaseHash, ForgeUpdatedAt: c.ForgeStamp}
		return true, p.notTaken(ctx, project, refusedEntity{kind: entityKindIssue, id: c.ForgeID, err: err}, own, c.Block.UpdatedAt, own, res)
	}
	return cont, nil
}

// notTaken decides about r, an issue or a comment whose PATCH or create failed;
// own is its mapping, as the push read it, with the version of the block that was
// sent, and needs the mapping of the entity the write needs: own, or for a new
// comment its issue's. nil where that is about r alone, and
// the pass goes on with the next candidate (issue #509). Before, one such entity
// ended the push of every run, and nothing behind it in the listing was sent any
// more; what is new stands ahead of every edit there.
//
//   - The repository does not hold the entity any more (leftRepository): it was
//     deleted, or its issue transferred. Its mapping goes behind the push gate
//     (store.GateMissingEntity), so no later run sends it again: gated counts it, the
//     gated list shows it, and a pull that lists it once more opens the gate.
//     One that is back as it was is not listed (its updated_at lies behind the
//     cursor): a local resolution opens the gate then. Archiving the block ends
//     it. A new comment waits while its issue is behind the gate (pushComment). One
//     whose issue does not go there, because it is flagged, stands behind all other
//     candidates, as one the forge refuses.
//     Only while the repository is the one the run
//     was started with: under a name another one has taken no entity is found.
//   - The forge refuses what is sent (400, 413, 422): it stays a candidate, but
//     behind all others (store.MarkPushRefused, refusedAgain), until the block has
//     changed, the forge takes it, or the block is archived.
//
// Any other error is the run's: the forge is down or limits the rate, or the
// token may not write (SyncManager.handleWireError tells the two apart). So is
// the 404, 410 or redirect of a new issue, which needs the repository alone.
func (p *Pusher) notTaken(ctx context.Context, project store.ProjectRow, r refusedEntity, own store.SyncMap, sent time.Time, needs store.SyncMap, res *PushResult) error {
	var left *leftRepository
	var status writeStatusError
	var repository string
	run := decodeCursor(project.SyncCursor).Repository
	if run != nil {
		repository = run.ID
	}
	gated := false
	switch {
	case errors.As(r.err, &left):
		if run == nil {
			return r.err
		} else if repository != left.repository {
			return errOtherRepository
		}
		var err error
		if gated, err = store.GateMissingEntity(ctx, p.pool, needs.BlockID, needs.BaseHash, needs.ForgeUpdatedAt); err != nil {
			return err
		}
	case errors.As(r.err, &status) && (status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity):
	default:
		return r.err
	}
	if !gated {
		if err := store.MarkPushRefused(ctx, p.pool, own.BlockID, sent, own.BaseHash, repository); err != nil {
			return err
		}
		res.refused = append(res.refused, own.BlockID)
	}
	slog.Warn("forge: the forge did not take an issue or a comment of the push; the push goes on behind it", "project", project.ID, "entity", r.String(), "mapping_of_block", needs.BlockID, "error", r.err)
	if res.Failed++; res.Failed == 1 {
		res.firstFailed = r.String()
	}
	return nil
}

// errThrottled leaves a push section without its record when the token
// bucket ran dry inside it.
var errThrottled = errors.New("forge: push throttled")

// pushUnlockGrace bounds the statement that gives a section's push lock back.
// It runs on a context detached from the caller's (a canceled run must still
// give the lock back) and is the budget of one statement on an open
// connection; a connection that does not answer in it is closed instead.
const pushUnlockGrace = 5 * time.Second

// section runs one write of the push about an entity — the wire write and
// the advance that records it, or the advance alone — under the entity's
// push lock (store.TryLockPushEntity, issue #491, which asks for the base the
// push listed and whether that knew its body to be cut): a session-level advisory
// lock on one pool connection the section holds until it ends. An entity
// another instance is writing now, wrote since this push listed it or
// flagged since (its pull saw both sides move), is left to the next run:
// nothing runs, nothing is written, the pass goes on with the next
// candidate, and skip says why.
//
// wire (nil for the advance alone) runs with no transaction open on the
// section's connection, so the forge's answer time holds no snapshot and no
// relation lock in the database; record runs afterwards in one short
// transaction on that connection. The connection stays out of the pool
// across the wire write — one per running push leg, the legs are bounded by
// project.sync.max_concurrent (V68 caps it against the pool size). The lock
// is given back on every way out; a connection whose unlock is not proven
// (the lock statement failed with an unknown outcome, the unlock failed or
// found no lock) is closed, and the server releases a closed session's
// advisory locks — a pooled connection never keeps an entity locked.
//
// The run's deadline (SyncManager.runSync, issue #474) reaches the section
// up to its lock: wire and record run on a context without it. A PATCH on
// the wire when the deadline passes runs to its answer (the forge client's
// timeout bounds it), and the advance after a landed PATCH commits — cut,
// the PATCH could land after the lock went back and another instance's
// push recorded a newer version, and the advance would be lost for a write
// the forge holds.
func (p *Pusher) section(ctx context.Context, blockID, listedBase string, listedCut bool, wire func(context.Context) error, record func(context.Context, pgx.Tx) error) (store.PushSkip, error) {
	return p.underPushLock(ctx, blockID, listedBase, listedCut, func(ctx context.Context, conn *pgx.Conn) error {
		if wire != nil {
			if err := wire(ctx); err != nil {
				return err
			}
		}
		return pgxdb.Write(ctx, conn, pgxdb.Stages{Begin: "forge: push record begin", Commit: "forge: push record commit"}, func(tx pgx.Tx) error {
			return record(ctx, tx)
		})
	})
}

// underPushLock runs fn under the entity's push lock, on the connection that
// holds it and a context without the run's deadline, or answers why it did not
// (section has the rules).
func (p *Pusher) underPushLock(ctx context.Context, blockID, listedBase string, listedCut bool, fn func(context.Context, *pgx.Conn) error) (store.PushSkip, error) {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return "", fmt.Errorf("forge: push section: acquire a connection: %w", err)
	}
	locked, skip, err := store.TryLockPushEntity(ctx, conn, blockID, listedBase, listedCut)
	switch {
	case locked:
		defer unlockPushEntity(ctx, conn, blockID)
	case err != nil:
		closePushConn(ctx, conn)
		return "", err
	default:
		conn.Release()
		return skip, nil
	}
	if err != nil || skip != "" {
		return skip, err
	}
	return "", fn(context.WithoutCancel(ctx), conn.Conn())
}

// noteSkip counts an entity a section left to the next run, in the
// result the sync run reports (push_skipped), and names the reason at DEBUG.
func noteSkip(res *PushResult, blockID string, skip store.PushSkip) {
	if skip == "" || res.leaves(blockID) {
		return
	}
	res.Skipped++
	res.skipped = append(res.skipped, blockID)
	slog.Debug("forge: push left an entity to the next run", "block", blockID, "reason", string(skip))
}

// unlockPushEntity gives a section's push lock back and returns conn to the
// pool, or closes conn when the release is not proven.
func unlockPushEntity(ctx context.Context, conn *pgxpool.Conn, blockID string) {
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushUnlockGrace)
	defer cancel()
	released, err := store.UnlockPushEntity(uctx, conn, blockID)
	if err != nil || !released {
		slog.Warn("forge: push lock not released on its connection — closing the connection, the server releases the lock with the session",
			"block", blockID, "released", released, "error", err)
		closePushConn(ctx, conn)
		return
	}
	conn.Release()
}

// closePushConn closes conn and hands it back; the pool destroys a closed
// connection instead of pooling it.
func closePushConn(ctx context.Context, conn *pgxpool.Conn) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushUnlockGrace)
	defer cancel()
	_ = conn.Conn().Close(cctx)
	conn.Release()
}

// wireSection is section with a content write: the throttle is asked once
// the section holds the entity (a busy entity costs no token), then send
// writes the forge and record advances the base. It answers cont=false when
// the bucket ran dry (the caller stops the pass).
func (p *Pusher) wireSection(ctx context.Context, blockID, listedBase string, listedCut bool, allow func() bool, res *PushResult,
	send func(context.Context) error, record func(context.Context, pgx.Tx) error) (bool, error) {

	sent := false
	skip, err := p.section(ctx, blockID, listedBase, listedCut, func(ctx context.Context) error {
		if !allow() {
			return errThrottled
		}
		if err := send(ctx); err != nil {
			return err
		}
		sent = true
		return nil
	}, record)
	noteSkip(res, blockID, skip)
	// The forge was written once send returned: the write counts whether
	// or not the record committed after it (issue #509) — before, a record
	// whose COMMIT failed after the PATCH landed counted no push.
	if sent {
		res.Pushed++
	}
	switch {
	case errors.Is(err, errThrottled):
		res.Throttled = true
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// noteNoStamp names a push write whose answer carried no readable
// updated_at (issue #509): the write landed, but the mapping keeps the forge
// stamp it had, so a later fetch of the version before this write is not
// recognised as older and the matrix decides about it as before the push
// recorded stamps. GitHub always answers with updated_at; a forge that does
// not is worth a line.
func noteNoStamp(blockID, write string, stamp *time.Time) {
	if stamp == nil {
		slog.Warn("forge: the forge's answer to a push write carried no readable updated_at — the mapping keeps its forge stamp",
			"block", blockID, "write", write)
	}
}

// createIssue POSTs a new forge issue from a local draft and finalizes the
// mapping, the rename and the cascade. The forge creates every issue open: a
// draft that is closed is recorded as the open issue it is there, and its close
// goes out behind that as any other edit (pushIssue). A close the forge refuses
// is then the refusal of an edit; before, the number was recorded after the
// close alone, and every run whose close failed created the issue once more
// (issue #509).
func (p *Pusher) createIssue(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, pol issueTypePolicy,
	allow func() bool, c *store.IssuePushCandidate, ctxProj issueProjection, ctxH string, ctxFields []byte, projected store.PushProjection, res *PushResult) (bool, error) {

	closed := ctxProj.State == "closed"
	if closed {
		ctxFields, ctxH = issueBaseWithState(ctxProj, "open")
	}
	var number int64
	var stamp *time.Time
	cont, err := p.create(ctx, project, client, repo, entityKindIssue, c.BaseHash, c.Mark, store.PendingCreate{BlockID: c.Block.ID, Hash: ctxH, Fields: ctxFields}, allow, res, func(ctx context.Context, mark string) error {
		var err error
		number, stamp, err = client.CreateIssue(ctx, repo, IssueCreate{
			Title: ctxProj.Title, Body: markedBody(ctxProj.Body, mark), Labels: ctxProj.Labels, Assignees: ctxProj.Assignees,
		})
		return err
	}, func(ctx context.Context, conn *pgx.Conn) error {
		noteNoStamp(c.Block.ID, "issue create", stamp)
		return store.FinalizePushCreateIssue(ctx, conn, project.ID, c.Block.ID, number, ctxH, ctxFields, stamp, projected)
	})
	switch {
	case err != nil && number == 0:
		own := store.SyncMap{BlockID: c.Block.ID, BaseHash: c.BaseHash}
		return true, p.notTaken(ctx, project, refusedEntity{kind: entityKindIssue, draft: c.Block.ID, err: err}, own, c.Block.UpdatedAt, own, res)
	case err != nil:
		return false, p.recordCreated(ctx, err, entityKindIssue, c.Block.ID, number, ctxH, ctxFields, stamp)
	case !cont || !closed || number == 0:
		return cont, nil
	}
	// The record gave the block its new title and with it another version, which a
	// refusal of the close is noted for.
	created, err := store.IssuePushCandidateOf(ctx, p.pool, project.ID, c.Block.ID)
	if err != nil || len(created) == 0 {
		return err == nil, err
	}
	pushed := res.Pushed
	cont, err = p.pushIssue(ctx, project, client, repo, pol, allow, &created[0], res)
	res.Pushed = pushed // one entity
	return cont, err
}

// create sends one draft of kind, d with the version that is sent; listedBase and
// had are the base and the mark its listing read. post POSTs it and record finalizes
// its mapping on the connection it is given, both under the entity's push lock, as an edit is sent
// (section). A draft another instance's push creates now, or created since this
// one listed it, is left alone; without the lock both sent it (issue #509).
//
// The draft is marked before the POST, and the POST carries the mark (issue #839).
// An answer that says that nothing was created takes the mark off again. Any other
// error leaves it: the entity can be there, and the next runs look for it before
// the draft is sent again (settleCreates). So does a process that ends here.
//
// A run whose deadline passed starts no create (issue #474): the check comes
// before the token is spent, so a batch stops at the first create after the
// deadline instead of sending them all. The POST and the finalize run outside
// the deadline: a POST cut on the wire may still create the entity, and a
// finalize the deadline failed after it leaves it without its local number.
func (p *Pusher) create(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, kind, listedBase, had string, d store.PendingCreate, allow func() bool, res *PushResult,
	post func(ctx context.Context, mark string) error, record func(context.Context, *pgx.Conn) error) (bool, error) {

	if err := ctx.Err(); err != nil {
		return false, err
	}
	if had != "" {
		if again, err := p.lookFor(ctx, project, client, repo, kind, had, res); err != nil {
			return false, err
		} else if !again {
			noteSkip(res, d.BlockID, store.PushSkipCreating)
			return true, nil
		}
	}
	skip, err := p.underPushLock(ctx, d.BlockID, listedBase, false, func(ctx context.Context, conn *pgx.Conn) error {
		if !allow() {
			return errThrottled
		}
		var err error
		if d.By, err = client.Author(ctx, repo); err != nil {
			return err // nothing is sent whose entity could not be told from another's
		}
		d.Mark = uuid.NewString()
		// The time runs from before the mark is written, so a mark that is older
		// than it has no POST on the wire (store.PendingCreate.Over).
		wire, cancel := context.WithTimeout(ctx, createTimeout)
		defer cancel()
		if marked, err := store.MarkCreate(ctx, conn, legOf(kind), had, d); err != nil {
			return err
		} else if !marked {
			return errOvertaken
		}
		if err := post(wire, d.Mark); err != nil {
			if !madeNothing(err) {
				slog.Warn("forge: whether the forge created a draft is not known; the next sync looks for it before it sends it again", "kind", kind, "block", d.BlockID, "error", err)
				noteSkip(res, d.BlockID, store.PushSkipCreating)
				return err
			}
			if err := store.DropCreateMark(ctx, conn, d.BlockID, d.Mark); err != nil {
				slog.Warn("forge: the forge created nothing for a draft, and its mark could not be taken off; the next sync looks for it before it sends it again", "kind", kind, "block", d.BlockID, "error", err)
			}
			return err
		}
		res.Pushed++ // it is at the forge, whatever becomes of the rest
		return record(ctx, conn)
	})
	if errors.Is(err, errOvertaken) {
		skip, err = store.PushSkipOvertaken, nil
	}
	noteSkip(res, d.BlockID, skip)
	if errors.Is(err, errThrottled) {
		res.Throttled = true
		return false, nil
	}
	return err == nil, err
}

// errOvertaken leaves a create because the draft's mapping has a number by now, or
// the mark of another instance's create.
var errOvertaken = errors.New("forge: draft overtaken")

// madeNothing says that a create that ended with err created nothing: the forge
// refused it, or it was not sent because another repository has the name. A forge
// that failed, or did not answer, can have created it all the same.
func madeNothing(err error) bool {
	var limited *RateLimitError
	return writeRefused(err) || errors.As(err, &limited) || errors.Is(err, errOtherRepository)
}

// recordCreated records the number of an entity the forge created and whose
// finalize failed with err, and answers err. The finalize did so already where
// only its transaction failed; where the connection that held the push lock is
// gone, nothing on it did, and the next run would create the entity again. That
// session's lock went with it, so nothing is waited for.
func (p *Pusher) recordCreated(ctx context.Context, err error, kind, blockID string, number int64, ctxH string, ctxFields []byte, stamp *time.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushUnlockGrace)
	defer cancel()
	return errors.Join(err, store.RecordPushCreate(ctx, p.pool, kind, blockID, number, ctxH, ctxFields, stamp))
}

// pushComment pushes one candidate comment (create or body-update).
func (p *Pusher) pushComment(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef,
	allow func() bool, c *store.CommentPushCandidate, res *PushResult) (bool, error) {

	if res.leaves(c.BlockID) {
		return true, nil
	}
	block := &store.Block{Content: c.Content, Metadata: c.Metadata}
	ctxFields, ctxH := ctxCommentBase(block, c.BaseFields)
	base, _ := parseIssueProjection(c.BaseFields)
	baseCut := bodyIsCut(base)
	projected := func(b *store.Block) string {
		_, h := ctxCommentBase(b, c.BaseFields)
		return h
	}
	rec := pushRecord{blockID: c.BlockID, listed: c.BaseHash, ctxH: ctxH, ctxFields: ctxFields, projected: projected,
		projectID: project.ID, leg: legOf(entityKindComment)}
	if ctxH == c.BaseHash {
		// In sync — 0 wire; the row leaves the candidates as in pushIssue.
		skip, err := p.section(ctx, c.BlockID, c.BaseHash, baseCut, nil, rec.advance(false))
		noteSkip(res, c.BlockID, skip)
		err = rec.settle(ctx, p.pool, res, err)
		return true, err
	}
	body, truncated := store.CapForgeBody(c.Content)

	if c.ForgeID == 0 {
		if c.ParentForgeID == 0 {
			return true, nil // parent issue not pushed yet — this comment waits (countLeft names it)
		}
		return p.createComment(ctx, project, client, repo, allow, c, body, ctxH, ctxFields, projected, res)
	}

	// forge_id>0: the comment projection is its body, so ctxH != base ⇒ the body
	// diverged. A truncated body can not be safely pushed, and none over a body
	// the pull holds cut ⇒ conflict (data-loss guard, mirror of the issue rule).
	if truncated || metaBool(c.Metadata, store.ForgeTruncated) || baseCut {
		if err := store.FlagPushConflict(ctx, p.pool, c.BlockID, p.clock()); err != nil {
			return false, err
		}
		res.Conflicts++
		return true, nil
	}
	cont, err := p.wireSection(ctx, c.BlockID, c.BaseHash, baseCut, allow, res, func(ctx context.Context) error {
		var err error
		if rec.stamp, err = client.UpdateComment(ctx, repo, c.ForgeID, body); err == nil {
			noteNoStamp(c.BlockID, "comment update", rec.stamp)
		}
		return err
	}, rec.advance(true))
	if err = rec.settle(ctx, p.pool, res, err); err != nil {
		own := store.SyncMap{BlockID: c.BlockID, BaseHash: c.BaseHash, ForgeUpdatedAt: c.ForgeStamp}
		return true, p.notTaken(ctx, project, refusedEntity{kind: entityKindComment, id: c.ForgeID, err: err}, own, c.UpdatedAt, own, res)
	}
	return cont, nil
}

// createComment POSTs a new comment to the issue of its parent block and finalizes
// its mapping. A comment waits while that issue is behind the push gate: the
// repository did not hold it when a push asked last, and a pull that lists it
// once more opens the gate, or a pull has to decide over it first. The mapping of
// the issue is read here and not taken from the listing: another comment of this
// pass can have put it there.
func (p *Pusher) createComment(ctx context.Context, project store.ProjectRow, client Forge, repo RepoRef, allow func() bool,
	c *store.CommentPushCandidate, body, ctxH string, ctxFields []byte, projected store.PushProjection, res *PushResult) (bool, error) {

	issues, err := store.GetSyncMapsByForge(ctx, p.pool, project.ID, entityKindIssue, []int64{c.ParentForgeID})
	if err != nil {
		return false, err
	}
	issue, mapped := issues[c.ParentForgeID]
	if !mapped || issue.PullGate {
		return true, nil
	}
	var id int64
	var created *time.Time
	cont, err := p.create(ctx, project, client, repo, entityKindComment, c.BaseHash, c.Mark, store.PendingCreate{BlockID: c.BlockID, Hash: ctxH, Fields: ctxFields, Issue: c.ParentForgeID}, allow, res, func(ctx context.Context, mark string) error {
		var err error
		id, created, err = client.CreateComment(ctx, repo, c.ParentForgeID, markedBody(body, mark))
		return err
	}, func(ctx context.Context, conn *pgx.Conn) error {
		noteNoStamp(c.BlockID, "comment create", created)
		return store.FinalizePushCreateComment(ctx, conn, project.ID, c.BlockID, id, ctxH, ctxFields, created, projected)
	})
	switch {
	case err != nil && id == 0:
		return true, p.notTaken(ctx, project, refusedEntity{kind: entityKindComment, draft: c.BlockID, err: err},
			store.SyncMap{BlockID: c.BlockID, BaseHash: c.BaseHash}, c.UpdatedAt, issue, res)
	case err != nil:
		return false, p.recordCreated(ctx, err, entityKindComment, c.BlockID, id, ctxH, ctxFields, created)
	}
	return cont, nil
}

// pushRecord is the record of one candidate's push section: the advance
// that writes the pushed (or in-sync) version as the mapping's base through
// store.AdvancePushBase. listed is the base the listing read; when another
// instance's pull moved the base since (the section keeps other pushes out,
// not pulls) to a version other than the one this push sent, the advance
// flags the mapping instead of writing either version (issue #486) and the
// pass counts the conflict; a pull that converged on the sent version
// leaves nothing to decide (issue #491). stamp is the forge's updated_at
// the PATCH answered, which the wire write sets (nil: none, and an advance
// without a wire write has none) — the mapping's forge stamp with the base
// (issue #509).
//
// moved keeps what the advance found, and count adds the conflict once the
// section's transaction committed (issue #509): counted inside it, a COMMIT
// that failed counted a conflict that was rolled back, and a failed leg's
// counts reach the run's status.
//
// hold is the time the advance asks the entity's fetch leg to be held at
// (it recorded the base unknown, store.AdvancePushBase); projectID and leg
// name that leg.
type pushRecord struct {
	blockID, listed, ctxH string
	ctxFields             []byte
	stamp                 *time.Time
	projected             store.PushProjection
	moved                 bool
	hold                  *time.Time
	projectID, leg        string
}

// advance is the section's record; sent says that a PATCH carried ctxH
// (store.AdvancePushBase).
func (r *pushRecord) advance(sent bool) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		if err := store.HoldProjectTenant(ctx, tx, r.projectID); err != nil {
			return err
		}
		var err error
		r.moved, r.hold, err = store.AdvancePushBase(ctx, tx, r.blockID, r.listed, r.ctxH, r.ctxFields, r.stamp, sent, r.projected)
		return err
	}
}

// settle runs once the section returned: with err nil — the record
// committed — it adds the advance's conflict to res, and where the advance
// recorded the base unknown it holds the entity's fetch leg at the stamp the
// advance named (store.HoldFetchCursor, issue #509), so the next run lists
// the entity and decides on it: a convergence clears the flag where block
// and forge agree, a newer forge version is recorded as the flag's forge
// side. The hold takes the project row in a transaction of its own, after
// the advance's: inside it, the project row would come after the block and
// the mapping row, the reverse of a resolution's and a stamp reset's order.
// A run that commits its cursor in between is held back all the same — the
// hold moves since to its time. Like the advance it runs outside the run's
// deadline (issue #474). The advance marked the hold as pending on the
// mapping row (store.AdvancePushBase); this transaction drops the mark with
// the hold set. Where it fails, or the process ends before it, the mark
// stays and the next run of any instance sets the hold before it reads its
// cursor (SyncManager.setPendingHolds) — before, nothing set it again: the
// push lists no flagged mapping, and a run that had saved its cursor past
// the entity never listed it again.
func (r *pushRecord) settle(ctx context.Context, pool *pgxpool.Pool, res *PushResult, err error) error {
	if err != nil {
		return err
	}
	if r.moved {
		res.Conflicts++
	}
	if r.hold == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	return pgxdb.Write(ctx, pool, pgxdb.Stages{Begin: "forge: push hold begin", Commit: "forge: push hold commit"}, func(tx pgx.Tx) error {
		ok, err := store.LockProjectForCursor(ctx, tx, r.projectID)
		if err != nil || !ok {
			return err
		}
		if err := store.HoldFetchCursor(ctx, tx, r.projectID, r.leg, *r.hold); err != nil {
			return err
		}
		return store.DropPendingHolds(ctx, tx, []string{r.blockID})
	})
}

// diffIssue builds the field-diff PATCH (§4.5.2). base is the last-synced
// projection (baseOK=false on a legacy row with no snapshot). truncated HARD-
// excludes the body: a truncated body that diverged ⇒ conflict (not a write); a
// truncated body unchanged ⇒ simply never in the PATCH (a status flip still
// pushes). labels/assignees are already sorted (issueProjectionJSON), so the
// slice compare is order-stable.
func diffIssue(base issueProjection, baseOK bool, ctx issueProjection, truncated bool) (IssuePatch, bool) {
	if !baseOK {
		// No snapshot to diff against: push every field EXCEPT a body we cannot
		// prove unchanged (truncated ⇒ leave body out; never a silent overwrite).
		p := IssuePatch{Title: &ctx.Title, State: &ctx.State}
		l := ctx.Labels
		a := ctx.Assignees
		p.Labels = &l
		p.Assignees = &a
		if !truncated {
			p.Body = &ctx.Body
		}
		return p, false
	}
	var p IssuePatch
	if ctx.Title != base.Title {
		p.Title = &ctx.Title
	}
	if ctx.State != base.State {
		p.State = &ctx.State
	}
	if !eqStrings(ctx.Labels, base.Labels) {
		l := ctx.Labels
		p.Labels = &l
	}
	if !eqStrings(ctx.Assignees, base.Assignees) {
		a := ctx.Assignees
		p.Assignees = &a
	}
	if ctx.Body != base.Body {
		if truncated {
			return IssuePatch{}, true // truncated + body edit ⇒ conflict, 0 wire
		}
		p.Body = &ctx.Body
	}
	return p, false
}

// cutFieldDiverged says whether the block differs from base (baseOK=false: no
// snapshot to tell) in a field one of the two holds cut (store.CapForgeMeta) —
// the rule of the truncated body, for the title and the two lists: PATCHed, the
// forge would lose what ctx cut, so the mapping is flagged instead. An
// unchanged one is in no PATCH.
func cutFieldDiverged(base issueProjection, baseOK bool, ctx issueProjection) bool {
	return slices.ContainsFunc(slices.Concat(base.Cut, ctx.Cut), func(field string) bool {
		switch field {
		case "title":
			return !baseOK || ctx.Title != base.Title
		case "assignees":
			return !baseOK || !eqStrings(ctx.Assignees, base.Assignees)
		case "labels":
			return !baseOK || !eqStrings(ctx.Labels, base.Labels)
		}
		return false // the state is ctx's to push, the milestone never is
	})
}

// issueBaseWithState re-projects a ctx issue projection with a forced state: the
// open issue the forge creates for a closed draft.
func issueBaseWithState(p issueProjection, state string) ([]byte, string) {
	p.State = state
	return issueProjectionJSON(p)
}

func eqStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func metaBool(meta map[string]any, key string) bool {
	if meta == nil {
		return false
	}
	b, _ := meta[key].(bool)
	return b
}
