package schemacontract

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// introspectEventTriggers reads the event triggers of the database, each with
// the extension that brought it: one is on no table, and it runs in the
// statements of ctx whoever made it.
func introspectEventTriggers(ctx context.Context, q Querier, live *LiveSnapshot) error {
	rows, err := q.Query(ctx, `
SELECT t.evtname, t.evtevent, COALESCE(array_to_string(t.evttags, ', '), ''), t.evtenabled::text,
       t.evtfoid::regprocedure::text,
       COALESCE((SELECT e.extname
                   FROM pg_depend dep JOIN pg_extension e ON e.oid = dep.refobjid
                  WHERE dep.classid = 'pg_event_trigger'::regclass AND dep.objid = t.oid
                    AND dep.refclassid = 'pg_extension'::regclass AND dep.deptype = 'e'), '')
  FROM pg_event_trigger t
 ORDER BY t.evtname`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e EventTrigger
		if err := rows.Scan(&e.Name, &e.Event, &e.Tags, &e.Enabled, &e.Function, &e.Extension); err != nil {
			return err
		}
		live.EventTriggers = append(live.EventTriggers, e)
	}
	return rows.Err()
}

// undeclaredEventTriggers names the event triggers that come with no extension
// ctx expects. One runs in ctx's DDL, and that is not migrations alone: the
// insert that makes a chunk of a hypertable alters a table, and one ON login runs
// in every new session. Such a trigger can refuse all of that, and the catalog
// does not say whether it does. Those people install watch (an audit log, a
// schema-cache reload), so: a note.
func undeclaredEventTriggers(m Manifest, live LiveSnapshot) []Note {
	var notes []Note
	for _, e := range live.EventTriggers {
		if expectedExtension(m, e.Extension) {
			continue
		}
		detail := "runs " + e.Function + " on " + e.Event
		if e.Tags != "" {
			detail += " (" + e.Tags + ")"
		}
		if e.Event == "login" {
			detail += ", in ctx's sessions too"
		} else {
			detail += ", in ctx's statements too"
		}
		switch e.Enabled {
		case "D":
			detail += "; disabled"
		case "R":
			detail += "; only in a session of session_replication_role replica, which ctx's are not"
		}
		if e.Extension != "" {
			detail += "; of extension " + e.Extension
		}
		notes = append(notes, Note{Class: ClassUndeclaredEventTrigger, Object: "event_trigger:" + e.Name, Detail: detail})
	}
	return notes
}

// publicRole is the Role of a Grant to PUBLIC; every other one is quoted as
// PostgreSQL quotes it, so a role of that name reads `"PUBLIC"`.
const publicRole = "PUBLIC"

// introspectGrants reads the rights on the public tables, and on columns of
// them, that somebody other than the table's owner and the role of this session
// holds. No migration grants one.
func introspectGrants(ctx context.Context, q Querier, live *LiveSnapshot) error {
	rows, err := q.Query(ctx, `
WITH acl AS (
    SELECT tab.oid AS tab, a.grantee, a.privilege_type AS privilege, NULL::text AS col, 0 AS attnum
      FROM pg_class tab, aclexplode(tab.relacl) a
     WHERE tab.relnamespace = 'public'::regnamespace AND tab.relkind = 'r'
    UNION ALL
    SELECT tab.oid, a.grantee, a.privilege_type, quote_ident(att.attname), att.attnum
      FROM pg_class tab JOIN pg_attribute att ON att.attrelid = tab.oid AND NOT att.attisdropped, aclexplode(att.attacl) a
     WHERE tab.relnamespace = 'public'::regnamespace AND tab.relkind = 'r'
)
SELECT tab.relname, CASE WHEN acl.grantee = 0 THEN $1 ELSE quote_ident(pg_get_userbyid(acl.grantee)) END,
       acl.privilege || COALESCE(' (' || string_agg(acl.col, ', ' ORDER BY acl.attnum) || ')', '')
  FROM acl JOIN pg_class tab ON tab.oid = acl.tab
 WHERE acl.grantee <> tab.relowner
   AND acl.grantee <> (SELECT r.oid FROM pg_roles r WHERE r.rolname = current_user)
 GROUP BY tab.relname, acl.grantee, acl.privilege, acl.col IS NULL
 ORDER BY 1, 2, 3`, publicRole)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.Table, &g.Role, &g.Privilege); err != nil {
			return err
		}
		live.Grants = append(live.Grants, g)
	}
	return rows.Err()
}

// diffGrants names who else may read or write the tables of ctx, one finding per
// role. A role that is named was named by somebody, for a backup or a dashboard:
// a note. PUBLIC is every role of the database, those to come included, and
// nobody who sets up a reader needs it: a drift, param because a refused start
// takes no right away.
func diffGrants(m Manifest, live LiveSnapshot) ([]Drift, []Note) {
	held := map[string]map[string][]string{} // role, privilege, tables
	for _, g := range live.Grants {
		if _, ok := m.Tables[g.Table]; !ok {
			continue
		}
		if held[g.Role] == nil {
			held[g.Role] = map[string][]string{}
		}
		held[g.Role][g.Privilege] = append(held[g.Role][g.Privilege], g.Table)
	}
	var drifts []Drift
	var notes []Note
	for role, privileges := range held {
		detail := describePrivileges(m, privileges)
		if role == publicRole {
			drifts = append(drifts, Drift{
				Class: ClassUnknownObject, Severity: SeverityParam,
				Object: "grant:" + role, Detail: "every role of the database has " + detail,
			})
			continue
		}
		notes = append(notes, Note{Class: ClassUndeclaredGrant, Object: "grant:" + role, Detail: "the role has " + detail})
	}
	return drifts, notes
}

// describePrivileges is "INSERT, SELECT on a, b; DELETE on a": the privileges
// held on the same tables together.
func describePrivileges(m Manifest, privileges map[string][]string) string {
	byTables := map[string][]string{}
	for _, p := range slices.Sorted(maps.Keys(privileges)) {
		on := describeTables(m, privileges[p])
		byTables[on] = append(byTables[on], p)
	}
	parts := make([]string, 0, len(byTables))
	for on, held := range byTables {
		parts = append(parts, strings.Join(held, ", ")+" on "+on)
	}
	slices.Sort(parts)
	return strings.Join(parts, "; ")
}

// describeTables names the tables, or those of ctx that are not among them where
// that is the shorter list.
func describeTables(m Manifest, tables []string) string {
	if 2*len(tables) <= len(m.Tables) {
		return strings.Join(slices.Sorted(slices.Values(tables)), ", ")
	}
	rest := slices.DeleteFunc(slices.Sorted(maps.Keys(m.Tables)), func(t string) bool { return slices.Contains(tables, t) })
	if len(rest) == 0 {
		return fmt.Sprintf("every table of ctx (%d)", len(m.Tables))
	}
	return fmt.Sprintf("every table of ctx (%d) but %s", len(m.Tables), strings.Join(rest, ", "))
}
