package schemacontract

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// introspectBeside reads what no definition of a table shows and what makes its
// statements do something else: foreign keys that are not enforced, tables whose
// rows a read returns too, and publications under which PostgreSQL refuses a
// write. Names and states alone, so it waits for no table.
func introspectBeside(ctx context.Context, q Querier, live *LiveSnapshot, tables []string) error {
	// Only a superuser switches these triggers, which PostgreSQL makes for a key on
	// both of its tables: ALTER TABLE ... DISABLE TRIGGER ALL, for one, as a
	// pg_restore --disable-triggers sends it before the rows. Those of the keys ctx
	// declares: without another one it is correct.
	keys := slices.Collect(maps.Keys(Embedded().Constraints))
	rows, err := q.Query(ctx, `
SELECT tab.relname::text, array_agg(DISTINCT has.relname || '.' || con.conname), array_agg(quote_ident(t.tgname) ORDER BY t.tgname)
  FROM pg_trigger t
  JOIN pg_class tab ON tab.oid = t.tgrelid
  JOIN pg_constraint con ON con.oid = t.tgconstraint AND con.contype = 'f'
  JOIN pg_class has ON has.oid = con.conrelid
 WHERE t.tgisinternal AND t.tgenabled NOT IN ('O', 'A')
   AND tab.relnamespace = 'public'::regnamespace AND tab.relname = ANY($1::text[])
   AND has.relnamespace = 'public'::regnamespace AND has.relname || '.' || con.conname = ANY($2::text[])
 GROUP BY tab.relname ORDER BY tab.relname`, tables, keys)
	if err != nil {
		return err
	}
	if live.ForeignKeysOff, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ForeignKeysOff]); err != nil {
		return fmt.Errorf("the triggers of the foreign keys: %w", err)
	}

	// What inherits from a hypertable are its chunks: TimescaleDB takes nothing
	// else. In public an heir is an unknown table as any other.
	plain := slices.DeleteFunc(slices.Clone(tables), func(t string) bool { return slices.Contains(live.Hypertables, t) })
	rows, err = q.Query(ctx, `
WITH RECURSIVE below(oid, parent) AS (
    SELECT h.inhrelid, h.inhparent FROM pg_inherits h JOIN pg_class p ON p.oid = h.inhparent
     WHERE p.relnamespace = 'public'::regnamespace AND p.relname = ANY($1::text[])
    UNION
    SELECT h.inhrelid, h.inhparent FROM pg_inherits h JOIN below ON below.oid = h.inhparent)
SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname), quote_ident(pn.nspname) || '.' || quote_ident(p.relname),
       p.relnamespace = 'public'::regnamespace AND p.relname = ANY($1::text[])
  FROM below
  JOIN pg_class c ON c.oid = below.oid JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_class p ON p.oid = below.parent JOIN pg_namespace pn ON pn.oid = p.relnamespace
 WHERE n.nspname <> 'public'
 ORDER BY 1, 2`, plain)
	if err != nil {
		return err
	}
	if live.Heirs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Heir]); err != nil {
		return fmt.Errorf("the tables that inherit: %w", err)
	}

	// Not pg_publication_tables, which opens every published table. The last two
	// conditions are PostgreSQL's own: the index that was the identity is gone, and
	// a generated column, where the whole old row is the identity and a column that
	// is not published cannot be a part of it.
	rows, err = q.Query(ctx, `
SELECT p.pubname::text, array_agg(c.relname::text ORDER BY c.relname)
  FROM pg_publication p
  JOIN pg_class c ON c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' AND c.relpersistence = 'p' AND c.relname = ANY($1::text[])
 WHERE (p.pubupdate OR p.pubdelete)
   AND (p.puballtables
        OR EXISTS (SELECT 1 FROM pg_publication_rel r WHERE r.prpubid = p.oid AND r.prrelid = c.oid)
        OR EXISTS (SELECT 1 FROM pg_publication_namespace s WHERE s.pnpubid = p.oid AND s.pnnspid = c.relnamespace))
   AND (c.relreplident = 'n'
        OR c.relreplident = 'd' AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary)
        OR c.relreplident = 'i' AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisreplident)
        OR c.relreplident = 'f' AND EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND NOT a.attisdropped
               AND (a.attgenerated = 'v' OR a.attgenerated = 's' AND p.pubgencols <> 's')))
 GROUP BY p.pubname ORDER BY p.pubname`, tables)
	if err != nil {
		return err
	}
	if live.Publications, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Publication]); err != nil {
		return fmt.Errorf("the publications: %w", err)
	}
	return nil
}

// diffBeside: param, all of it, as the constraint is that refuses a write of ctx
// or that is gone. ctx starts and works, and a refused start would end none of it.
func diffBeside(live LiveSnapshot) []Drift {
	var drifts []Drift
	for _, off := range live.ForeignKeysOff {
		enable := make([]string, len(off.Triggers))
		for i, t := range off.Triggers {
			enable[i] = "ENABLE TRIGGER " + t
		}
		drifts = append(drifts, Drift{
			Class: ClassInactiveObject, Severity: SeverityParam, Object: "table:" + off.Table,
			Detail: fmt.Sprintf("the triggers of foreign keys are off on this table (an ALTER TABLE ... DISABLE TRIGGER ALL, or a pg_restore --disable-triggers that stopped), "+
				"so nothing enforces %s: what they refuse gets in, what they take along on a delete stays, and the rows of meanwhile are not proven afterwards. "+
				"As a superuser: %s%s", strings.Join(off.Constraints, ", "),
				briefly("ALTER TABLE public."+quoteIdent(off.Table)+" "+strings.Join(enable, ", ")+";"), briefNote),
		})
	}
	for _, h := range live.Heirs {
		// One that inherits through another is out of ctx's reads once that one is,
		// and what is between the two is their owner's.
		detail := "a table of another schema that inherits from " + h.Parent + ", so every read of ctx there returns its rows too. " +
			briefly("ALTER TABLE "+h.Name+" NO INHERIT "+h.Parent+";") + briefNote
		if !h.Direct {
			detail = "a table of another schema that inherits from " + h.Parent + ", which inherits from a table of ctx: every read of ctx there returns its rows too, until " + h.Parent + " no longer does"
		}
		drifts = append(drifts, Drift{Class: ClassUnknownObject, Severity: SeverityParam, Object: "table:" + h.Name, Detail: detail})
	}
	for _, p := range live.Publications {
		drifts = append(drifts, Drift{
			Class: ClassUnknownObject, Severity: SeverityParam, Object: "publication:" + p.Name,
			Detail: fmt.Sprintf("it publishes updates or deletes of %s, which have no replica identity (no primary key, for most), and PostgreSQL refuses those on such a table, "+
				"ctx's as well. Publish the tables you want by their names and leave these out, or give each of them REPLICA IDENTITY FULL "+
				"(its old rows go to the WAL whole then, and one with a generated column needs publish_generated_columns = stored besides)", strings.Join(p.Tables, ", ")),
		})
	}
	return drifts
}
