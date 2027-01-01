package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// The erasure orders of the call archive (migration 216, issue #698). A day of
// the archive can leave the table for a file (docs/ctxarc-format.md), and a
// DELETE does not reach a file. So every hard deletion of archive rows writes
// what it deletes as an order, and names each published file whose index says
// that it may hold such rows (a target). An order is applied to a file by
// rewriting it; until then the target is open.
//
// Every transaction that looks for archive rows to delete, or deletes some,
// does three things in this order:
//
//  1. it takes the erase lock, shared (holdEraseLock), before it takes any other
//     lock (a tenant delete's transaction its turn before it);
//  2. it deletes;
//  3. it reads the catalog and names the files (archiveOrder.name, orderBlocks).
//
// The transactions that publish a file and that take its day out of the table
// hold the same lock exclusively, from their first statement on. So each of
// them is wholly before a deletion or wholly after it. Before it: the deletion
// sees the file in the catalog and names it, and its DELETE is planned after
// the rows the file came too early for were put back. After it: the rows the
// deletion took are missing in the table, and the packer finds them in its file
// and packs again. A transaction that asked for the chunk first and for the
// lock second would miss the rows that were put back.
//
// A row that a file holds is named by what the deletion took in the table, with
// one difference: a purge also deletes rows that show a block which no longer
// exists (purgeCallArchiveSQL), and no order says so. After an old dump was
// restored, blocks are missing that nobody deleted, and any purge would then
// take history out of the files.
//
// Orders are the record of what was deleted. Nothing deletes one.

// eraseLockSQL: see above. One lock for the database: a deletion holds it for
// one batch, a drop for a fraction of a second. The exclusive side is
// pg_advisory_xact_lock with the same keys.
const eraseLockSQL = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`

func holdEraseLock(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, eraseLockSQL); err != nil {
		return fmt.Errorf("store: call archive erase lock: %w", err)
	}
	return nil
}

// publishedFile is a file of the catalog c that holds rows: one whose first
// generation is still being written is checked against the table before it is
// published, and one that is empty or expired has no file any more.
const publishedFile = `c.state IN ('packed', 'cold')`

// openAttempt is a file of the catalog c that a packing run has open. No order
// names it. While the run goes on, that is right: before it publishes the file it
// finds the deleted rows missing in the table and writes it anew. When it was
// stopped, its file can be whole, readable and full of deleted rows until it is
// removed (internal/callarchive/cold, Tidy; by an operator, when it has rows that
// nothing else has). The catalog cannot tell the two apart, so a deletion
// and the report say of either that it is there.
const openAttempt = `c.state = 'packing' AND c.attempt IS NOT NULL`

// archiveDeletion is one deletion as its orders name it: a purge, a clear or a
// tenant delete, whatever number of transactions it takes.
type archiveDeletion struct {
	id     string
	reason string // context_call_archive_erasures.reason
	// tenantID is the tenant whose data goes; "" for a scope nobody owns, and
	// for a clear of a scope by its name, whoever owns it. A scope name can have
	// had another owner before, and its files stay: an order over scopes takes
	// only rows whose scope was the tenant's, or nobody's, when their file was
	// written. Those of the former owner have the order of its own delete.
	tenantID string
	stamp    AuditStamp
	// upTo is the time that a deletion was given (CheckAsOf); nil: it takes what is
	// there now. A deletion that is run again on a restored database names the time of
	// the first run, and takes nothing that came after it: neither here nor in a file.
	upTo *time.Time
}

// ErrAsOfAhead: a deletion was given a time that has not come yet.
var ErrAsOfAhead = errors.New("store: as_of is in the future")

// CheckAsOf holds the time that a deletion was given against the clock of the database,
// which the rows' times are of.
func CheckAsOf(ctx context.Context, q pgxdb.Rower, asOf *time.Time) error {
	if asOf == nil {
		return nil
	}
	var ahead bool
	if err := q.QueryRow(ctx, `SELECT $1::timestamptz > clock_timestamp()`, *asOf).Scan(&ahead); err != nil {
		return fmt.Errorf("store: as_of: %w", err)
	}
	if ahead {
		return ErrAsOfAhead
	}
	return nil
}

// ClockID is a new id whose time (uuidv7) is of the clock of the database. The id of a
// deletion says since when it is at work, and the one of a file when its packing began.
// Both are held against times that the database gave (ArchiveOrdersSince, fileBegun), and
// the clock of ctxd can be ahead of its clock, or behind.
func ClockID(ctx context.Context, q pgxdb.Rower) (id string, err error) {
	if err := q.QueryRow(ctx, `SELECT uuidv7()::text`).Scan(&id); err != nil {
		return "", fmt.Errorf("store: an id of the database: %w", err)
	}
	return id, nil
}

// newArchiveDeletion is a deletion that is at work from now on.
func newArchiveDeletion(ctx context.Context, q pgxdb.Rower, reason, tenantID string, stamp AuditStamp) (archiveDeletion, error) {
	id, err := ClockID(ctx, q)
	return archiveDeletion{id: id, reason: reason, tenantID: tenantID, stamp: stamp}, err
}

// haveErasures: the schema has the orders (from migration 216 on). Tests of
// earlier migrations run the deletions on the schema of theirs.
func haveErasures(ctx context.Context, q pgxdb.Rower) (bool, error) {
	have, err := pruneExisting(ctx, q, []string{"context_call_archive_erasures"})
	return have["context_call_archive_erasures"], err
}

// orderBlocksSQL writes the order for the deleted blocks $1 and names every
// published file that shows one of them, whichever scopes its rows name, as
// archiveOfBlocksSQL does in the table.
const orderBlocksSQL = `WITH o AS (
 INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, block_ids, as_of, completed_at, tenant_id, actor_key_id, request_id)
 VALUES ($2::uuid, $3, 'blocks', $1::uuid[], coalesce($7::timestamptz, statement_timestamp()), statement_timestamp(), NULLIF($4, '')::uuid, NULLIF($5, '')::uuid, NULLIF($6, ''))
 RETURNING id
) INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id)
  SELECT o.id, c.id FROM o, ctx_call_archive_files_of($1::uuid[]) AS f(id) JOIN context_call_archive_cold c ON c.id = f.id WHERE ` + publishedFile

func (d archiveDeletion) orderBlocks(ctx context.Context, tx pgx.Tx, ids []string) error {
	if _, err := tx.Exec(ctx, orderBlocksSQL, ids, d.id, d.reason, d.tenantID, d.stamp.ActorKeyID, d.stamp.RequestID, d.upTo); err != nil {
		return fmt.Errorf("store: erasure order for blocks: %w", err)
	}
	return nil
}

// archiveOrder is an order over scopes, which a pass of several transactions
// works through: opened in its first one, complete in its last.
type archiveOrder struct {
	archiveDeletion
	covers string // context_call_archive_erasures.covers
	scopes []string
	// asOf is the time a purge counted at; nil: the one the deletion was given, or
	// else the time the order is opened, which is after the pass has read its rows.
	asOf *time.Time
	id   string    // set by open
	at   time.Time // its as_of, set by open
}

// openOrderSQL writes the order over those of the scopes $1 that the tenant $2
// still owns, and none when it owns none of them any more: a second, late
// delete of a tenant finds the names in the hands of the next one ("SECOND
// DELETE" at PruneTenant). With $2 empty the names count, whoever owns them.
//
// as_of does not keep the next owner's rows out by itself: a row carries the
// start of its call, and a call for a /v1 consumer without a tenant scope names
// the scopes its tenant holds when the row is written, one it got meanwhile
// among them. The owner the file gives such a row is the next one.
const openOrderSQL = `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of, tenant_id, actor_key_id, request_id)
 SELECT $3::uuid, $4, $5, s.scopes, coalesce($6::timestamptz, statement_timestamp()), NULLIF($2, '')::uuid, NULLIF($7, '')::uuid, NULLIF($8, '')
   FROM (SELECT array_agg(u.scope ORDER BY u.scope) AS scopes FROM unnest($1::text[]) AS u(scope)
          WHERE $2 = '' OR EXISTS (SELECT 1 FROM context_tenant_scopes ts WHERE ts.scope = u.scope AND ts.tenant_id = NULLIF($2, '')::uuid)) s
  WHERE s.scopes IS NOT NULL
 RETURNING id::text, as_of`

// open writes the order; o.id stays empty when none of its scopes is left.
func (o *archiveOrder) open(ctx context.Context, tx pgx.Tx) error {
	err := tx.QueryRow(ctx, openOrderSQL, o.scopes, o.tenantID, o.archiveDeletion.id, o.reason, o.covers, cmp.Or(o.asOf, o.upTo),
		o.stamp.ActorKeyID, o.stamp.RequestID).Scan(&o.id, &o.at)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("store: open erasure order: %w", err)
	}
	return nil
}

// fileOfItsScopes is a published file c with rows of a scope of the order e that was the
// tenant's or nobody's, or, for an order without a tenant, anybody's.
const fileOfItsScopes = publishedFile + ` AND c.scopes ?| e.scopes
    AND (e.tenant_id IS NULL OR EXISTS (SELECT 1 FROM unnest(e.scopes) AS s(scope) WHERE c.scopes->s.scope ?| ARRAY[e.tenant_id::text, '']))`

// nameFilesSQL names for the order $1 every published file its rows may be in:
// one with rows of a scope of the order that was the tenant's or nobody's, or,
// for an order without a tenant, anybody's.
// A file whose every row is younger than the order holds none of them; a row
// that shows no block goes by the start of its call, which the index of a file
// does not carry, so such an order names a file without asking for its time.
const nameFilesSQL = `INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id)
 SELECT e.id, c.id FROM context_call_archive_erasures e, context_call_archive_cold c
  WHERE e.id = $1::uuid AND ` + fileOfItsScopes + `
    AND CASE e.covers WHEN 'scopes' THEN (c.first_row > e.as_of) IS NOT TRUE ELSE c.rows_without_block_ids > 0 END
 ON CONFLICT DO NOTHING`

func (o *archiveOrder) name(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, nameFilesSQL, o.id); err != nil {
		return fmt.Errorf("store: name the files of an erasure order: %w", err)
	}
	return nil
}

func (o *archiveOrder) complete(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `UPDATE context_call_archive_erasures SET completed_at = statement_timestamp() WHERE id = $1::uuid`, o.id); err != nil {
		return fmt.Errorf("store: complete an erasure order: %w", err)
	}
	return nil
}

// orderScopes is the order of a deletion by scope that is one statement of tx,
// which has run by now: opened, its files named, complete.
func (d archiveDeletion) orderScopes(ctx context.Context, tx pgx.Tx, scopes []string) error {
	o := &archiveOrder{archiveDeletion: d, covers: "scopes", scopes: scopes}
	if err := o.open(ctx, tx); err != nil || o.id == "" {
		return err
	}
	if err := o.name(ctx, tx); err != nil {
		return err
	}
	return o.complete(ctx, tx)
}

// ColdArchives says how many files of the call archive a deletion reaches.
type ColdArchives struct {
	// Matched: the files its orders name.
	Matched int64 `json:"matched"`
	// Pending: those of them that an order still has to be applied to.
	Pending int64 `json:"pending"`
	// Unpublished: files a packing run has open, or left when it was stopped. No
	// order names one, and it can hold rows of the deletion until the run writes
	// it anew or it is removed (openAttempt).
	Unpublished int64 `json:"unpublished"`
	// NotCopied: the orders of the deletion, which are copied into the directory of the
	// archive's files once it has answered, where there is one (OrdersToCopy).
	NotCopied *int64 `json:"orders_not_copied,omitempty"`
}

// OrdersToCopy is c with the number of the orders that the deletion gave, when an instance
// has a directory to copy them into: this one (here), or another one, whose place the
// catalog has. An empty deletion gave none.
func (c *ColdArchives) OrdersToCopy(ctx context.Context, pool *pgxpool.Pool, deletion string, here bool) *ColdArchives {
	if c == nil || deletion == "" {
		return c
	}
	var given int64
	var place bool
	if err := pool.QueryRow(ctx, `SELECT count(*), EXISTS (SELECT 1 FROM context_call_archive_stores WHERE retired_at IS NULL)
	  FROM context_call_archive_erasures WHERE deletion_id = $1::uuid`, deletion).Scan(&given, &place); err != nil {
		slog.Warn("call archive: the orders of a deletion could not be counted; order_copies of the status has all that are not copied", "id", deletion, "error", err)
	} else if given > 0 && (here || place) {
		c.NotCopied = &given
	}
	return c
}

// PruneOption is what a delete of a tenant (PruneTenant) has to do with the erasure orders
// beyond giving them.
type PruneOption func(*pruneGiven)

type pruneGiven struct {
	upTo       *time.Time
	deletionID *string
}

// PruneAsOf is for a delete that is run again on a database that was restored from an
// older dump: when the first one ran. Everything of the tenant goes all the same; of the
// files of the call archive only what they hold up to then, because a name of its scopes
// can have come back since and be nobody's (ArchiveOrder.takesScopes).
func PruneAsOf(at time.Time) PruneOption { return func(g *pruneGiven) { g.upTo = &at } }

// PruneDeletionID puts into id the one that the orders of this run have. Two deletes of a
// tenant can run side by side, each with an id of its own, so nothing else tells whose
// orders are whose. A run that stopped before it could give an order leaves id as it is.
func PruneDeletionID(id *string) PruneOption { return func(g *pruneGiven) { g.deletionID = id } }

const (
	countAttemptsSQL = `SELECT count(*) FROM context_call_archive_cold c WHERE ` + openAttempt
	countFilesSQL    = `SELECT count(DISTINCT g.archive_id), count(DISTINCT g.archive_id) FILTER (WHERE g.applied_at IS NULL), (` + countAttemptsSQL + `)
  FROM context_call_archive_erasures e JOIN context_call_archive_erasure_targets g ON g.erasure_id = e.id WHERE `
	countDeletionFilesSQL = countFilesSQL + `e.deletion_id = $1::uuid`
	countTenantFilesSQL   = countFilesSQL + `e.reason = 'tenant_delete' AND e.tenant_id = $1::uuid`
)

// coldArchives counts the files of a deletion that has ended, or stopped. It
// answers nil when they cannot be counted: the deletion stands, and its answer
// must not say that it reached no file.
func coldArchives(ctx context.Context, pool *pgxpool.Pool, sql, id string) *ColdArchives {
	have, err := haveErasures(ctx, pool)
	c := &ColdArchives{}
	if err == nil && have {
		err = pool.QueryRow(ctx, sql, id).Scan(&c.Matched, &c.Pending, &c.Unpublished)
	}
	if err != nil {
		slog.Warn("call archive: the files a deletion reaches could not be counted; manage call-archive-report names them", "id", id, "error", err)
		return nil
	}
	return c
}

// TenantColdArchives is the files the delete of the tenant reached: by all its
// runs, when it took more than one. nil: they could not be counted.
func TenantColdArchives(ctx context.Context, pool *pgxpool.Pool, tenantID string) *ColdArchives {
	return coldArchives(ctx, pool, countTenantFilesSQL, tenantID)
}

// TenantDeletedAsOf is up to when the delete of the tenant took rows of the call
// archive, and the scopes it had: what the same delete is given to be run again on a
// restored database, and what a clear in its place is given on one that never had the
// tenant. nil: it had no scope, or it could not be read.
func TenantDeletedAsOf(ctx context.Context, pool *pgxpool.Pool, tenantID string) (at *time.Time, scopes []string) {
	if err := pool.QueryRow(ctx, `SELECT max(e.as_of), array_agg(DISTINCT s.scope ORDER BY s.scope) FROM context_call_archive_erasures e, unnest(e.scopes) AS s(scope)
	  WHERE e.reason = 'tenant_delete' AND e.tenant_id = $1::uuid AND e.covers = 'scopes'`, tenantID).Scan(&at, &scopes); err != nil {
		slog.Warn("call archive: the time of a tenant's delete could not be read", "tenant_id", tenantID, "error", err)
		return nil, nil
	}
	return at, scopes
}

// LeftByAsOf counts what a deletion that was given a time (CheckAsOf) did not take because
// it came after that time, under the names that its answer has for what it took. Without
// it a time that is too early reads as a success that found nothing. It is counted when
// the deletion is done, so what came in the meantime is in it. nil: it could not be
// counted; the deletion stands.
//
// cold_archives are files, not rows: those with rows of the scopes that were begun after
// the time (fileBegun), and so can hold rows that were written after it. The catalog does
// not have when a row was written, so all of the scopes' rows can be older. None means that
// no file which the catalog knows holds one that was left, but for the case at fileBegun.
// Of a file that the catalog does not know, such as one that adopt is still to take after a
// restore, it says nothing. A file with rows on both sides of the time is one that an order
// names as well.
type LeftByAsOf map[string]int64

// fileBegun is when the packing of the file c began, which its id says: the rows were read
// after that, so one that was written in between, and after a time that is in between as
// well, is left in a file that does not count. (packed_at would be the strict limit, but for
// a file that was adopted it is the time of that.)
const fileBegun = `coalesce(uuid_extract_timestamp(c.id), c.packed_at)`

// orWarn is n, or nil and a warning when counting it failed.
func (n LeftByAsOf) orWarn(err error, id string) LeftByAsOf {
	if err != nil {
		slog.Warn("call archive: what a deletion left for the time it was given could not be counted", "id", id, "error", err)
		return nil
	}
	return n
}

const (
	laterFilesSQL = `SELECT count(DISTINCT c.id) FROM context_call_archive_erasures e, context_call_archive_cold c
  WHERE e.covers = 'scopes' AND ` + fileOfItsScopes + ` AND ` + fileBegun + ` > e.as_of AND `
	laterDeletionFilesSQL = laterFilesSQL + `e.deletion_id = $1::uuid`
	laterTenantFilesSQL   = laterFilesSQL + `e.reason = 'tenant_delete' AND e.tenant_id = $1::uuid`
)

func laterFiles(ctx context.Context, pool *pgxpool.Pool, sql, id string) (n int64, err error) {
	if have, err := haveErasures(ctx, pool); err != nil || !have {
		return 0, err
	}
	err = pool.QueryRow(ctx, sql, id).Scan(&n)
	return n, err
}

// TenantLeftByAsOf is what the delete of the tenant left in files. In the table nothing
// of it stays, whatever time it was given.
func TenantLeftByAsOf(ctx context.Context, pool *pgxpool.Pool, tenantID string) LeftByAsOf {
	files, err := laterFiles(ctx, pool, laterTenantFilesSQL, tenantID)
	return LeftByAsOf{"cold_archives": files}.orWarn(err, tenantID)
}

// purgeFilesSQL counts, for a dry run, the files a purge would name: behind
// purgeGoneSQL, those with one of its blocks, and with $%[1]d those with rows of
// the scope that show no block and were the owner's ($%[2]d) or nobody's. Pending:
// those that wait for an order of an earlier deletion of the same owner: its
// admin may be asking, who must not learn when other tenants delete. With $%[3]d the
// second kind counts only when it was begun after that time.
const purgeFilesSQL = `, f AS (
  SELECT c.id FROM ctx_call_archive_files_of(ARRAY(SELECT id FROM gone)) AS b(id) JOIN context_call_archive_cold c ON c.id = b.id WHERE ` + publishedFile + `
  UNION
  SELECT c.id FROM context_call_archive_cold c WHERE $%[1]d::bool AND ` + publishedFile + ` AND c.scopes ? $1::text AND c.rows_without_block_ids > 0 AND ($%[3]d::timestamptz IS NULL OR ` + fileBegun + ` > $%[3]d)
     AND ($%[2]d::text = '' OR c.scopes->$1::text ?| ARRAY[$%[2]d::text, ''])
)
SELECT count(*), count(*) FILTER (WHERE EXISTS (SELECT 1 FROM context_call_archive_erasure_targets g JOIN context_call_archive_erasures e ON e.id = g.erasure_id
         WHERE g.archive_id = f.id AND g.applied_at IS NULL AND e.tenant_id IS NOT DISTINCT FROM NULLIF($%[2]d::text, '')::uuid)) FROM f`

// purgeWouldReach is a dry run's ColdArchives; match and args are purgeMatch's,
// owner is the scope's ("": nobody). after: see purgeFilesSQL.
func purgeWouldReach(ctx context.Context, pool *pgxpool.Pool, match string, args []any, unfiltered bool, owner string, after *time.Time) (*ColdArchives, error) {
	c := &ColdArchives{}
	have, err := haveErasures(ctx, pool)
	if err != nil || !have {
		return c, err
	}
	// Without a file there is nothing to walk the scope's blocks again for.
	var published bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive_cold c WHERE `+publishedFile+`), (`+countAttemptsSQL+`)`).Scan(&published, &c.Unpublished); err != nil || !published {
		return c, err
	}
	sql := fmt.Sprintf(purgeGoneSQL, match) + fmt.Sprintf(purgeFilesSQL, len(args)+1, len(args)+2, len(args)+3)
	if err := pool.QueryRow(ctx, sql, append(append([]any{}, args...), unfiltered, owner, after)...).Scan(&c.Matched, &c.Pending); err != nil {
		return c, fmt.Errorf("store: purge count files: %w", err)
	}
	return c, nil
}
