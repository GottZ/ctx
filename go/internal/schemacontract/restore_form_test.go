package schemacontract

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// restoreProbeSchema holds the empty table copies restoreForms builds its
// second deparse on, inside a transaction it always rolls back.
const restoreProbeSchema = "ctx_restore_probe"

// restoreForms is the definition a restore makes of every public index,
// trigger and CHECK constraint the contract declares (issue #666, point 6).
// pg_dump writes pg_get_indexdef, pg_get_triggerdef and pg_get_constraintdef and
// pg_restore parses that text
// again; PostgreSQL deparses some definitions differently the second time.
// The same happens here: each definition is run again, verbatim but on an
// empty copy of its table in restoreProbeSchema, and deparsed once more
// (both deparses on one server, in one session, under one search_path). It
// returns, keyed like the manifest, the hash of the second deparse where it
// differs from the first; an object both deparses agree on is absent. The
// transaction is rolled back: nothing of the probe stays.
func restoreForms(ctx context.Context, pool *pgxpool.Pool) (indexes, triggers, constraints map[string]string, err error) {
	indexes, triggers, constraints = map[string]string{}, map[string]string{}, map[string]string{}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, fixedSettings); err != nil {
		return nil, nil, nil, err
	}
	if _, err := tx.Exec(ctx, `CREATE SCHEMA `+restoreProbeSchema); err != nil {
		return nil, nil, nil, fmt.Errorf("probe schema: %w", err)
	}
	copies := map[string]bool{}
	copyTable := func(table string) (live, probe string, err error) {
		live = pgx.Identifier{"public", table}.Sanitize()
		probe = pgx.Identifier{restoreProbeSchema, table}.Sanitize()
		if !copies[table] {
			if _, err := tx.Exec(ctx, `CREATE TABLE `+probe+` (LIKE `+live+`)`); err != nil {
				return "", "", fmt.Errorf("copy of %s: %w", table, err)
			}
			copies[table] = true
		}
		// The deparse names a relation as quote_ident does; the probe's
		// statement is the live definition with that name swapped.
		var liveName, probeName string
		if err := tx.QueryRow(ctx, `SELECT format('%I.%I', 'public', $1::text), format('%I.%I', $2::text, $1::text)`,
			table, restoreProbeSchema).Scan(&liveName, &probeName); err != nil {
			return "", "", err
		}
		return liveName, probeName, nil
	}
	swap := func(def, from, to string) (string, error) {
		on := " ON " + from + " "
		if strings.Count(def, on) != 1 {
			return "", fmt.Errorf("definition does not name %q once: %s", on, def)
		}
		return strings.Replace(def, on, " ON "+to+" ", 1), nil
	}

	type object struct{ table, name, def string }
	read := func(sql string) ([]object, error) {
		rows, err := tx.Query(ctx, sql)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (object, error) {
			var o object
			err := r.Scan(&o.table, &o.name, &o.def)
			return o, err
		})
	}
	idx, err := read(`SELECT t.relname, c.relname, pg_get_indexdef(c.oid)
		  FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_class t ON t.oid = i.indrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public'
		   AND NOT EXISTS (SELECT 1 FROM pg_depend dep WHERE dep.objid = c.oid AND dep.deptype = 'e')
		 ORDER BY c.relname`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read indexes: %w", err)
	}
	for _, o := range idx {
		live, probe, err := copyTable(o.table)
		if err != nil {
			return nil, nil, nil, err
		}
		stmt, err := swap(o.def, live, probe)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("index %s: %w", o.name, err)
		}
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return nil, nil, nil, fmt.Errorf("index %s again: %w", o.name, err)
		}
		var again string
		if err := tx.QueryRow(ctx, `SELECT pg_get_indexdef(format('%I.%I', $1::text, $2::text)::regclass)`,
			restoreProbeSchema, o.name).Scan(&again); err != nil {
			return nil, nil, nil, fmt.Errorf("index %s deparse: %w", o.name, err)
		}
		if again, err = swap(again, probe, live); err != nil {
			return nil, nil, nil, fmt.Errorf("index %s: %w", o.name, err)
		}
		if normalizeDef(again) != normalizeDef(o.def) {
			indexes[o.name] = sha256Hex(normalizeDef(again))
		}
	}

	trg, err := read(`SELECT c.relname, t.tgname, pg_get_triggerdef(t.oid)
		  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND NOT t.tgisinternal
		 ORDER BY c.relname, t.tgname`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read triggers: %w", err)
	}
	for _, o := range trg {
		live, probe, err := copyTable(o.table)
		if err != nil {
			return nil, nil, nil, err
		}
		stmt, err := swap(o.def, live, probe)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("trigger %s.%s: %w", o.table, o.name, err)
		}
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return nil, nil, nil, fmt.Errorf("trigger %s.%s again: %w", o.table, o.name, err)
		}
		var again string
		if err := tx.QueryRow(ctx, `SELECT pg_get_triggerdef(t.oid) FROM pg_trigger t
			 WHERE t.tgrelid = format('%I.%I', $1::text, $2::text)::regclass AND t.tgname = $3`,
			restoreProbeSchema, o.table, o.name).Scan(&again); err != nil {
			return nil, nil, nil, fmt.Errorf("trigger %s.%s deparse: %w", o.table, o.name, err)
		}
		if again, err = swap(again, probe, live); err != nil {
			return nil, nil, nil, fmt.Errorf("trigger %s.%s: %w", o.table, o.name, err)
		}
		if normalizeDef(again) != normalizeDef(o.def) {
			triggers[o.table+"."+o.name] = sha256Hex(normalizeDef(again))
		}
	}

	// A foreign key holds no expression: it reads the same after a restore.
	chk, err := read(`SELECT c.relname, con.conname, pg_get_constraintdef(con.oid)
		  FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind = 'r' AND con.contype = 'c'
		 ORDER BY c.relname, con.conname`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read constraints: %w", err)
	}
	for _, o := range chk {
		_, probe, err := copyTable(o.table)
		if err != nil {
			return nil, nil, nil, err
		}
		if _, err := tx.Exec(ctx, `ALTER TABLE `+probe+` ADD CONSTRAINT `+pgx.Identifier{o.name}.Sanitize()+` `+o.def); err != nil {
			return nil, nil, nil, fmt.Errorf("constraint %s.%s again: %w", o.table, o.name, err)
		}
		var again string
		if err := tx.QueryRow(ctx, `SELECT pg_get_constraintdef(con.oid) FROM pg_constraint con
			 WHERE con.conrelid = format('%I.%I', $1::text, $2::text)::regclass AND con.conname = $3`,
			restoreProbeSchema, o.table, o.name).Scan(&again); err != nil {
			return nil, nil, nil, fmt.Errorf("constraint %s.%s deparse: %w", o.table, o.name, err)
		}
		if normalizeConstraintDef(again) != normalizeConstraintDef(o.def) {
			constraints[o.table+"."+o.name] = sha256Hex(normalizeConstraintDef(again))
		}
	}
	return indexes, triggers, constraints, nil
}
