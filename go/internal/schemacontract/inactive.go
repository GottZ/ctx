package schemacontract

import (
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/migrations"
)

// The findings of ClassInactiveObject (issue #753): an object of the
// declared definition that PostgreSQL holds and does not apply. Each detail
// says what the object does not do and what ends the state.

// invalidIndexDrift classifies an index of its declared definition with
// indisvalid false. No read uses it, so for every reader it is missing, and
// with indisready every write still pays for it: breaking, as a missing
// index is. While a build of it runs (CREATE INDEX CONCURRENTLY is
// indisvalid false from its first phase to its last) it is param: a boot in
// mode enforce during the runbook's build of a large table starts, and the
// re-check after the build reports ok.
func invalidIndexDrift(name string, spec IndexSpec, inv InvalidIndex, hypertable bool) Drift {
	d := Drift{Class: ClassInactiveObject, Object: "index:" + name}
	switch {
	case inv.Building && inv.Build != "":
		d.Severity = SeverityParam
		d.Detail = fmt.Sprintf("INVALID, being built (%s): no read uses it until the build ends; nothing to do but let it finish", inv.Build)
	case inv.Building:
		d.Severity = SeverityParam
		d.Detail = fmt.Sprintf("INVALID, being built as far as this role can tell: a CREATE INDEX or REINDEX of another role holds or awaits "+
			"a lock on the index or on %s, and this role cannot read its target (it lacks pg_read_all_stats). "+
			"No read uses the index until the build ends. If no build of it runs, it is the leftover of an aborted one. %s",
			inv.Table, rebuildAdvice(name, spec, inv, hypertable))
	default:
		d.Severity = SeverityBreaking
		aborted := "CREATE INDEX CONCURRENTLY (or DROP INDEX CONCURRENTLY)"
		if hypertable {
			aborted = "build chunk by chunk (timescaledb.transaction_per_chunk)"
		}
		d.Detail = fmt.Sprintf("%s: present with the declared definition, but no read uses it and no CREATE INDEX is building it, "+
			"the leftover of an aborted %s. %s", invalidState(inv), aborted, rebuildAdvice(name, spec, inv, hypertable))
	}
	return d
}

// invalidState names the two flags of an invalid index and what they cost.
func invalidState(inv InvalidIndex) string {
	if inv.Ready {
		return "INVALID (indisvalid=false, indisready=true: every write maintains it)"
	}
	return "INVALID (indisvalid=false, indisready=false)"
}

// rebuildAdvice is the drop and the build of an invalid index, from its own
// definition, with what spec says a migration sets on it, and the migration whose
// header carries its runbook.
func rebuildAdvice(name string, spec IndexSpec, inv InvalidIndex, hypertable bool) string {
	qname := "public." + quoteIdent(name)
	drop, build, chunks := "DROP INDEX CONCURRENTLY "+qname+";", concurrentBuild(inv.Def)+";", ""
	if hypertable {
		drop, build = briefly("DROP INDEX "+qname+";"), chunkwiseBuild(inv.Def)
		chunks = " " + hypertableBuild
	}
	s := uniqueBuild(build) + "Drop it and build it again: " + drop + " " + build + setStatistics(quoteIdent(name), spec.Statistics, nil)
	if file := migrationBuilding(name); file != "" {
		s += " The migration that builds it: " + file + " (runbook in its header)."
	}
	return s + chunks
}

// uniqueBuild says, before the statements, what a build of a unique index
// CONCURRENTLY costs the writers beside it (store's note at leftOutIndexes); ""
// for any other build.
func uniqueBuild(stmt string) string {
	if !strings.HasPrefix(stmt, "CREATE UNIQUE INDEX CONCURRENTLY ") {
		return ""
	}
	return "Until a unique index of these columns is valid, an ON CONFLICT on them fails with 42P10. Where another one still serves, PostgreSQL enforces the new one before ON CONFLICT knows it: " +
		"of two first writes of one key at the same moment one fails with 23505 and has to be sent again. " +
		"Without the word CONCURRENTLY in the build none does, and every writer of the table waits for it. "
}

// briefLock bounds the wait of a statement that needs a table to itself for a
// moment, or without its writers: whoever comes to the table meanwhile queues
// behind that wait, so it gives up instead. The value is an example the operator
// may change.
const briefLock = "SET LOCAL lock_timeout = '" + briefTimeout + "';"

const briefTimeout = "200ms"

// briefly is stmt under briefLock, to be pasted, and briefNote what is said behind
// it.
func briefly(stmt string) string { return "DO $$ BEGIN " + briefLock + " " + stmt + " END $$;" }

const briefNote = " (Behind a transaction that is still at the table this ends at the lock_timeout, an example, with nothing changed: run it again.)"

// hypertableBuild says why the build of an index on a hypertable reads as it
// does. A build that gives up leaves nothing or an INVALID index, by where it was,
// and each is a finding with its statements.
const hypertableBuild = "On a hypertable TimescaleDB refuses CONCURRENTLY; this build takes one chunk at a time and keeps the writers of that one out. " +
	"What would wait for a transaction longer than the lock_timeout, an example, gives up: go on then with what `ctx contract` says. (RESET gives your session its default back.)"

// chunkwiseBuild turns pg_get_indexdef's statement into those that build the
// index of a hypertable chunk by chunk (hypertableBuild). The wait for a writer,
// whichever chunk he is at, would hold up everybody who writes behind it, and a
// build of several transactions runs in no DO. TimescaleDB takes this form for no
// unique index, of which ctx has none there but the primary keys.
func chunkwiseBuild(def string) string {
	const chunkwise = "timescaledb.transaction_per_chunk"
	if params := storageParamsRe.FindString(def); params != "" {
		def = strings.Replace(def, params, strings.TrimSuffix(params, ")")+", "+chunkwise+")", 1)
	} else if on, where, partial := strings.Cut(def, " WHERE "); partial {
		def = on + " WITH (" + chunkwise + ") WHERE " + where
	} else {
		def += " WITH (" + chunkwise + ")"
	}
	return bounded(def)
}

// bounded is briefly for a statement that runs in no transaction of another's.
func bounded(stmt string) string {
	return "SET lock_timeout = '" + briefTimeout + "'; " + stmt + "; RESET lock_timeout;"
}

// concurrentBuild turns pg_get_indexdef's statement into its CONCURRENTLY
// form.
func concurrentBuild(def string) string {
	for _, head := range []string{"CREATE UNIQUE INDEX ", "CREATE INDEX "} {
		if rest, ok := strings.CutPrefix(def, head); ok {
			return head + "CONCURRENTLY " + rest
		}
	}
	return def
}

var plainIdent = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// quoteIdent leaves a lower-case identifier as it is and quotes any other.
func quoteIdent(name string) string {
	if plainIdent.MatchString(name) {
		return name
	}
	return pgx.Identifier{name}.Sanitize()
}

// migrationBuilding names the embedded migration file of the highest version
// with a CREATE INDEX of name in its text, statement or runbook comment: the
// file that built the index as it is declared (a rebuild, as 115 is of
// idx_embedding_hnsw, comes later than the first build). "" for an index no
// file builds by name (a primary key, a unique constraint, a TimescaleDB
// default index).
func migrationBuilding(name string) string {
	pattern, err := regexp.Compile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?(?:public\.)?"?` +
		regexp.QuoteMeta(name) + `"?(?:[^A-Za-z0-9_]|$)`)
	if err != nil {
		return ""
	}
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return ""
	}
	type file struct {
		version int
		name    string
	}
	var files []file
	for _, e := range entries {
		head, _, ok := strings.Cut(e.Name(), "_")
		v, err := strconv.Atoi(head)
		if e.IsDir() || !ok || err != nil || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		files = append(files, file{v, e.Name()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].version > files[j].version })
	for _, f := range files {
		content, err := fs.ReadFile(migrations.FS, f.name)
		if err == nil && pattern.Match(content) {
			return f.name
		}
	}
	return ""
}

// inactiveTriggerDrift classifies a trigger of its declared definition that
// does not fire in a session of ctx: every write runs without it, as without
// a missing trigger, so it is breaking.
func inactiveTriggerDrift(key, enabled string) Drift {
	table, trigger, _ := strings.Cut(key, ".")
	state := "tgenabled=" + enabled + ": disabled"
	if enabled == "R" {
		state = "tgenabled=R: fires only under session_replication_role = replica"
	}
	return Drift{
		Class: ClassInactiveObject, Severity: SeverityBreaking, Object: "trigger:" + key,
		Detail: fmt.Sprintf("does not fire in a session of ctx (%s), so every write runs without it and the writes made meanwhile "+
			"did not pass it: %s", state, briefly(fmt.Sprintf("ALTER TABLE public.%s ENABLE TRIGGER %s;", quoteIdent(table), quoteIdent(trigger)))+briefNote),
	}
}

// unvalidatedDrift classifies a declared constraint, or a declared not-null
// column by its constraint, that is NOT VALID and that no migration leaves so:
// new rows are checked, the rows before it are not proven. Param, as a missing
// constraint and a not-null difference are.
func unvalidatedDrift(object, table, constraint, what string) Drift {
	return Drift{
		Class: ClassInactiveObject, Severity: SeverityParam, Object: object,
		Detail: fmt.Sprintf("%s: new rows are checked, the rows before it are not proven. "+
			"ALTER TABLE public.%s VALIDATE CONSTRAINT %s; (a scan under SHARE UPDATE EXCLUSIVE: readers and writers go on)",
			what, quoteIdent(table), quoteIdent(constraint)),
	}
}
