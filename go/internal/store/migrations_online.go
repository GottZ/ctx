package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// What a migration file cannot do itself. The runner applies each file in one
// transaction, and CREATE and DROP INDEX CONCURRENTLY are refused there: a file
// that builds an index on a large table keeps every writer of the table out for
// the build, and one that drops an index keeps the readers out as well, until
// it commits. The files before 210 went around the first by a row threshold: at
// or above it they built nothing and left the index to an operator. Since
// migration 210 the runner does both parts around the file (issue #536):
//
//   - before the file, buildOnline builds its indexes CONCURRENTLY, one
//     statement each, outside any transaction. It is a head start and no
//     more: the file adopts an index that stands with its definition and
//     builds what is missing itself. So a build that does not come about
//     (behind a transaction that outlasts onlineLockTimeout, for one) costs the
//     writers the wait they had before, and the file has one path at any size.
//   - after the chain, dropRetired drops the indexes nothing reads any more,
//     CONCURRENTLY. A drop that does not come about is tried again by the
//     daemon once it is up (SettleIndexes); until then the index costs its
//     writes, as before.
//
// Neither has a row threshold: there is no size from which on a start goes
// another way. What the files before 210 left out at theirs, SettleIndexes
// builds in the background of a daemon that is up.

// onlineIndex is an index the runner or the daemon builds or drops outside a
// migration file.
type onlineIndex struct {
	name string
	// def is the index as pg_get_indexdef shows it, and the statement that
	// builds it, unless PostgreSQL shows an index built from it in another form:
	// then build is the statement, and restored that other form, which an index
	// has that pg_restore built.
	def, build, restored string
}

func (x onlineIndex) buildSQL() string {
	stmt := x.def
	if x.build != "" {
		stmt = x.build
	}
	return strings.Replace(stmt, " INDEX ", " INDEX CONCURRENTLY ", 1)
}

// is reports whether def is the definition of x.
func (x onlineIndex) is(def string) bool {
	return def == x.def || x.restored != "" && def == x.restored
}

// blockIdentity is the index behind blockIdentityIndex.
var blockIdentity = onlineIndex{name: blockIdentityIndex, def: `CREATE UNIQUE INDEX uq_blocks_identity ON public.context_blocks USING btree (scope, category COLLATE "C", title COLLATE "C") INCLUDE (type_name, id) WHERE (NOT is_archived)`}

// onlineBuilds are the indexes of a migration file, by its version. The file
// builds the same ones (TestMigration210AdoptsWhatTheRunnerBuilt).
var onlineBuilds = map[int][]onlineIndex{
	210: {
		blockIdentity,
		{name: "idx_embedding_stale_type_scope", def: `CREATE INDEX idx_embedding_stale_type_scope ON public.context_blocks USING btree (type_name, scope, id) WHERE (embedding_stale AND (NOT is_archived))`},
		{name: "idx_blobs_scope_updated", def: `CREATE INDEX idx_blobs_scope_updated ON public.context_blobs USING btree (scope, updated_at DESC, id DESC)`},
	},
}

// leftOutIndexes are the indexes a file before 210 leaves unbuilt at or above
// its row threshold (171-208). SettleIndexes builds what is missing of them, one
// after the other in this order.
var leftOutIndexes = []onlineIndex{
	{name: "idx_embedding_pending_scope_sens", def: `CREATE INDEX idx_embedding_pending_scope_sens ON public.context_blocks USING btree (scope, sensitivity, created_at, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded))`},
	{name: "idx_embedding_pending_sens", def: `CREATE INDEX idx_embedding_pending_sens ON public.context_blocks USING btree (sensitivity, created_at, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded))`},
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
	onlineIndex
	// since is the version from which on the index is retired; a database
	// below it keeps the index (a capped test chain).
	since int
	// after is the index that has to stand before this one goes; nil for none.
	after *onlineIndex
}

var retiredIndexes = []retiredIndex{
	// The identity of a live block before 210, in the database's collation.
	// While it stands a store of a title of emoji or CJK extension characters
	// compares through strcoll (issue #525).
	{onlineIndex: onlineIndex{name: legacyBlockIdentityIndex, def: `CREATE UNIQUE INDEX uq_context_category_title_scope ON public.context_blocks USING btree (category, title, scope) WHERE (NOT is_archived)`}, since: 210, after: &blockIdentity},
	// Never read; each write of dream_keywords moved the row through it and out
	// of HOT (issue #619).
	{onlineIndex: onlineIndex{name: "idx_blocks_dream_keywords_pending", def: `CREATE INDEX idx_blocks_dream_keywords_pending ON public.context_blocks USING btree (id) WHERE ((dream_keywords IS NULL) AND (NOT is_archived))`}, since: 210},
}

// onlineLockTimeout bounds each wait of a CONCURRENTLY statement: for its
// table lock, and for the transactions that were open when it began. It is the
// lock_timeout of the migration files: a boot waits for it.
// settleLockTimeout is the bound of SettleIndexes, for which nobody waits: neither a reader nor a writer queues behind a CONCURRENTLY statement
// that waits, only a vacuum and other DDL of the table do.
const (
	onlineLockTimeout = 3 * time.Second
	settleLockTimeout = 5 * time.Minute
)

// The lock of an online step. withOnlineLock gives all session locks of its
// connection back at its end. Two runners that start together would build the
// same index side by side, and one of them would meet the other's half-built
// one. The second one asks again and again (onlineLockPoll) and never waits
// inside PostgreSQL: a statement that waits holds a snapshot, and the build of
// the lock's holder waits for every older snapshot (40P01; the note at
// events/embed_runtime_index_lock.go). The holder keeps it until its file is
// recorded, so the second one finds the version and skips it.
//
// runtimeIndexLockSQL is the lock under which the re-embed migration of another
// instance builds its own indexes on context_blocks: while it is taken an
// online step leaves the table alone.
const (
	onlineLockSQL       = `SELECT pg_try_advisory_lock(hashtext('ctx:migrations'), hashtext('online'))`
	runtimeIndexLockSQL = `SELECT pg_try_advisory_lock(hashtext('ctx:runtime_index'), hashtext('context_blocks'))`

	onlineLockPoll      = 200 * time.Millisecond
	onlineUnlockTimeout = 5 * time.Second
)

// onlineIndexSQL reads what holds the name $1 in the public schema: whether it
// is an index, its definition and whether it is valid.
const onlineIndexSQL = `SELECT c.relkind = 'i', COALESCE(pg_get_indexdef(ix.indexrelid), ''), COALESCE(ix.indisvalid, false)
	  FROM pg_class c
	  JOIN pg_namespace n ON n.oid = c.relnamespace
	  LEFT JOIN pg_index ix ON ix.indexrelid = c.oid
	 WHERE n.nspname = 'public' AND c.relname = $1`

// indexState is what onlineIndexSQL found.
type indexState struct {
	exists, index, valid bool
	def                  string
}

func readIndexState(ctx context.Context, conn *pgx.Conn, name string) (indexState, error) {
	s := indexState{exists: true}
	err := conn.QueryRow(ctx, onlineIndexSQL, name).Scan(&s.index, &s.def, &s.valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return indexState{}, nil
	}
	if err != nil {
		return indexState{}, fmt.Errorf("reading the index %s: %w", name, err)
	}
	return s, nil
}

// errOnlineBusy: another runner is at an online step.
var errOnlineBusy = errors.New("another ctxd instance on this database is at the same step")

// withOnlineLock runs fn on a connection that holds the lock of an online step.
// It asks for a lock another runner holds until wait has passed; with a wait of
// 0 it asks once. The statements of fn run under lockTimeout.
func withOnlineLock(ctx context.Context, pool *pgxpool.Pool, wait, lockTimeout time.Duration, fn func(*pgx.Conn) error) error {
	pc, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("a connection for the online step: %w", err)
	}
	conn := pc.Conn()
	defer func() {
		// The session settings and the locks end with the settled connection;
		// one that does not answer is closed, and the server ends both.
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), onlineUnlockTimeout)
		defer cancel()
		if _, err := conn.Exec(end, `SELECT pg_advisory_unlock_all(); RESET lock_timeout`); err != nil {
			_ = conn.Close(end)
		}
		pc.Release()
	}()

	started := time.Now()
	for said := false; ; {
		var got bool
		if err := conn.QueryRow(ctx, onlineLockSQL).Scan(&got); err != nil {
			return fmt.Errorf("taking the lock of the online step: %w", err)
		}
		if got {
			break
		}
		if time.Since(started) >= wait {
			return errOnlineBusy
		}
		if !said {
			said = true
			slog.Info("another instance builds the indexes of a migration, waiting", "max_wait", wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(onlineLockPoll):
		}
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf(`SET lock_timeout = '%dms'`, lockTimeout.Milliseconds())); err != nil {
		return fmt.Errorf("the lock_timeout of the online step: %w", err)
	}
	return fn(conn)
}

// beforeOnlineFile is the test seam between the builds and their file; nil in
// production.
var beforeOnlineFile func(version int)

// applyOnline applies a file whose indexes the runner builds first: the builds,
// then the file, under one hold of the online lock.
func applyOnline(ctx context.Context, pool *pgxpool.Pool, version int, builds []onlineIndex, wait time.Duration, apply func() error) error {
	applied := errAppliedMeanwhile
	err := withOnlineLock(ctx, pool, wait, onlineLockTimeout, func(conn *pgx.Conn) error {
		var recorded bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM _migrations WHERE version = $1)", version).Scan(&recorded); err != nil {
			return fmt.Errorf("checking migration %d under the online lock: %w", version, err)
		}
		if recorded {
			return nil
		}
		buildOnline(ctx, conn, version, builds)
		if beforeOnlineFile != nil {
			beforeOnlineFile(version)
		}
		applied = apply()
		return nil
	})
	if errors.Is(err, errOnlineBusy) {
		return fmt.Errorf("%w: migration %d: %w for longer than %s", ErrMigrationLockTimeout, version, err, wait)
	}
	if err != nil {
		return err
	}
	return applied
}

// buildOnline builds the indexes of migration version that do not stand yet.
// It reports nothing: what it could not build, the file builds.
func buildOnline(ctx context.Context, conn *pgx.Conn, version int, builds []onlineIndex) {
	if err := takeRuntimeIndexLock(ctx, conn); err != nil {
		slog.Warn("migration indexes not built ahead of their file; the file builds them under a lock that keeps writers out",
			"version", version, "error", err)
		return
	}
	for _, x := range builds {
		started := time.Now()
		built, err := ensureOnlineIndex(ctx, conn, x)
		switch {
		case err != nil:
			slog.Warn("migration index not built ahead of its file; the file builds it under a lock that keeps writers out",
				"version", version, "index", x.name, "error", err)
		case built:
			slog.Info("migration index built beside the running writers", "version", version, "index", x.name, "duration", time.Since(started))
		}
	}
}

// errRuntimeIndexBusy: another instance builds a re-embed migration's index.
var errRuntimeIndexBusy = errors.New("a re-embed migration builds its indexes on context_blocks")

// takeRuntimeIndexLock tries the lock of the re-embed migration's index builds;
// withOnlineLock gives it back.
func takeRuntimeIndexLock(ctx context.Context, conn *pgx.Conn) error {
	var got bool
	if err := conn.QueryRow(ctx, runtimeIndexLockSQL).Scan(&got); err != nil {
		return fmt.Errorf("the lock of the runtime indexes: %w", err)
	}
	if !got {
		return errRuntimeIndexBusy
	}
	return nil
}

// ensureOnlineIndex builds x unless it stands. What an aborted CONCURRENTLY
// build left of it is dropped first; anything else that holds the name stays.
func ensureOnlineIndex(ctx context.Context, conn *pgx.Conn, x onlineIndex) (built bool, err error) {
	s, err := readIndexState(ctx, conn, x.name)
	if err != nil {
		return false, err
	}
	if s.exists {
		if s.valid && x.is(s.def) {
			return false, nil
		}
		if !x.is(s.def) {
			return false, fmt.Errorf("the name %s is held by something else: %q", x.name, s.def)
		}
		// An operator's own build looks the same until it is done.
		var building bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index WHERE index_relid = to_regclass($1))`, "public."+x.name).Scan(&building); err != nil {
			return false, fmt.Errorf("looking for a build of %s: %w", x.name, err)
		}
		if building {
			return false, fmt.Errorf("another session builds %s", x.name)
		}
		if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY public.`+x.name); err != nil {
			return false, fmt.Errorf("dropping the unfinished %s: %w", x.name, err)
		}
	}
	if _, err := conn.Exec(ctx, x.buildSQL()); err != nil {
		if sqlState(err) == "42P07" { // the name was taken since the read above
			return false, err
		}
		// Not left to the file: it would take ACCESS EXCLUSIVE to drop it.
		if _, derr := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS public.`+x.name); derr != nil {
			err = fmt.Errorf("%w (and its unfinished index stays: %w)", err, derr)
		}
		return false, err
	}
	return true, nil
}

// dropRetired drops the retired indexes that still stand and returns how many.
// The steady state is one catalog read.
func dropRetired(ctx context.Context, pool *pgxpool.Pool, maxVersion int, lockTimeout time.Duration) (dropped int, err error) {
	names := make([]string, 0, len(retiredIndexes))
	for _, x := range retiredIndexes {
		if x.since <= maxVersion {
			names = append(names, x.name)
		}
	}
	var standing int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = ANY($1::text[])`, names).Scan(&standing); err != nil {
		return 0, fmt.Errorf("looking for retired indexes: %w", err)
	}
	if standing == 0 {
		return 0, nil
	}
	err = withOnlineLock(ctx, pool, 0, lockTimeout, func(conn *pgx.Conn) error {
		if err := takeRuntimeIndexLock(ctx, conn); err != nil {
			return err
		}
		for _, x := range retiredIndexes {
			if x.since > maxVersion {
				continue
			}
			gone, err := dropRetiredIndex(ctx, conn, x)
			if err != nil {
				slog.Warn("retired index not dropped yet", "index", x.name, "error", err)
			}
			if gone {
				dropped++
			}
		}
		return nil
	})
	switch {
	case errors.Is(err, errOnlineBusy): // that runner drops them
		return dropped, nil
	case errors.Is(err, errRuntimeIndexBusy):
		slog.Warn("retired indexes not dropped yet", "error", err)
		return dropped, nil
	}
	return dropped, err
}

func dropRetiredIndex(ctx context.Context, conn *pgx.Conn, x retiredIndex) (gone bool, err error) {
	s, err := readIndexState(ctx, conn, x.name)
	if err != nil || !s.exists {
		return false, err
	}
	if !x.is(s.def) {
		return false, fmt.Errorf("the name is held by something else: %q", s.def)
	}
	if x.after != nil {
		next, err := readIndexState(ctx, conn, x.after.name)
		if err != nil {
			return false, err
		}
		if !next.valid || !x.after.is(next.def) {
			return false, fmt.Errorf("%s, which takes its place, does not stand", x.after.name)
		}
	}
	if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY public.`+x.name); err != nil {
		return false, err
	}
	slog.Info("retired index dropped", "index", x.name)
	return true, nil
}

// SettleIndexes brings the indexes to what this release reads, beside the
// running readers and writers, and reports how many it dropped and built: the
// retired ones the start could not drop, and, unless build is false, those a
// migration before 210 left out at its row threshold (leftOutIndexes),
// CONCURRENTLY and one after the other. Until one of these stands, the
// statements that read it are sent in their form before it, at its cost. What
// does not come about (behind a transaction older than settleLockTimeout, or
// beside a re-embed migration's own build) is left to the next start. A missing
// index is built whoever took it away.
func SettleIndexes(ctx context.Context, pool *pgxpool.Pool, build bool) (changed int, err error) {
	if changed, err = dropRetired(ctx, pool, math.MaxInt, settleLockTimeout); err != nil || !build {
		return changed, err
	}
	built, err := buildLeftOut(ctx, pool)
	return changed + built, err
}

// buildLeftOut is the second half of SettleIndexes.
func buildLeftOut(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	names := make([]string, len(leftOutIndexes))
	for i, x := range leftOutIndexes {
		names[i] = x.name
	}
	// The steady state is this one catalog read.
	var standing int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND i.indisvalid AND c.relname = ANY($1::text[])`, names).Scan(&standing); err != nil {
		return 0, fmt.Errorf("looking for indexes a migration left out: %w", err)
	}
	if standing == len(names) {
		return 0, nil
	}
	built := 0
	err := withOnlineLock(ctx, pool, 0, settleLockTimeout, func(conn *pgx.Conn) error {
		var errs []error
		if err := takeRuntimeIndexLock(ctx, conn); err != nil {
			return err
		}
		for _, x := range leftOutIndexes {
			started := time.Now()
			ok, err := ensureOnlineIndex(ctx, conn, x)
			if ok && x.name == "idx_blocks_guard_keys" {
				_, err = conn.Exec(ctx, guardKeysStatistics)
			}
			if err != nil {
				errs = append(errs, err)
				if ctx.Err() != nil {
					break
				}
				continue
			}
			if ok {
				built++
				slog.Info("index a migration left out built", "index", x.name, "duration", time.Since(started))
			}
		}
		return errors.Join(errs...)
	})
	if errors.Is(err, errOnlineBusy) {
		return 0, nil // that instance builds them
	}
	return built, err
}
