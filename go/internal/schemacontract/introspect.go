package schemacontract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// Querier is the minimal read surface Introspect needs — satisfied by
// *pgxpool.Pool and pgx.Tx alike. Begin opens the transaction or the savepoint
// the definitions are read in (underFixedSettings).
//
// The composition keeps its NAME because ten signatures in this package carry
// it, Introspect's among them; the method signatures live once, in pgxdb.
type Querier interface {
	pgxdb.Querier
	pgxdb.Rower
	Begin(ctx context.Context) (pgx.Tx, error)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

var wsRe = regexp.MustCompile(`\s+`)

// normalizeDef collapses whitespace runs to single spaces and trims, so an
// indexdef/functiondef/triggerdef hash is stable across cosmetic
// pretty-printing differences between Postgres versions.
func normalizeDef(s string) string {
	return strings.TrimSpace(wsRe.ReplaceAllString(s, " "))
}

// Introspect reads the live public-schema catalog into the same canonical
// shape the Manifest uses, so Diff can compare them directly (design/03
// §4.1/§4.3). Catalog-only: no table data is ever read (the sole exception,
// the GUC probe's vector-cast, lives in Check, not here — design/03 §6).
// The read runs under fixedSettings, whatever the session's are.
func Introspect(ctx context.Context, q Querier) (LiveSnapshot, error) {
	var live LiveSnapshot
	err := underFixedSettings(ctx, q, func(q Querier) (err error) {
		live, err = introspect(ctx, q, declaredTables())
		return err
	})
	return live, err
}

// introspect takes these tables for ctx's: what stands on another one is read by
// its name alone. PostgreSQL takes ACCESS SHARE on a table to write the
// definition of its index, default, trigger, rule or CHECK, so the read of
// somebody else's would wait while he rebuilds his table, and fail when it is
// dropped meanwhile.
func introspect(ctx context.Context, q Querier, tables []string) (LiveSnapshot, error) {
	live := LiveSnapshot{
		Extensions: map[string]LiveExtension{},
		Tables:     map[string]TableSpec{},
		Indexes:    map[string]IndexSpec{},
		Functions:  map[string]FuncSpec{},
		Triggers:   map[string]TriggerSpec{},
		Rules:      map[string]RuleSpec{},
	}

	if err := introspectExtensions(ctx, q, &live); err != nil {
		return live, fmt.Errorf("introspect extensions: %w", err)
	}
	if err := introspectTables(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect tables: %w", err)
	}
	if err := introspectIndexes(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect indexes: %w", err)
	}
	if err := introspectConstraints(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect constraints: %w", err)
	}
	if err := introspectReferences(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect references: %w", err)
	}
	if err := introspectFunctions(ctx, q, &live); err != nil {
		return live, fmt.Errorf("introspect functions: %w", err)
	}
	if err := introspectTriggers(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect triggers: %w", err)
	}
	if err := introspectRules(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect rules: %w", err)
	}
	if err := introspectPolicies(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect policies: %w", err)
	}
	if err := introspectEventTriggers(ctx, q, &live); err != nil {
		return live, fmt.Errorf("introspect event triggers: %w", err)
	}
	if err := introspectGrants(ctx, q, &live); err != nil {
		return live, fmt.Errorf("introspect grants: %w", err)
	}
	if err := introspectHypertables(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect hypertables: %w", err)
	}
	if err := introspectBeside(ctx, q, &live, tables); err != nil {
		return live, fmt.Errorf("introspect what stands beside the tables: %w", err)
	}
	if err := introspectPGMajor(ctx, q, &live); err != nil {
		return live, fmt.Errorf("introspect pg_major: %w", err)
	}

	return live, nil
}

// ofExtension is the condition that the relation with that alias (of pg_class)
// belongs to an extension and is no table of ctx ($1), nor
// inherits from one, through however many tables in between and whichever schema
// they lie in: a read of ctx's table returns its rows. PostgreSQL
// makes an index, a rule, a trigger, a policy or a constraint no member of an
// extension, also when the extension's script creates it, so the read of each
// asks for the relation it stands on. On a table of ctx nothing is left out,
// whoever made it, and whatever an extension has made of the table.
func ofExtension(alias string) string {
	return `(` + alias + `.relname <> ALL($1::text[]) AND EXISTS (
       SELECT 1 FROM pg_depend dep
        WHERE dep.classid = 'pg_class'::regclass AND dep.objid = ` + alias + `.oid
          AND dep.refclassid = 'pg_extension'::regclass AND dep.deptype = 'e')
       AND NOT EXISTS (
       WITH RECURSIVE above(oid) AS (
           SELECT h.inhparent FROM pg_inherits h WHERE h.inhrelid = ` + alias + `.oid
           UNION
           SELECT h.inhparent FROM pg_inherits h JOIN above ON h.inhrelid = above.oid)
       SELECT 1 FROM above JOIN pg_class parent ON parent.oid = above.oid
        WHERE parent.relnamespace = 'public'::regnamespace AND parent.relname = ANY($1::text[])))`
}

func declaredTables() []string {
	return slices.Collect(maps.Keys(Embedded().Tables))
}

func introspectExtensions(ctx context.Context, q Querier, live *LiveSnapshot) error {
	rows, err := q.Query(ctx, `SELECT extname, extversion FROM pg_extension`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, version string
		if err := rows.Scan(&name, &version); err != nil {
			return err
		}
		live.Extensions[name] = LiveExtension{Version: version}
	}
	return rows.Err()
}

// introspectTables reads public.relkind='r' tables, their live (non-dropped)
// columns, defaults, GENERATED expressions, and row-security flag; a partitioned
// or a foreign table that is not ctx's by its name alone. Extension-owned
// tables are excluded (design/03 §4.3); a table of ctx that an extension has
// taken in (ALTER EXTENSION ... ADD TABLE) stays and is in TablesOfExtension.
func introspectTables(ctx context.Context, q Querier, live *LiveSnapshot, tables []string) error {
	sqlTables := `
SELECT c.relname, c.relrowsecurity, c.relpersistence = 'u',
       COALESCE((SELECT e.extname
                   FROM pg_depend dep JOIN pg_extension e ON e.oid = dep.refobjid
                  WHERE dep.classid = 'pg_class'::regclass AND dep.objid = c.oid
                    AND dep.refclassid = 'pg_extension'::regclass AND dep.deptype = 'e'), '')
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public' AND (c.relkind = 'r' OR c.relkind IN ('p', 'f') AND c.relname <> ALL($1::text[]))
   AND NOT ` + ofExtension("c") + `
 ORDER BY c.relname`
	rows, err := q.Query(ctx, sqlTables, tables)
	if err != nil {
		return err
	}
	names := []string{}
	rowSec, unlogged := map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var name, extension string
		var rls, isUnlogged bool
		if err := rows.Scan(&name, &rls, &isUnlogged, &extension); err != nil {
			rows.Close()
			return err
		}
		if extension != "" {
			if live.TablesOfExtension == nil {
				live.TablesOfExtension = map[string]string{}
			}
			live.TablesOfExtension[name] = extension
		}
		names = append(names, name)
		rowSec[name], unlogged[name] = rls, isUnlogged
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	// nn_unvalidated: PostgreSQL 18 keeps a not-null constraint in
	// pg_constraint and sets attnotnull for it valid or not (issue #753). An
	// identity column has no expression, and a virtual generated one that of a
	// stored one, so expr says which it is.
	sqlColumns := `
SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod) AS coltype,
       a.attnotnull, a.attgenerated <> '' AS generated,
       CASE WHEN a.attidentity <> '' THEN 'GENERATED ' || CASE a.attidentity WHEN 'a' THEN 'ALWAYS' ELSE 'BY DEFAULT' END || ' AS IDENTITY'
            WHEN c.relname = ANY($1::text[]) THEN pg_get_expr(ad.adbin, ad.adrelid) || CASE a.attgenerated WHEN 'v' THEN ' VIRTUAL' ELSE '' END END AS expr,
       a.attstorage,
       CASE WHEN a.attcollation <> (SELECT y.typcollation FROM pg_type y WHERE y.oid = a.atttypid) THEN a.attcollation::regcollation::text ELSE '' END,
       CASE WHEN a.attstattarget >= 0 THEN a.attstattarget::text ELSE '' END,
       (SELECT con.conname FROM pg_constraint con
         WHERE con.conrelid = c.oid AND con.contype = 'n' AND NOT con.convalidated
           AND con.conkey = ARRAY[a.attnum]
         LIMIT 1) AS nn_unvalidated
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
  LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
 WHERE n.nspname = 'public' AND c.relkind = 'r'
   AND NOT ` + ofExtension("c") + `
 ORDER BY c.relname, a.attnum`
	crows, err := q.Query(ctx, sqlColumns, tables)
	if err != nil {
		return err
	}
	defer crows.Close()

	cols := map[string][]ColumnSpec{}
	for crows.Next() {
		var table, colName, colType, storage, collation, statistics string
		var notNull, generated bool
		var expr, nnUnvalidated *string // a column has one expression: generated by it, or its default
		if err := crows.Scan(&table, &colName, &colType, &notNull, &generated, &expr, &storage, &collation, &statistics, &nnUnvalidated); err != nil {
			return err
		}
		cs := ColumnSpec{Name: colName, Type: colType, NotNull: notNull, Storage: storage, Collation: collation, Statistics: statistics}
		if expr != nil {
			if generated {
				cs.GeneratedExprHash = sha256Hex(normalizeDef(*expr))
			} else {
				// pgcrypto brings functions to public that PostgreSQL has as well.
				// Under a search_path that names pg_catalog behind public a default
				// on PostgreSQL's own is written qualified, and is the same.
				cs.Default = strings.ReplaceAll(*expr, "pg_catalog.", "")
			}
		}
		cols[table] = append(cols[table], cs)
		if nnUnvalidated != nil {
			if live.UnvalidatedNotNull == nil {
				live.UnvalidatedNotNull = map[string]string{}
			}
			live.UnvalidatedNotNull[table+"."+colName] = *nnUnvalidated
		}
	}
	if err := crows.Err(); err != nil {
		return err
	}

	for _, name := range names {
		live.Tables[name] = TableSpec{
			Columns:     cols[name],
			RowSecurity: rowSec[name],
			Unlogged:    unlogged[name],
		}
	}
	return nil
}

// introspectIndexes reads public indexes plus their reloptions. TimescaleDB
// chunk indexes live in _timescaledb_internal and never appear here (schema
// filter alone excludes them — design/03 §2 live re-verification).
//
// It also reads pg_index's validity and readiness (issue #753): an index with
// indisvalid false is in pg_indexes with its full definition and no read uses
// it. For such an index only, `build` reads whether a CREATE INDEX or REINDEX
// may be building it now. Any of these counts:
//
//   - A row of pg_stat_progress_create_index in this database whose
//     index_relid is the index.
//   - A REINDEX CONCURRENTLY whose backend holds or awaits a lock on the
//     index. It builds a copy (<name>_ccnew) and reports the copy from its
//     build phase on; it holds a session lock on the index it replaces through
//     every phase until it ends. Any other lock on the index ties no build to
//     it: a transaction that read or wrote the table holds one on each of its
//     indexes (the planner and every write lock them all). A REINDEX TABLE
//     CONCURRENTLY opens every index of its table in its first transaction,
//     the invalid one it skips included; for that catalog step a leftover
//     reads as being built.
//   - A role without pg_read_all_stats sees the row of another role's build
//     with its pid and database only (index_relid NULL); such a row counts
//     when its backend holds or awaits a lock on the index or its table. A
//     CREATE INDEX CONCURRENTLY holds its table by a session lock across its
//     transactions; TimescaleDB's chunk-by-chunk build
//     (timescaledb.transaction_per_chunk; it refuses CONCURRENTLY on a
//     hypertable) holds the hypertable's index by one and locks the chunks,
//     not the hypertable. pg_locks has no visibility rule.
//   - The last step of a build: it ends its progress row and its session lock,
//     then commits the update of the index's pg_index row that makes it valid.
//     Until that commit is visible the row read here carries the updating
//     transaction as its xmax, and that transaction holds its own transaction
//     id lock: the build, however long its commit takes (a synchronous
//     standby, a stalled fsync).
//
// They are not exact at one edge: the statement reads pg_index with its
// snapshot but the progress rows and the locks when it reaches them, and a
// CREATE INDEX CONCURRENTLY reports its index's OID a moment after the commit
// that makes the index visible. Check therefore reads the indexes again
// before an index counts as the leftover of an aborted build
// (secondIndexRead).
func introspectIndexes(ctx context.Context, q Querier, live *LiveSnapshot, tables []string) error {
	specs, defs, invalid, err := readIndexes(ctx, q, tables)
	if err != nil {
		return err
	}
	live.Indexes, live.IndexDefs, live.InvalidIndexes = specs, defs, invalid
	return nil
}

// secondIndexRead reads the indexes again, after recheckInvalidIndexWait,
// when the first read found the leftover of an aborted build: an index of
// the manifest, of its declared definition, invalid, and no build of it
// seen. Only such an index turns on that read (a breaking drift); the drift
// of an index of another definition or of no manifest, a _ccnew for one, is
// the same whatever the next read says. Each read replaces the one before
// for every index: it is the later state, a build seen first may have ended
// and an index may have been replaced in the pause.
//
// A candidate counts as a leftover only when two reads a pause apart saw it,
// the same index by its OID, as one (issue #761). One that a read sees first,
// a replacement the operator's runbook started in the pause (dropped and
// built again by CREATE INDEX CONCURRENTLY, met in the moment before its
// progress row names it) or a build seen before that ended at the read, is
// read once more after another pause. At most maxIndexReads reads: the last
// one counts as it reads, so an index replaced in every pause is reported as
// what each read found, the leftover of an aborted build.
func secondIndexRead(ctx context.Context, q Querier, m Manifest, live *LiveSnapshot) error {
	seen := leftovers(m, *live)
	for read := 1; len(seen) > 0 && read < maxIndexReads; read++ {
		if err := recheckInvalidIndexWait(ctx); err != nil {
			return err
		}
		// Each read in a transaction of its own: none stays open over the pause.
		if err := underFixedSettings(ctx, q, func(q Querier) error { return introspectIndexes(ctx, q, live, declaredTables()) }); err != nil {
			return err
		}
		now := leftovers(m, *live)
		confirmed := true
		for name, oid := range now {
			if prev, ok := seen[name]; !ok || prev != oid {
				confirmed = false
				break
			}
		}
		if confirmed {
			return nil
		}
		seen = now
	}
	return nil
}

// maxIndexReads bounds the reads of the indexes in one check: the first, the
// second that confirms a leftover, and the reads that confirm a candidate a
// read saw first.
const maxIndexReads = 4

// recheckInvalidIndexWait is the pause before the next read: it covers the
// moment between the commit that makes a CREATE INDEX CONCURRENTLY's index
// visible and the progress row that names it, and the skew of one statement
// between its snapshot and its reads of the progress rows and locks. It runs
// only while a candidate stands. A variable for the tests that change the
// indexes in the pause.
var recheckInvalidIndexWait = func(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
		return nil
	}
}

// leftovers returns the invalid indexes of live that Diff would call the
// leftover of an aborted build, by name, with their OIDs.
func leftovers(m Manifest, live LiveSnapshot) map[string]uint32 {
	var out map[string]uint32
	for name, inv := range live.InvalidIndexes {
		spec, declared := m.Indexes[name]
		if declared && !inv.Building && describeIndexDiff(spec, live.Indexes[name]) == "" {
			if out == nil {
				out = map[string]uint32{}
			}
			out[name] = inv.OID
		}
	}
	return out
}

// readIndexes is one read of the public indexes: every index's spec and
// normalized definition, and what the catalog says about the ones with
// indisvalid false. The definition of an index on somebody else's table is read
// when its name is one of the manifest's (introspect).
func readIndexes(ctx context.Context, q Querier, tables []string) (map[string]IndexSpec, map[string]string, map[string]InvalidIndex, error) {
	sqlIdx := `
SELECT c.relname, c.oid, CASE WHEN tab.relname = ANY($1::text[]) OR c.relname = ANY($2::text[]) THEN pgi.indexdef ELSE 'an index on ' || i.indrelid::regclass END, c.reloptions,
       (SELECT array_agg(a.attnum || '=' || a.attstattarget) FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attstattarget >= 0) AS statistics, i.indisvalid, i.indisready,
       quote_ident(pgi.schemaname) || '.' || quote_ident(pgi.tablename) AS tbl, pgi.tablename,
       CASE WHEN NOT i.indisvalid THEN COALESCE((
           SELECT COALESCE(p.command || ', phase ' || p.phase, '')
             FROM pg_stat_progress_create_index p
            WHERE p.datid = (SELECT d.oid FROM pg_database d WHERE d.datname = current_database())
              AND (p.index_relid = i.indexrelid
                   OR EXISTS (
                       SELECT 1 FROM pg_locks l
                        WHERE l.pid = p.pid AND l.locktype = 'relation' AND l.database = p.datid
                          AND ((l.relation = i.indexrelid AND (p.index_relid IS NULL OR p.command = 'REINDEX CONCURRENTLY'))
                               OR (l.relation = i.indrelid AND p.index_relid IS NULL))))
            ORDER BY p.index_relid IS NULL
            LIMIT 1), (
           SELECT 'transaction ' || l.transactionid::text || ' has updated its pg_index row and not committed yet, as the last step of a build does'
             FROM pg_locks l
            WHERE l.locktype = 'transactionid' AND l.transactionid = i.xmax AND l.mode = 'ExclusiveLock' AND l.granted
            LIMIT 1))
       END AS build
  FROM pg_indexes pgi
  JOIN pg_namespace n ON n.nspname = pgi.schemaname
  JOIN pg_class c ON c.relname = pgi.indexname AND c.relnamespace = n.oid
  JOIN pg_index i ON i.indexrelid = c.oid
  JOIN pg_class tab ON tab.oid = i.indrelid
 WHERE pgi.schemaname = 'public'
   AND NOT ` + ofExtension("tab") + `
 ORDER BY c.relname`
	rows, err := q.Query(ctx, sqlIdx, tables, slices.Collect(maps.Keys(Embedded().Indexes)))
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	specs, defs := map[string]IndexSpec{}, map[string]string{}
	var invalid map[string]InvalidIndex
	for rows.Next() {
		var name, def, table, relname string
		var oid uint32
		var relopts, statistics []string
		var valid, ready bool
		var build *string
		if err := rows.Scan(&name, &oid, &def, &relopts, &statistics, &valid, &ready, &table, &relname, &build); err != nil {
			return nil, nil, nil, err
		}
		defs[name] = withoutOperatorParams(name, normalizeDef(def))
		specs[name] = IndexSpec{
			DefHash:    sha256Hex(defs[name]),
			Def:        normalizeDef(def),
			RelOptions: parseRelOptions(name, relopts),
			Statistics: parseRelOptions("", statistics),
		}
		if valid {
			continue
		}
		if invalid == nil {
			invalid = map[string]InvalidIndex{}
		}
		inv := InvalidIndex{OID: oid, Table: table, TableName: relname, Def: def, Ready: ready, Building: build != nil}
		if build != nil {
			inv.Build = *build
		}
		invalid[name] = inv
	}
	return specs, defs, invalid, rows.Err()
}

// operatorParams are, per index, the storage parameters the contract does not
// compare: a migration sets a value, and the operator may set another for his
// store, or none. Only one belongs here that decides what the index costs and
// never what a statement on it answers, and whose index no part of ctx knows by
// its whole definition: the guard reads idx_blocks_guard_keys only while
// pg_get_indexdef is what migration 208 built, parameters included
// (internal/guard/secondsource.go).
var operatorParams = map[string][]string{
	"idx_context_ts_de": {"gin_pending_list_limit"}, // migration 215
	"idx_context_ts_en": {"gin_pending_list_limit"},
}

// withoutOperatorParams is the definition of an index as pg_get_indexdef shows
// it, less the operatorParams of its WITH clause, and less the clause when
// nothing else is in it.
func withoutOperatorParams(index, def string) string {
	return storageParamsRe.ReplaceAllStringFunc(def, func(clause string) string {
		params := strings.Split(strings.TrimSuffix(strings.TrimPrefix(clause, " WITH ("), ")"), ", ")
		params = slices.DeleteFunc(params, func(p string) bool {
			name, _, _ := strings.Cut(p, "=")
			return slices.Contains(operatorParams[index], name)
		})
		if len(params) == 0 {
			return ""
		}
		return " WITH (" + strings.Join(params, ", ") + ")"
	})
}

func parseRelOptions(index string, opts []string) map[string]string {
	m := make(map[string]string, len(opts))
	for _, o := range opts {
		parts := strings.SplitN(o, "=", 2)
		if len(parts) != 2 || slices.Contains(operatorParams[index], parts[0]) {
			continue
		}
		m[parts[0]] = parts[1]
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// introspectFunctions excludes extension-member functions (pg_depend
// deptype='e') so pgcrypto/vector/pg_trgm helper functions never masquerade
// as ctx-owned contract functions (design/03 §4.3). pg_get_functiondef refuses
// an aggregate and takes every other kind of routine (function, procedure,
// window function), so aggregates are read by name alone, as policies are.
func introspectFunctions(ctx context.Context, q Querier, live *LiveSnapshot) error {
	const sqlFn = `
SELECT p.proname, pg_get_function_identity_arguments(p.oid) AS args, p.prokind = 'a' AS aggregate,
       CASE WHEN p.prokind = 'a' THEN '' ELSE pg_get_functiondef(p.oid) END AS def
  FROM pg_proc p
  JOIN pg_namespace n ON n.oid = p.pronamespace
 WHERE n.nspname = 'public'
   AND NOT EXISTS (
       SELECT 1 FROM pg_depend dep
        WHERE dep.classid = 'pg_proc'::regclass AND dep.objid = p.oid
          AND dep.refclassid = 'pg_extension'::regclass AND dep.deptype = 'e'
   )
 ORDER BY p.proname, args`
	rows, err := q.Query(ctx, sqlFn)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, args, def string
		var aggregate bool
		if err := rows.Scan(&name, &args, &aggregate, &def); err != nil {
			return err
		}
		key := fmt.Sprintf("%s(%s)", name, args)
		if aggregate {
			live.Aggregates = append(live.Aggregates, key)
			continue
		}
		live.Functions[key] = FuncSpec{SrcHash: sha256Hex(normalizeDef(def))}
	}
	return rows.Err()
}

// introspectTriggers also reads pg_trigger.tgenabled, which
// pg_get_triggerdef does not carry (issue #753): O fires in a session of
// session_replication_role origin (every session of ctx), A in every session,
// R only in replica sessions, D never.
func introspectTriggers(ctx context.Context, q Querier, live *LiveSnapshot, tables []string) error {
	sqlTrig := `
SELECT c.relname, t.tgname, CASE WHEN c.relname = ANY($1::text[]) THEN pg_get_triggerdef(t.oid) ELSE '' END AS def, t.tgenabled::text
  FROM pg_trigger t
  JOIN pg_class c ON c.oid = t.tgrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public' AND NOT t.tgisinternal
   AND NOT ` + ofExtension("c") + `
 ORDER BY c.relname, t.tgname`
	rows, err := q.Query(ctx, sqlTrig, tables)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var table, name, def, enabled string
		if err := rows.Scan(&table, &name, &def, &enabled); err != nil {
			return err
		}
		key := table + "." + name
		live.Triggers[key] = TriggerSpec{DefHash: sha256Hex(normalizeDef(def))}
		if enabled != "O" && enabled != "A" {
			if live.InactiveTriggers == nil {
				live.InactiveTriggers = map[string]string{}
			}
			live.InactiveTriggers[key] = enabled
		}
	}
	return rows.Err()
}

// introspectRules reads pg_rules, which already excludes the implicit
// `_RETURN` view rules (design/03 §4.3).
func introspectRules(ctx context.Context, q Querier, live *LiveSnapshot, tables []string) error {
	sqlRules := `
SELECT r.tablename, r.rulename, CASE WHEN c.relname = ANY($1::text[]) THEN r.definition ELSE '' END
  FROM pg_rules r
  JOIN pg_namespace n ON n.nspname = r.schemaname
  JOIN pg_class c ON c.relname = r.tablename AND c.relnamespace = n.oid
 WHERE r.schemaname = 'public'
   AND NOT ` + ofExtension("c") + `
 ORDER BY r.tablename, r.rulename`
	rows, err := q.Query(ctx, sqlRules, tables)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var table, name, def string
		if err := rows.Scan(&table, &name, &def); err != nil {
			return err
		}
		key := table + "." + name
		live.Rules[key] = RuleSpec{DefHash: sha256Hex(normalizeDef(def))}
	}
	return rows.Err()
}

// introspectPolicies reads pg_policy on public tables. The Manifest never
// declares policies (design/03 §4.3: expected empty) — every row found here
// becomes an unconditional unknown_active_object drift in Diff.
func introspectPolicies(ctx context.Context, q Querier, live *LiveSnapshot, tables []string) error {
	sqlPol := `
SELECT c.relname, pol.polname
  FROM pg_policy pol
  JOIN pg_class c ON c.oid = pol.polrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public'
   AND NOT ` + ofExtension("c") + `
 ORDER BY c.relname, pol.polname`
	rows, err := q.Query(ctx, sqlPol, tables)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var table, name string
		if err := rows.Scan(&table, &name); err != nil {
			return err
		}
		live.Policies = append(live.Policies, table+"."+name)
	}
	return rows.Err()
}

func introspectHypertables(ctx context.Context, q Querier, live *LiveSnapshot, tables []string) error {
	// public only, as every other read: a hypertable of the same name in
	// another schema is not the public table.
	sqlHt := `
SELECT h.hypertable_name
  FROM timescaledb_information.hypertables h
  JOIN pg_namespace n ON n.nspname = h.hypertable_schema
  JOIN pg_class c ON c.relname = h.hypertable_name AND c.relnamespace = n.oid
 WHERE h.hypertable_schema = 'public'
   AND NOT ` + ofExtension("c") + `
 ORDER BY h.hypertable_name`
	rows, err := q.Query(ctx, sqlHt, tables)
	if err != nil {
		return err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sort.Strings(names)
	live.Hypertables = names
	return nil
}

func introspectPGMajor(ctx context.Context, q Querier, live *LiveSnapshot) error {
	var versionNum string
	if err := q.QueryRow(ctx, `SHOW server_version_num`).Scan(&versionNum); err != nil {
		return err
	}
	n, err := strconv.Atoi(versionNum)
	if err != nil {
		return fmt.Errorf("parsing server_version_num %q: %w", versionNum, err)
	}
	live.PGMajor = n / 10000
	return nil
}
