package schemacontract

import (
	"context"
	"slices"
	"strings"
)

// introspectConstraints reads the CHECK and foreign-key constraints of these
// public tables. The other kinds are read as what they are made of: a primary
// key, a unique and an exclusion constraint as their index, a constraint trigger
// as its trigger, a not-null constraint as its column.
//
// Whether a constraint is VALID is no part of its definition: migration 144
// leaves its CHECK NOT VALID, and an operator may validate it (NotValid).
//
// Only the tables asked for, ctx's in a check: pg_get_constraintdef takes ACCESS
// SHARE on the table of a CHECK, so the read of a table that is not ctx's would
// wait while somebody rebuilds that one, and fail when it is dropped meanwhile.
func introspectConstraints(ctx context.Context, q Querier, live *LiveSnapshot, tables []string) error {
	const sqlCon = `
SELECT tab.relname, con.conname, COALESCE(pg_get_constraintdef(con.oid), ''), NOT con.convalidated AND con.conenforced
  FROM pg_constraint con
  JOIN pg_class tab ON tab.oid = con.conrelid
 WHERE tab.relnamespace = 'public'::regnamespace AND tab.relkind = 'r' AND con.contype IN ('c', 'f')
   AND tab.relname = ANY($1::text[])
 ORDER BY tab.relname, con.conname`
	rows, err := q.Query(ctx, sqlCon, tables)
	if err != nil {
		return err
	}
	defer rows.Close()
	live.Constraints, live.ConstraintDefs = map[string]ConstraintSpec{}, map[string]string{}
	for rows.Next() {
		var table, name, def string
		var notValid bool
		if err := rows.Scan(&table, &name, &def, &notValid); err != nil {
			return err
		}
		if def == "" {
			continue // dropped since the statement began
		}
		key := table + "." + name
		live.ConstraintDefs[key] = normalizeConstraintDef(def)
		live.Constraints[key] = ConstraintSpec{DefHash: sha256Hex(live.ConstraintDefs[key]), NotValid: notValid}
	}
	return rows.Err()
}

func normalizeConstraintDef(def string) string {
	return strings.TrimSuffix(normalizeDef(def), " NOT VALID")
}

// introspectReferences reads every foreign key onto a table of ctx, whichever
// schema holds the table that has it and whether or not an extension made that:
// PostgreSQL enforces the key by triggers on the table it refers to. The key a
// chunk of a hypertable or a partition repeats from its parent is left out.
func introspectReferences(ctx context.Context, q Querier, live *LiveSnapshot) error {
	const sqlRef = `
SELECT CASE WHEN n.nspname = 'public' THEN '' ELSE n.nspname || '.' END || tab.relname, con.conname,
       ref.relname, COALESCE(pg_get_constraintdef(con.oid), '')
  FROM pg_constraint con
  JOIN pg_class tab ON tab.oid = con.conrelid
  JOIN pg_namespace n ON n.oid = tab.relnamespace
  JOIN pg_class ref ON ref.oid = con.confrelid
 WHERE con.contype = 'f' AND ref.relnamespace = 'public'::regnamespace AND ref.relname = ANY($1::text[])
   AND NOT EXISTS (
       SELECT 1 FROM pg_inherits h
         JOIN pg_constraint p ON p.conrelid = h.inhparent AND p.contype = 'f' AND p.confrelid = con.confrelid
        WHERE h.inhrelid = con.conrelid AND pg_get_constraintdef(p.oid) = pg_get_constraintdef(con.oid)
   )
 ORDER BY 1, 2`
	rows, err := q.Query(ctx, sqlRef, declaredTables())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r Reference
		if err := rows.Scan(&r.Table, &r.Name, &r.To, &r.Def); err != nil {
			return err
		}
		live.References = append(live.References, r)
	}
	live.References = slices.DeleteFunc(live.References, func(r Reference) bool { return r.Def == "" }) // dropped since the statement began
	return rows.Err()
}

// leftToOperator are the constraints of an earlier release that a migration
// drops, or leaves to the operator above its threshold, by key and definition.
// ctx is correct with and without them, so one that stands is a note.
var leftToOperator = map[string]string{
	"context_pending_writes.context_pending_writes_api_key_id_fkey":   "FOREIGN KEY (api_key_id) REFERENCES context_api_keys(id) ON DELETE CASCADE",
	"context_pending_writes.context_pending_writes_principal_id_fkey": "FOREIGN KEY (principal_id) REFERENCES context_principals(id)",
}

// diffConstraints compares the constraints of the declared tables. All of it is
// param. An undeclared one refuses writes, as an undeclared unique index does,
// and ctx answers such a write with the constraint's name; a declared one that
// is gone lets rows in that ctx does not write itself. Neither keeps ctx from
// starting, nor would a refused start help.
func diffConstraints(m Manifest, live LiveSnapshot) ([]Drift, []Note) {
	var drifts []Drift
	var notes []Note
	for key, spec := range m.Constraints {
		liveC, ok := live.Constraints[key]
		table, _, _ := strings.Cut(key, ".")
		if _, there := live.Tables[table]; !there {
			continue // named as the missing table
		}
		if !ok {
			drifts = append(drifts, Drift{
				Class: ClassMissingObject, Severity: SeverityParam,
				Object: "constraint:" + key, Detail: "constraint missing",
			})
		} else if !spec.definedAs(liveC.DefHash) {
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam,
				Object: "constraint:" + key, Detail: "constraint definition differs, live: " + live.ConstraintDefs[key],
			})
		} else if liveC.NotValid && !spec.NotValid {
			_, name, _ := strings.Cut(key, ".")
			drifts = append(drifts, unvalidatedDrift("constraint:"+key, table, name, "the constraint is NOT VALID"))
		}
	}
	for key := range live.Constraints {
		if _, ok := m.Constraints[key]; ok {
			continue
		}
		def := live.ConstraintDefs[key]
		if def != "" && leftToOperator[key] == def {
			notes = append(notes, Note{
				Class: ClassUndeclaredConstraint, Object: "constraint:" + key,
				Detail: "migration 194 left this key to the operator (docs/operations.md, \"Migration 194\"); ctx is correct with and without it: " + def,
			})
			continue
		}
		drifts = append(drifts, Drift{
			Class: ClassUnknownObject, Severity: SeverityParam,
			Object: "constraint:" + key, Detail: "unknown constraint not in manifest: " + def,
		})
	}
	for _, r := range live.References {
		_, own := m.Tables[r.Table]
		if _, ofCtx := m.Tables[r.To]; own || !ofCtx {
			continue
		}
		notes = append(notes, Note{
			Class: ClassUndeclaredConstraint, Object: "constraint:" + r.Table + "." + r.Name,
			Detail: "a table that is not ctx's refers to " + r.To + "; unless it is ON DELETE CASCADE or SET NULL, it refuses to let ctx delete a row it refers to: " + r.Def,
		})
	}
	return drifts, notes
}
