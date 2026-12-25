package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// The indexes a migration file cannot see to itself (issue #536). The runner
// applies each file in one transaction:
//
//   - CREATE INDEX CONCURRENTLY is refused there, so a file that builds an index
//     keeps every writer of the table out for the build. The files 171 to 208
//     went around that by a row threshold: at or above it they build nothing,
//     and the statements that read the index stay in their form without it. The
//     daemon builds what is missing once it is up, beside the running readers
//     and writers (SettleIndexes).
//   - DROP INDEX takes ACCESS EXCLUSIVE, which a file that already holds a
//     weaker lock on the table must not ask for: a transaction that has read the
//     table and now waits to write it would wait for the file and the file for
//     it. So an index nothing reads any more is dropped after the chain
//     (dropRetired), and by the daemon where a reader is in the way then.

// schemaIndex is an index the daemon builds or the runner drops outside a
// migration file.
type schemaIndex struct {
	name string
	// def is the index as pg_get_indexdef shows it, and the statement that
	// builds it, unless PostgreSQL shows an index built from it in another form:
	// then build is the statement, and restored that other form, which an index
	// has that pg_restore built.
	def, build, restored string
	// was is the definition an earlier release gave the name; "" for none. The
	// daemon builds def beside it and puts it in its place (replaceIndex), and
	// what reads the index runs on either.
	was string
}

func (x schemaIndex) buildSQL() string {
	stmt := x.def
	if x.build != "" {
		stmt = x.build
	}
	return strings.Replace(stmt, " INDEX ", " INDEX CONCURRENTLY ", 1)
}

// table is the table of x.
func (x schemaIndex) table() string {
	_, on, _ := strings.Cut(x.def, " ON ")
	table, _, _ := strings.Cut(on, " ")
	return table
}

// is reports whether def is the definition of x, whatever its storage parameters:
// an index an operator gave a fillfactor serves the same statements, and is no
// other one to replace (the contract reports the parameter).
func (x schemaIndex) is(def string) bool {
	def = storageParams.ReplaceAllString(def, "")
	return def == storageParams.ReplaceAllString(x.def, "") || x.restored != "" && def == storageParams.ReplaceAllString(x.restored, "")
}

// wasBefore reports whether def is the definition an earlier release gave the
// name, whatever its storage parameters.
func (x schemaIndex) wasBefore(def string) bool {
	return x.was != "" && storageParams.ReplaceAllString(def, "") == x.was
}

// storageParams is the WITH clause of pg_get_indexdef: behind the columns, before
// the predicate.
var storageParams = regexp.MustCompile(` WITH \([^)]*\)`)

// blockIdentity is the index behind blockIdentityIndex, which migration 210
// builds itself.
var blockIdentity = schemaIndex{name: blockIdentityIndex, def: `CREATE UNIQUE INDEX uq_blocks_identity ON public.context_blocks USING btree (scope, category COLLATE "C", title COLLATE "C") INCLUDE (type_name, id) WHERE (NOT is_archived)`}

// The two indexes the backfill picks unembedded blocks from, without the parked
// ones since migration 212, and the index of the parked ones.
var (
	pendingScopeSensIndex = schemaIndex{name: "idx_embedding_pending_scope_sens",
		def: `CREATE INDEX idx_embedding_pending_scope_sens ON public.context_blocks USING btree (scope, sensitivity, created_at, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded) AND (NOT embed_parked))`,
		was: `CREATE INDEX idx_embedding_pending_scope_sens ON public.context_blocks USING btree (scope, sensitivity, created_at, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded))`}
	pendingSensIndex = schemaIndex{name: "idx_embedding_pending_sens",
		def: `CREATE INDEX idx_embedding_pending_sens ON public.context_blocks USING btree (sensitivity, created_at, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded) AND (NOT embed_parked))`,
		was: `CREATE INDEX idx_embedding_pending_sens ON public.context_blocks USING btree (sensitivity, created_at, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded))`}
	parkedIndex = schemaIndex{name: "idx_blocks_embed_parked",
		def: `CREATE INDEX idx_blocks_embed_parked ON public.context_blocks USING btree (scope, id) WHERE embed_parked`}
)

// The indexes of a project's mappings since migration 213: what a push lists,
// what stands behind the push gate, and the flagged ones, which earlier releases
// had on the project alone.
var (
	syncMapAheadIndex = schemaIndex{name: "idx_sync_map_ahead",
		def: `CREATE INDEX idx_sync_map_ahead ON public.context_project_sync_map USING btree (project_id, entity_kind, forge_id, block_id) WHERE (ahead AND (NOT conflict))`}
	syncMapGatedIndex = schemaIndex{name: "idx_sync_map_gated",
		def: `CREATE INDEX idx_sync_map_gated ON public.context_project_sync_map USING btree (project_id, block_id) WHERE (synced_at = 'infinity'::timestamp with time zone)`}
	syncMapConflictIndex = schemaIndex{name: "idx_sync_map_conflict",
		def: `CREATE INDEX idx_sync_map_conflict ON public.context_project_sync_map USING btree (project_id, block_id) WHERE conflict`,
		was: `CREATE INDEX idx_sync_map_conflict ON public.context_project_sync_map USING btree (project_id) WHERE conflict`}
)

// leftOutIndexes are the indexes a file before 210 leaves unbuilt at or above
// its row threshold (171-208), the two of 210 that are no more than a shorter
// way to an answer, the three of 212, which that file builds in an empty store
// only, and the three of 213, which that file builds where nothing is mapped.
// SettleIndexes builds what is missing of them, one after the other in this
// order. None is unique: while a unique index is built
// or dropped CONCURRENTLY, PostgreSQL maintains it but takes it for no ON
// CONFLICT target, and of two first stores of one identity one failed with
// 23505.
var leftOutIndexes = []schemaIndex{
	parkedIndex,
	pendingScopeSensIndex,
	pendingSensIndex,
	syncMapAheadIndex,
	syncMapGatedIndex,
	syncMapConflictIndex,
	{name: "idx_embedding_pending_type_scope", def: `CREATE INDEX idx_embedding_pending_type_scope ON public.context_blocks USING btree (type_name, scope, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded))`},
	{name: "idx_embedding_stale_scope_sens", def: `CREATE INDEX idx_embedding_stale_scope_sens ON public.context_blocks USING btree (scope, sensitivity, created_at, id) WHERE (embedding_stale AND (NOT is_archived))`},
	{name: "idx_embedding_stale_sens", def: `CREATE INDEX idx_embedding_stale_sens ON public.context_blocks USING btree (sensitivity, created_at, id) WHERE (embedding_stale AND (NOT is_archived))`},
	{name: "idx_blocks_embed_excluded", def: `CREATE INDEX idx_blocks_embed_excluded ON public.context_blocks USING btree (type_name, scope, id) WHERE (embed_excluded AND (NOT is_archived))`},
	{name: "idx_guard_pending_type", def: `CREATE INDEX idx_guard_pending_type ON public.context_blocks USING btree (type_name, timezone('UTC'::text, created_at)) WHERE ((NOT is_archived) AND ((metadata ->> 'guard_checked_at'::text) IS NULL) AND (embedding IS NOT NULL) AND (NOT embedding_stale) AND ((category)::text <> 'index'::text) AND ((lifecycle_state)::text = 'knowledge'::text))`},
	{name: "idx_context_derived_identity", def: `CREATE INDEX idx_context_derived_identity ON public.context_blocks USING btree (category, title COLLATE "C", scope) WHERE (metadata ? 'provenance'::text)`},
	{name: "idx_blocks_dream_eligible",
		def:      `CREATE INDEX idx_blocks_dream_eligible ON public.context_blocks USING btree (scope, type_name) WHERE ((NOT is_archived) AND ((lifecycle_state)::text = ANY ((ARRAY['knowledge'::character varying, 'canonical'::character varying, 'synthesis'::character varying])::text[])))`,
		build:    `CREATE INDEX idx_blocks_dream_eligible ON public.context_blocks (scope, type_name) WHERE NOT is_archived AND lifecycle_state IN ('knowledge', 'canonical', 'synthesis')`,
		restored: `CREATE INDEX idx_blocks_dream_eligible ON public.context_blocks USING btree (scope, type_name) WHERE ((NOT is_archived) AND ((lifecycle_state)::text = ANY (ARRAY[('knowledge'::character varying)::text, ('canonical'::character varying)::text, ('synthesis'::character varying)::text])))`},
	{name: "idx_blocks_scope_updated", def: `CREATE INDEX idx_blocks_scope_updated ON public.context_blocks USING btree (scope, updated_at DESC, id DESC) WHERE (NOT is_archived)`},
	{name: "idx_blocks_scope_category_updated", def: `CREATE INDEX idx_blocks_scope_category_updated ON public.context_blocks USING btree (scope, category, updated_at DESC, id DESC) WHERE (NOT is_archived)`},
	{name: "idx_blocks_scope_sensitivity_updated", def: `CREATE INDEX idx_blocks_scope_sensitivity_updated ON public.context_blocks USING btree (scope, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> 'credentials'::text))`},
	{name: "idx_blocks_scope_category_sensitivity_updated", def: `CREATE INDEX idx_blocks_scope_category_sensitivity_updated ON public.context_blocks USING btree (scope, category, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> 'credentials'::text))`},
	// Not left out by a file: a re-embed migration cleaned up by a release before
	// migration 193 took it along with the old column.
	{name: "idx_blocks_stratify_covering", def: `CREATE INDEX idx_blocks_stratify_covering ON public.context_blocks USING btree (scope, type_name) WHERE ((NOT is_archived) AND (embedding IS NOT NULL))`},
	{name: "idx_embedding_stale_type_scope", def: `CREATE INDEX idx_embedding_stale_type_scope ON public.context_blocks USING btree (type_name, scope, id) WHERE (embedding_stale AND (NOT is_archived))`},
	{name: "idx_blobs_scope_updated", def: `CREATE INDEX idx_blobs_scope_updated ON public.context_blobs USING btree (scope, updated_at DESC, id DESC)`},
	{name: "idx_write_log_matched_block", def: `CREATE INDEX idx_write_log_matched_block ON public.context_write_log USING btree (matched_block_id) WHERE (matched_block_id IS NOT NULL)`},
	{name: "idx_write_log_api_key", def: `CREATE INDEX idx_write_log_api_key ON public.context_write_log USING btree (api_key_id) WHERE (api_key_id IS NOT NULL)`},
	{name: "idx_embed_failures_block", def: `CREATE INDEX idx_embed_failures_block ON public.context_embed_failures USING btree (block_id)`},
	{name: "idx_access_tokens_parent", def: `CREATE INDEX idx_access_tokens_parent ON public.context_access_tokens USING btree (parent_id) WHERE (parent_id IS NOT NULL)`},
	{name: "idx_web_sessions_access_token", def: `CREATE INDEX idx_web_sessions_access_token ON public.context_web_sessions USING btree (access_token_id)`},
	{name: "idx_block_grants_granted_by", def: `CREATE INDEX idx_block_grants_granted_by ON public.context_block_grants USING btree (granted_by) WHERE (granted_by IS NOT NULL)`},
	{name: "idx_oauth_codes_api_key", def: `CREATE INDEX idx_oauth_codes_api_key ON public.context_oauth_codes USING btree (api_key_id)`},
	{name: "idx_chat_sessions_created_by", def: `CREATE INDEX idx_chat_sessions_created_by ON public.context_chat_sessions USING btree (created_by) WHERE (created_by IS NOT NULL)`},
	{name: "idx_blocks_guard_keys", def: `CREATE INDEX idx_blocks_guard_keys ON public.context_blocks USING gin (ctx_guard_keys(title, (content_hash)::text)) WITH (fastupdate=off) WHERE ((NOT is_archived) AND ((lifecycle_state)::text <> 'chunk'::text))`},
}

// guardKeysStatistics goes with idx_blocks_guard_keys: an ANALYZE computes the
// keys of its sample otherwise (migration 208).
const guardKeysStatistics = `ALTER INDEX public.idx_blocks_guard_keys ALTER COLUMN 1 SET STATISTICS 0`

// retiredIndex is an index no statement of this release reads.
type retiredIndex struct {
	schemaIndex
	// since is the version from which on the index is retired; a database
	// below it keeps the index (a capped test chain).
	since int
	// after is the index that has to stand before this one goes; nil for none.
	after *schemaIndex
}

var retiredIndexes = []retiredIndex{
	// The identity of a live block before 210, in the database's collation.
	// While it stands a store of a title of emoji or CJK extension characters
	// compares through strcoll (issue #525).
	{schemaIndex: schemaIndex{name: legacyBlockIdentityIndex, def: `CREATE UNIQUE INDEX uq_context_category_title_scope ON public.context_blocks USING btree (category, title, scope) WHERE (NOT is_archived)`}, since: 210, after: &blockIdentity},
	// Never read; each write of dream_keywords moved the row through it and out
	// of HOT (issue #619).
	{schemaIndex: schemaIndex{name: "idx_blocks_dream_keywords_pending", def: `CREATE INDEX idx_blocks_dream_keywords_pending ON public.context_blocks USING btree (id) WHERE ((dream_keywords IS NULL) AND (NOT is_archived))`}, since: 210},
}

// A retired index is dropped by a plain DROP INDEX that waits for its lock no
// longer than retiredLockTimeout: whoever comes to the table behind it waits
// that long at most, and one that does not come about has changed nothing. (DROP
// INDEX CONCURRENTLY that gives up leaves the index maintained and invalid, and
// for a unique one that is the state the note at leftOutIndexes is about.) A
// start tries retiredAttempts times; the daemon goes on from there.
const (
	retiredLockTimeout = 200 * time.Millisecond
	retiredAttempts    = 3
	retiredPause       = 300 * time.Millisecond
)

// buildLockTimeout bounds each wait of a CREATE INDEX CONCURRENTLY: for its
// table lock, and for the transactions that were open when it began. Nobody
// waits for it: neither a reader nor a writer queues behind it, only a vacuum
// and other DDL of the table do.
const buildLockTimeout = 5 * time.Minute

// The lock of an index build: two daemons that start together would build the
// same index side by side. It is asked for again and again (settleLockPoll) and
// never waited for inside PostgreSQL: a statement that waits holds a snapshot,
// and the build of the lock's holder waits for every older snapshot (40P01; the
// note at events/embed_runtime_index_lock.go). runtimeIndexLockSQL is the lock
// under which a re-embed migration builds its own indexes on context_blocks:
// while it is taken nothing is built here. withSettleLock gives both back.
const (
	settleLockSQL       = `SELECT pg_try_advisory_lock(hashtext('ctx:migrations'), hashtext('indexes'))`
	runtimeIndexLockSQL = `SELECT pg_try_advisory_lock(hashtext('ctx:runtime_index'), hashtext('context_blocks'))`

	settleLockPoll      = 200 * time.Millisecond
	settleUnlockTimeout = 5 * time.Second
)

// ownNames has the definitions of this file and those PostgreSQL shows compared
// as both were written: under a quote_all_identifiers = on of the role or the
// database it quotes every name, and no index of ctx was one. The contract names
// the setting (setting:quote_all_identifiers), which the statements that need an
// index run under.
const ownNames = `quote_all_identifiers = off`

// indexStateSQL reads what holds the name $1 in the public schema: whether it
// is an index, its definition, whether it is valid and the table whose constraint
// it belongs to.
const indexStateSQL = `SELECT c.relkind = 'i', COALESCE(pg_get_indexdef(ix.indexrelid), ''), COALESCE(ix.indisvalid, false),
	       COALESCE((SELECT 'public.' || quote_ident(t.relname) FROM pg_constraint con JOIN pg_class t ON t.oid = con.conrelid
	                  WHERE con.conindid = c.oid AND con.contype IN ('p', 'u', 'x')), '')
	  FROM pg_class c
	  JOIN pg_namespace n ON n.oid = c.relnamespace
	  LEFT JOIN pg_index ix ON ix.indexrelid = c.oid
	 WHERE n.nspname = 'public' AND c.relname = $1`

// indexState is what indexStateSQL found.
type indexState struct {
	exists, index, valid bool
	def, constraintOf    string
}

func readIndexState(ctx context.Context, q pgxdb.Rower, name string) (indexState, error) {
	s := indexState{exists: true}
	err := q.QueryRow(ctx, indexStateSQL, name).Scan(&s.index, &s.def, &s.valid, &s.constraintOf)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexState{}, nil
	}
	if err != nil {
		return indexState{}, fmt.Errorf("reading the index %s: %w", name, err)
	}
	return s, nil
}

var (
	errSettleBusy       = errors.New("another ctxd instance on this database builds them")
	errRuntimeIndexBusy = errors.New("a re-embed migration builds its indexes on context_blocks")
)

// SettleIndexes brings the indexes to what this release reads, beside the
// running readers and writers, and reports how many it dropped and built: the
// retired ones the start could not drop, and, unless build is false, those of
// leftOutIndexes that are missing, CONCURRENTLY and one after the other. Until
// one of these stands, the statements that read it are sent in their form
// without it, at its cost. An error says what is still to do, and that asking
// again later may do it. A missing index is built whoever took it away. wait is
// how long it waits for another instance that builds; 0 does not.
func SettleIndexes(ctx context.Context, pool *pgxpool.Pool, build bool, wait time.Duration) (changed int, err error) {
	changed, err = dropRetired(ctx, pool, math.MaxInt)
	if !build {
		return changed, err
	}
	built, berr := buildLeftOut(ctx, pool, wait)
	return changed + built, errors.Join(err, berr)
}

// dropRetired drops the retired indexes that still stand and returns how many.
// The steady state is one catalog read.
func dropRetired(ctx context.Context, pool *pgxpool.Pool, maxVersion int) (dropped int, err error) {
	var names []string
	for _, x := range retiredIndexes {
		if x.since <= maxVersion {
			names = append(names, x.name)
		}
	}
	var standing []string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(c.relname::text), '{}') FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = ANY($1::text[])`, names).Scan(&standing); err != nil {
		return 0, fmt.Errorf("looking for retired indexes: %w", err)
	}
	var errs []error
	for _, x := range retiredIndexes {
		if !slices.Contains(standing, x.name) {
			continue
		}
		for try := 1; ; try++ {
			err := dropRetiredIndex(ctx, pool, x)
			if err == nil {
				dropped++
				slog.Info("retired index dropped", "index", x.name)
				break
			}
			if sqlState(err) != "55P03" || try == retiredAttempts || ctx.Err() != nil {
				errs = append(errs, fmt.Errorf("the retired index %s: %w", x.name, err))
				break
			}
			time.Sleep(retiredPause)
		}
	}
	return dropped, errors.Join(errs...)
}

// dropRetiredIndex drops x in a transaction of its own; one that another
// instance dropped meanwhile is as good as dropped here.
func dropRetiredIndex(ctx context.Context, pool *pgxpool.Pool, x retiredIndex) error {
	return pgxdb.Write(ctx, pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL `+ownNames); err != nil {
			return err
		}
		s, err := readIndexState(ctx, tx, x.name)
		if err != nil || !s.exists {
			return err
		}
		if !x.is(s.def) {
			return nameHeld(s, x.name, notDeclared)
		}
		if x.after != nil {
			next, err := readIndexState(ctx, tx, x.after.name)
			if err != nil {
				return err
			}
			if !next.valid || !x.after.is(next.def) {
				return fmt.Errorf("%s, which takes its place, does not stand", x.after.name)
			}
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'; DROP INDEX IF EXISTS public.%s`, retiredLockTimeout.Milliseconds(), x.name))
		return err
	})
}

// buildLeftOut is the second half of SettleIndexes. The steady state is one
// catalog read (leftOutStand).
func buildLeftOut(ctx context.Context, pool *pgxpool.Pool, wait time.Duration) (built int, err error) {
	stand, err := leftOutStand(ctx, pool)
	if err != nil || stand {
		return 0, err
	}
	err = withSettleLock(ctx, pool, wait, func(conn *pgx.Conn) error {
		var errs []error
		for _, x := range leftOutIndexes {
			started := time.Now()
			ok, err := ensureIndex(ctx, conn, x, declaredElsewise)
			if ok && x.name == "idx_blocks_guard_keys" {
				_, err = conn.Exec(ctx, guardKeysStatistics)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("the index %s: %w", x.name, nameLongTitles(ctx, conn, err)))
				if ctx.Err() != nil {
					break
				}
				continue
			}
			if ok {
				built++
				slog.Info("missing index built", "index", x.name, "duration", time.Since(started))
			}
		}
		return errors.Join(errs...)
	})
	return built, err
}

// SettlesIndex reports whether a start builds the index name where it is missing
// (SettleIndexes).
func SettlesIndex(name string) bool {
	return slices.ContainsFunc(leftOutIndexes, func(x schemaIndex) bool { return x.name == name })
}

// leftOutStand reports whether every index of leftOutIndexes stands valid. It
// compares the definitions, not the names alone: a valid index of another
// definition under one of the names serves no statement of this release, and
// with every name held nobody would have said so again after the start
// (issue #536).
func leftOutStand(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	names := make([]string, len(leftOutIndexes))
	for i, x := range leftOutIndexes {
		names[i] = x.name
	}
	defs := make(map[string]string, len(names))
	err := pgxdb.Write(ctx, pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL `+ownNames); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.relname::text, pg_get_indexdef(i.indexrelid) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND i.indisvalid AND c.relname = ANY($1::text[])`, names)
		if err != nil {
			return err
		}
		var name, def string
		_, err = pgx.ForEachRow(rows, []any{&name, &def}, func() error { defs[name] = def; return nil })
		return err
	})
	if err != nil {
		return false, fmt.Errorf("looking for missing indexes: %w", err)
	}
	return !slices.ContainsFunc(leftOutIndexes, func(x schemaIndex) bool { return !x.is(defs[x.name]) }), nil
}

// withSettleLock runs fn on a connection that holds the locks of an index
// build. It asks for them until wait has passed; with a wait of 0 it asks once.
func withSettleLock(ctx context.Context, pool *pgxpool.Pool, wait time.Duration, fn func(*pgx.Conn) error) error {
	pc, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("a connection for the index builds: %w", err)
	}
	conn := pc.Conn()
	defer func() {
		// The settings and the locks end with the settled connection; one that
		// does not answer is closed, and the server ends both.
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleUnlockTimeout)
		defer cancel()
		if _, err := conn.Exec(end, `SELECT pg_advisory_unlock_all(); RESET lock_timeout; RESET quote_all_identifiers`); err != nil {
			_ = conn.Close(end)
		}
		pc.Release()
	}()
	started := time.Now()
	for _, l := range []struct {
		sql  string
		busy error
	}{{settleLockSQL, errSettleBusy}, {runtimeIndexLockSQL, errRuntimeIndexBusy}} {
		for {
			var got bool
			if err := conn.QueryRow(ctx, l.sql).Scan(&got); err != nil {
				return fmt.Errorf("the lock of the index builds: %w", err)
			}
			if got {
				break
			}
			if time.Since(started) >= wait {
				return l.busy
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(settleLockPoll):
			}
		}
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf(`SET lock_timeout = '%dms'; SET %s`, buildLockTimeout.Milliseconds(), ownNames)); err != nil {
		return fmt.Errorf("the settings of the index builds: %w", err)
	}
	return fn(conn)
}

// nameHeld is the error for a name of ctx's that something else has, with what an
// operator does about it: about says it for an index. Any other relation is not
// ctx's to drop, and another name leaves it whole.
func nameHeld(s indexState, name string, about func(s indexState, name string) string) error {
	if s.def == "" {
		return errors.New("the name is held by a relation of public that is no index; the next attempt goes on once it has another name: " +
			briefly("ALTER TABLE public."+name+" RENAME TO "+name+"_other;") + briefNote)
	}
	return fmt.Errorf("the name is held by another index, %q%s", s.def, about(s, name))
}

// declaredElsewise is nameHeld's about for an index the contract declares: its
// finding shows both definitions and has the statements that put the declared one
// in the other's place, which serves until then. To rename the other would leave
// it behind as an index nobody declared.
func declaredElsewise(_ indexState, name string) string {
	return ": the finding index:" + name + " of `ctx contract` has the statements that put the declared one in its place"
}

// notDeclared is nameHeld's about for a name the contract does not declare. A
// constraint has the name of its index, which goes with it and not alone.
func notDeclared(s indexState, name string) string {
	if s.constraintOf != "" {
		return ", which ctx neither built nor reads: once nobody needs it, " + briefly("ALTER TABLE "+s.constraintOf+" DROP CONSTRAINT "+name+";") + " ends this" + briefNote
	}
	return ", which ctx neither built nor reads: once nobody needs it, DROP INDEX CONCURRENTLY public." + name + "; ends this"
}

// briefly is stmt, to be pasted, under the bound of a retired index's drop: who
// comes to the table behind it waits no longer. briefNote is said behind it.
func briefly(stmt string) string {
	return fmt.Sprintf("DO $$ BEGIN SET LOCAL lock_timeout = '%dms'; %s END $$;", retiredLockTimeout.Milliseconds(), stmt)
}

const briefNote = " (Behind a transaction that is still at it this ends at the lock_timeout, an example, with nothing changed: run it again.)"

// ensureIndex builds x unless it stands. What an aborted CONCURRENTLY build left
// of it is dropped first; anything else that holds the name stays, and held says
// what to do about an index that does.
func ensureIndex(ctx context.Context, conn *pgx.Conn, x schemaIndex, held func(s indexState, name string) string) (built bool, err error) {
	s, err := readIndexState(ctx, conn, x.name)
	if err != nil {
		return false, err
	}
	if s.exists {
		if s.valid && x.is(s.def) {
			return false, nil
		}
		if s.valid && x.wasBefore(s.def) {
			return replaceIndex(ctx, conn, x)
		}
		if !x.is(s.def) && !x.wasBefore(s.def) {
			return false, nameHeld(s, x.name, held)
		}
		// An operator's own build looks the same until it is done.
		var building bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index WHERE index_relid = to_regclass($1))`, "public."+x.name).Scan(&building); err != nil {
			return false, fmt.Errorf("looking for a build of it: %w", err)
		}
		if building {
			return false, errors.New("another session builds it")
		}
		if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY public.`+x.name); err != nil {
			return false, fmt.Errorf("dropping the unfinished one: %w", err)
		}
	}
	if _, err := conn.Exec(ctx, x.buildSQL()); err != nil {
		if sqlState(err) == "42P07" { // the name was taken since the read above
			return false, err
		}
		// What it left behind costs every write and serves no read.
		if _, derr := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS public.`+x.name); derr != nil {
			err = fmt.Errorf("%w (and its unfinished index stays: %w)", err, derr)
		}
		return false, err
	}
	return true, nil
}

// replaceIndex builds x beside the index of its earlier definition (x.was),
// which goes on serving the reads, and then puts it in that one's place. What a
// swap that did not come about leaves is the finished successor, and the next
// attempt only swaps.
func replaceIndex(ctx context.Context, conn *pgx.Conn, x schemaIndex) (bool, error) {
	next := schemaIndex{name: x.name + "_new"}
	next.def = strings.Replace(x.def, " INDEX "+x.name+" ON ", " INDEX "+next.name+" ON ", 1)
	if _, err := ensureIndex(ctx, conn, next, notDeclared); err != nil {
		return false, fmt.Errorf("its successor %s: %w", next.name, err)
	}
	for try := 1; ; try++ {
		err := swapIndex(ctx, conn, x, next)
		if err == nil {
			return true, nil
		}
		if sqlState(err) != "55P03" || try == retiredAttempts || ctx.Err() != nil {
			return false, fmt.Errorf("putting %s in its place: %w", next.name, err)
		}
		time.Sleep(retiredPause)
	}
}

// swapIndex drops the index of x's earlier definition and gives next its name,
// under the same bound as the drop of a retired index. It looks at both again
// under the lock of their table: the confirm of a re-embed migration renames the
// columns of context_blocks and with them what the two are about.
func swapIndex(ctx context.Context, conn *pgx.Conn, x, next schemaIndex) error {
	return pgxdb.Write(ctx, conn, pgxdb.Stages{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'; LOCK TABLE %s IN ACCESS EXCLUSIVE MODE`, retiredLockTimeout.Milliseconds(), x.table())); err != nil {
			return err
		}
		old, err := readIndexState(ctx, tx, x.name)
		if err != nil {
			return err
		}
		built, err := readIndexState(ctx, tx, next.name)
		if err != nil {
			return err
		}
		if !x.wasBefore(old.def) || !built.valid || !next.is(built.def) {
			return fmt.Errorf("the indexes changed meanwhile: %q, %q", old.def, built.def)
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`DROP INDEX public.%s; ALTER INDEX public.%s RENAME TO %s`, x.name, next.name, x.name))
		return err
	})
}
