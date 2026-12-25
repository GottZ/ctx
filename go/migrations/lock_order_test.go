package migrations

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The lock-order gate (issue #706). A guard batch of another instance holds
// context_blocks in ROW EXCLUSIVE mode from its first statement and then
// reads the embedding register, the block types and the backend rows and
// writes its audit rows. A migration file that takes one of those tables
// first and context_blocks in SHARE mode or a stronger one afterwards waits
// for the batch while the batch waits for it: a deadlock (40P01), and what
// ends is the batch or the boot of the instance that migrates. From
// lockOrderSince on, a file that takes context_blocks that strongly takes it
// before it locks another table that way (docs/development.md, "A migration
// with a row threshold").
//
// checkLockOrder reads a file as checkSizeDecision does (threshold_test.go).
// It sees LOCK TABLE, CREATE INDEX, ALTER, DROP and TRUNCATE TABLE, CREATE and
// DROP of a trigger, a policy or a rule, and the REFERENCES of a foreign key,
// as statements and as strings EXECUTE runs. A table the file creates is
// nobody else's and counts for nothing. A statement on context_blocks that may
// not run where it stands counts as the lock, but not as the one that comes
// first: one inside an IF or a loop, and a string that only names it (a
// constant a later EXECUTE runs).
//
// Named limits: DROP INDEX, ALTER INDEX and REINDEX name no table, and a
// statement built from a variable names nothing at all; both pass.

// lockOrderSince is the first file the gate holds. 114 and 116, before it,
// alter or lock another table first; every later one passes.
const lockOrderSince = 117

// lockOrderTries are the files the gate cannot read: they take context_blocks
// first and the other table behind it in a loop, wait for the second for less than
// PostgreSQL's deadlock_timeout with the first in hand, and give both back
// before they try again. That is no order but keeps out of a deadlock with a
// writer of either order (213: a pull of a new issue reads the mappings and then
// writes a block).
var lockOrderTries = []string{"213_sync_map_ahead.sql"}

// A table in the text joinTokens builds: a schema, then the name.
const (
	sqlTable  = `(?:only )?(?:_?public \. )?_?([a-z_][a-z0-9_$]*)`
	sqlTables = `((?:only )?(?:_?public \. )?[a-z_][a-z0-9_$]*(?: \* )?(?: , (?:only )?(?:_?public \. )?[a-z_][a-z0-9_$]*(?: \* )?)*)`
)

var (
	// strongLocks take the table they capture in SHARE mode or a stronger one.
	strongLocks = []*regexp.Regexp{
		regexp.MustCompile(`lock (?:table )?` + sqlTables + `(?: in (?:share|share row exclusive|exclusive|access exclusive) mode| nowait| '|$)`),
		regexp.MustCompile(`create (?:unique )?index [^;]*?on ` + sqlTable),
		regexp.MustCompile(`alter table (?:if exists )?` + sqlTable),
		regexp.MustCompile(`drop table (?:if exists )?` + sqlTable),
		regexp.MustCompile(`truncate (?:table )?` + sqlTable),
		regexp.MustCompile(`create (?:or replace )?(?:constraint )?(?:trigger|rule) [^;]*? on ` + sqlTable),
		regexp.MustCompile(`create policy [^;]*? on ` + sqlTable),
		regexp.MustCompile(`drop (?:trigger|policy|rule) (?:if exists )?_?[a-z_][a-z0-9_$]* on ` + sqlTable),
		regexp.MustCompile(`references ` + sqlTable),
	}
	oneTable     = regexp.MustCompile(`(?:^|, )` + sqlTable)
	createdTable = regexp.MustCompile(`create (?:temp |temporary |unlogged )*table (?:if not exists )?` + sqlTable)
	// runsHere is what stands before a statement that runs where it is
	// written: the start of the file's or a body's statement, a branch or a
	// loop of a body, or EXECUTE, also of a format().
	runsHere = regexp.MustCompile(`(?:^|begin |then |else |loop |execute (?:format \( )?)(?:' )*$`)
)

// blockOpens and blockEnds count the IF and LOOP blocks a statement opens and
// closes.
var (
	blockOpens = regexp.MustCompile(`(?:^|begin |then |else |loop |' )if |(?:^|[^d] )loop(?: |$)`)
	blockEnds  = regexp.MustCompile(`(?:^|' )end (?:if|loop)`)
)

// tableLock is a table a statement takes in SHARE mode or a stronger one, at
// its place in the statement; here, unless the statement only names it.
type tableLock struct {
	at    int
	table string
	here  bool
}

func tableLocks(stmt string) []tableLock {
	var locks []tableLock
	for _, re := range strongLocks {
		for _, m := range re.FindAllStringSubmatchIndex(stmt, -1) {
			here := runsHere.MatchString(stmt[:m[0]]) || strings.HasPrefix(stmt[m[0]:], "references")
			// LOCK names a list, the others one table.
			for i, t := range oneTable.FindAllStringSubmatch(stmt[m[2]:m[3]], -1) {
				locks = append(locks, tableLock{at: m[2] + i, table: t[1], here: here})
			}
		}
	}
	slices.SortFunc(locks, func(a, b tableLock) int { return a.at - b.at })
	return locks
}

const blocksTable = "context_blocks"

// checkLockOrder refuses a file that takes another table strongly before
// context_blocks, when it takes context_blocks that way at all.
func checkLockOrder(src string) error {
	var flat []sqlToken
	flattenStatements(lexSQL(src), 0, false, &flat)
	var created []string
	first, takesBlocks, blocksFirst := "", false, false
	depth := 0 // of IF and LOOP blocks: what stands in one may not run
	for _, s := range splitStatements(flat) {
		stmt := strings.TrimSpace(joinTokens(s))
		depth = max(0, depth+len(blockOpens.FindAllString(stmt, -1))-len(blockEnds.FindAllString(stmt, -1)))
		for _, m := range createdTable.FindAllStringSubmatch(stmt, -1) {
			created = append(created, m[1])
		}
		for _, l := range tableLocks(stmt) {
			switch {
			case l.table == blocksTable:
				takesBlocks = true
				blocksFirst = blocksFirst || l.here && depth == 0 && first == ""
			case l.here && first == "" && !slices.Contains(created, l.table):
				first = l.table
			}
		}
	}
	if !takesBlocks || blocksFirst || first == "" {
		return nil
	}
	return fmt.Errorf("takes %s before context_blocks: a guard batch of another instance holds the writes of context_blocks and then uses other tables, "+
		"and the two would wait for each other (40P01) — take context_blocks first (LOCK TABLE context_blocks IN SHARE MODE; docs/development.md)", first)
}

func TestMigrationsTakeContextBlocksFirst(t *testing.T) {
	entries, err := FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, e := range entries {
		m := migrationVersion.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if v, _ := strconv.Atoi(m[1]); v < lockOrderSince {
			continue
		}
		src, err := FS.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		checked++
		if slices.Contains(lockOrderTries, e.Name()) {
			continue
		}
		if err := checkLockOrder(string(src)); err != nil {
			t.Errorf("%s: %v", e.Name(), err)
		}
	}
	if checked == 0 {
		t.Fatalf("no migration from %d on", lockOrderSince)
	}
}

func TestLockOrderCheckDecidesTheForms(t *testing.T) {
	const index = `CREATE INDEX IF NOT EXISTS idx_x ON context_blocks (scope);`
	for _, c := range []struct {
		name, sql string
		first     string // the table a refusal names, "" for a file that passes
	}{
		{"the register altered, then an index", `ALTER TABLE context_embed_models ADD COLUMN x int; ` + index, "context_embed_models"},
		{"the types locked, then a trigger", `LOCK TABLE context_block_types IN ACCESS EXCLUSIVE MODE;
			CREATE TRIGGER t AFTER UPDATE ON context_blocks FOR EACH ROW EXECUTE FUNCTION f();`, "context_block_types"},
		{"a lock without a mode", `LOCK context_backends; ALTER TABLE context_blocks ADD COLUMN x int;`, "context_backends"},
		{"an index on the audit rows the batch writes", `CREATE INDEX i ON context_write_log (created_at); ` + index, "context_write_log"},
		{"schema and quotes", `ALTER TABLE ONLY public."context_backends" ADD COLUMN x int; CREATE UNIQUE INDEX i ON public.context_blocks (id);`, "context_backends"},
		{"inside a DO block", `DO $$ BEGIN IF true THEN ALTER TABLE context_embed_models ADD COLUMN x int; END IF; EXECUTE 'CREATE INDEX i ON context_blocks (id)'; END $$;`, "context_embed_models"},
		{"EXECUTE format", `DO $$ BEGIN EXECUTE format('DROP TABLE %I', 'x'); EXECUTE 'DROP TABLE context_guard_state'; EXECUTE format('CREATE INDEX %I ON context_blocks (id)', 'i'); END $$;`, "context_guard_state"},
		{"the index in a constant a later EXECUTE runs", `DO $$ DECLARE c_ddl CONSTANT TEXT := 'CREATE INDEX i ON context_blocks (id)';
			BEGIN TRUNCATE context_embed_models; EXECUTE c_ddl; END $$;`, "context_embed_models"},
		{"a foreign key onto the blocks", `ALTER TABLE context_dream_links ADD CONSTRAINT fk FOREIGN KEY (id) REFERENCES context_blocks(id);`, "context_dream_links"},
		{"two tables in one LOCK, the blocks last", `LOCK TABLE context_embed_models, context_blocks IN ACCESS EXCLUSIVE MODE;`, "context_embed_models"},
		{"the blocks in a branch that may not run", `DO $$ BEGIN IF small THEN PERFORM 1; CREATE INDEX i ON context_blocks (id); END IF;
			ALTER TABLE context_embed_models ADD COLUMN x int; ALTER TABLE context_blocks ADD COLUMN x int; END $$;`, "context_embed_models"},
		{"the blocks in a loop that may not run", `DO $$ BEGIN FOR r IN SELECT 1 LOOP EXECUTE 'CREATE INDEX i ON context_blocks (id)'; END LOOP;
			ALTER TABLE context_embed_models ADD COLUMN x int; END $$; ` + index, "context_embed_models"},
		{"a trigger dropped elsewhere first", `DROP TRIGGER IF EXISTS t ON context_backends; ` + index, "context_backends"},

		{"the blocks first", `LOCK TABLE context_blocks IN SHARE MODE; ALTER TABLE context_embed_models ADD COLUMN x int; ` + index, ""},
		{"two tables in one LOCK, the blocks first", `LOCK TABLE ONLY context_blocks, context_embed_models IN SHARE MODE; ` + index, ""},
		{"the blocks first, after a branch", `DO $$ BEGIN IF small THEN PERFORM 1; END IF; LOCK TABLE context_blocks IN SHARE MODE;
			ALTER TABLE context_embed_models ADD COLUMN x int; END $$; ` + index, ""},
		{"the blocks first, by the index itself", index + ` ALTER TABLE context_embed_models ADD COLUMN x int;`, ""},
		{"another table alone", `ALTER TABLE context_embed_models ADD COLUMN x int;`, ""},
		{"a weak lock on another table", `LOCK TABLE context_backends IN ROW EXCLUSIVE MODE; ` + index, ""},
		{"a weak lock on the blocks", `ALTER TABLE context_embed_models ADD COLUMN x int; LOCK TABLE context_blocks IN ROW EXCLUSIVE MODE;`, ""},
		{"a table of the file's own", `CREATE TABLE IF NOT EXISTS context_new (id uuid REFERENCES context_blocks(id)); CREATE INDEX n ON context_new (id); ` + index, ""},
		{"rows written elsewhere", `UPDATE context_embed_models SET notes = ''; ` + index, ""},
		{"a comment", `-- ALTER TABLE context_embed_models
			` + index, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := checkLockOrder(c.sql)
			if (err != nil) != (c.first != "") || err != nil && !strings.Contains(err.Error(), "takes "+c.first+" before context_blocks") {
				t.Errorf("checkLockOrder = %v, want a refusal naming %q", err, c.first)
			}
		})
	}
}
