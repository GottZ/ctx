package schemacontract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The rollback anchor of a confirmed re-embed migration (issue #693). The
// confirm renames the serving columns of context_blocks and their indexes
// onto _old names and leaves them there, so that a rollback can put them
// back, until the operator's cleanup drops them days later. In that time they
// are expected objects: the manifest does not know them, the migration does.
//
// What is expected comes from the migration's row, not from the names: the
// confirm records the objects it renamed (RollbackAnchor, in
// verify_report.rollback_anchor), the cleanup stamps the record. An object the
// confirm did not leave is unknown_object whatever its name, and one it did
// leave that is gone or changed before the cleanup is ClassRollbackAnchor. A
// rollback finds its objects by name and asks the same question before it
// swaps (RollbackAnchorFlaws).

// anchorTable carries every object of a rollback anchor.
const anchorTable = "context_blocks"

// RollbackAnchor is the record of verify_report.rollback_anchor: what the
// confirm of a migration left for its rollback. internal/events writes it in
// the transaction of the confirm and of the cleanup; this package reads it.
type RollbackAnchor struct {
	Columns []AnchorObject `json:"columns"`
	Indexes []AnchorObject `json:"indexes"`
	// CleanedUpAt: the cleanup dropped the objects; nothing is expected.
	CleanedUpAt *time.Time `json:"cleaned_up_at,omitempty"`
}

// AnchorObject is one column or index of context_blocks a confirm renamed.
type AnchorObject struct {
	Name string `json:"name"`
	// Of is the name it had before the confirm and gets back by a rollback.
	Of string `json:"of"`
	// Definition is pg_get_indexdef of the index right after the rename.
	Definition string `json:"definition,omitempty"`
}

// AnchorReport is the Report's rollback_anchor: the objects that stand as the
// confirm of migration MigrationID left them, named like the objects of the
// drifts. They are not drift.
type AnchorReport struct {
	MigrationID string   `json:"migration_id"`
	Detail      string   `json:"detail"`
	Objects     []string `json:"objects"`
}

// confirmedMigration is the newest confirmed migration, the only one that can
// have an anchor (a confirm fails while embedding_old exists). anchor is nil
// when its confirm recorded none: a release before issue #693.
type confirmedMigration struct {
	id     string
	record string // the record as stored
	anchor *RollbackAnchor
}

// same reports whether two reads saw one state: no confirm, rollback or
// cleanup committed between them (a cleanup of a release before issue #693
// writes no row and is not seen).
func (c *confirmedMigration) same(o *confirmedMigration) bool {
	if c == nil || o == nil {
		return c == o
	}
	return c.id == o.id && c.record == o.record
}

// The answers of readConfirmedMigration's statement that say there is no
// migration to expect an anchor of: a database before migration 114 has no
// context_embed_migrations, one that lost a column of it has a missing_object
// that the check is to find, and a role that checks the catalog may not read
// the table. Nothing is hidden by them: without an anchor its objects are
// unknown_object, as before issue #693.
const (
	sqlstateUndefinedTable        = "42P01"
	sqlstateUndefinedColumn       = "42703"
	sqlstateInsufficientPrivilege = "42501"
)

// readConfirmedMigration reads the newest confirmed migration, nil when there
// is none (or none this role can see). The same row events.NewestConfirmedMigration names to the rollback
// and the cleanup; read here with a statement of its own, as contract.mode is.
func readConfirmedMigration(ctx context.Context, q Querier) (*confirmedMigration, error) {
	var c confirmedMigration
	var raw []byte
	err := q.QueryRow(ctx,
		`SELECT id::text, verify_report->'rollback_anchor' FROM context_embed_migrations WHERE status = 'done'
		 ORDER BY finished_at DESC NULLS LAST, created_at DESC LIMIT 1`).Scan(&c.id, &raw)
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows),
		errors.As(err, &pgErr) && slices.Contains([]string{sqlstateUndefinedTable, sqlstateUndefinedColumn, sqlstateInsufficientPrivilege}, pgErr.Code):
		return nil, nil
	case err != nil:
		return nil, err
	}
	c.record = string(raw)
	// A record that does not read (written by hand) is no record.
	var a RollbackAnchor
	if len(raw) > 0 && json.Unmarshal(raw, &a) == nil {
		c.anchor = &a
	}
	return &c, nil
}

// foldRollbackAnchor takes the objects of c's anchor out of drifts, where
// Diff put them as unknown_object, and returns them as the Report's
// rollback_anchor; one that is gone or not what the confirm left is a finding
// of its own. nil and drifts as they are when no anchor is expected.
func foldRollbackAnchor(m Manifest, live LiveSnapshot, c *confirmedMigration, drifts []Drift) ([]Drift, *AnchorReport) {
	if c == nil {
		return drifts, nil
	}
	a := c.anchor
	if a == nil {
		a = anchorFromCatalog(m, live)
	}
	if a == nil || a.CleanedUpAt != nil {
		return drifts, nil
	}

	report := &AnchorReport{MigrationID: c.id, Objects: []string{},
		Detail: "rollback anchor of migration " + c.id + ": its confirm left these objects for embed-migration rollback; expected until embed-migration cleanup, not drift"}
	settle := func(object, finding string) {
		drifts = slices.DeleteFunc(drifts, func(d Drift) bool { return d.Class == ClassUnknownObject && d.Object == object })
		if finding == "" {
			report.Objects = append(report.Objects, object)
			return
		}
		drifts = append(drifts, Drift{Class: ClassRollbackAnchor, Severity: SeverityParam, Object: object, Detail: finding})
	}

	var gone []string
	for _, col := range a.Columns {
		finding, isGone := anchorColumnFinding(m, live, c.id, col)
		if isGone {
			gone = append(gone, col.Name)
		}
		settle("table:"+anchorTable+"."+col.Name, finding)
	}
	for _, ix := range a.Indexes {
		if namesAny(ix.Definition, gone) {
			// It went with its column, whose finding stands. One of its name that
			// stands is not the confirm's: it stays unknown_object.
			continue
		}
		settle("index:"+ix.Name, anchorIndexFinding(m, live, c.id, a, ix))
	}
	slices.Sort(report.Objects)
	if len(drifts) == 0 {
		drifts = nil // the wire form of no drift stays null
	}
	return drifts, report
}

// anchorLost names what every finding of a missing object says first.
func anchorLost(id string) string {
	return "missing: the confirm of migration " + id + " left it for the rollback, and no cleanup has run"
}

// anchorEnd is how the finding of a lost column ends.
const anchorEnd = "embed-migration rollback refuses and the way back is a new migration in the opposite direction. " +
	"To end this finding drop what is left of the anchor: " + dropAnchor + " Then run `ctx admin embed-migration cleanup`." + briefNote

// dropAnchor drops what a confirm leaves, its columns and with them its indexes
// (briefly).
const dropAnchor = "DO $$ BEGIN " + briefLock + " ALTER TABLE public.context_blocks DROP COLUMN IF EXISTS embedding_old, DROP COLUMN IF EXISTS embed_model_old; END $$;"

// anchorColumnFinding compares a column of the anchor with the declared
// column it was: "" when it stands as such. gone says that the column the
// confirm left does not stand any more, and with it none of its indexes.
func anchorColumnFinding(m Manifest, live LiveSnapshot, id string, col AnchorObject) (finding string, gone bool) {
	lc, ok := columnOf(live.Tables[anchorTable], col.Name)
	if !ok {
		return anchorLost(id) + ". Its values are gone with it, so " + anchorEnd, true
	}
	if addedAfterConfirm(live.Tables[anchorTable], col) {
		return "not the column the confirm of migration " + id + " left for the rollback: this one was added to " + anchorTable + " after it. " +
			"The values of before went with the one it left, so " + anchorEnd, true
	}
	if mc, declared := columnOf(m.Tables[anchorTable], col.Of); declared {
		if diff := describeColumnDiff(mc, lc); diff != "" {
			return "part of the rollback anchor of migration " + id + ", and not the column it left: a rollback puts it back as " + col.Of + " with " + diff, false
		}
	}
	return "", false
}

// addedAfterConfirm reports whether the column under the anchor name col.Name
// is younger than the newest confirm, by the order of the columns. The column
// that serves as col.Of since the confirm was the _next one before it, and a
// _next column is always younger than the serving one: migration 114 and
// every confirm add it behind all others, and a rollback gives both their
// names back. So what the confirm left stands before the serving column, and
// one dropped and added again, or added by hand after an older release's
// cleanup, behind it. PostgreSQL keeps the order (TableSpec.Columns has it),
// and so do a dump and its restore, which number the columns anew.
func addedAfterConfirm(t TableSpec, col AnchorObject) bool {
	serving := columnAt(t, col.Of)
	return serving >= 0 && columnAt(t, col.Name) > serving
}

// columnAt is the position of a column in t, -1 without one.
func columnAt(t TableSpec, name string) int {
	return slices.IndexFunc(t.Columns, func(c ColumnSpec) bool { return c.Name == name })
}

func columnOf(t TableSpec, name string) (ColumnSpec, bool) {
	i := columnAt(t, name)
	if i < 0 {
		return ColumnSpec{}, false
	}
	return t.Columns[i], true
}

// anchorIndexFinding compares an index of the anchor with what the confirm
// left: "" when it stands valid with that definition.
func anchorIndexFinding(m Manifest, live LiveSnapshot, id string, a *RollbackAnchor, ix AnchorObject) string {
	def, ok := live.IndexDefs[ix.Name]
	if !ok {
		return anchorLost(id) + ". Without it embed-migration rollback refuses, or ends without " + ix.Of + ". Build it again: " + concurrentBuild(ix.Definition) +
			"; or give up the way back with `ctx admin embed-migration cleanup`, which refuses while an object the rollback needs is missing. Then drop what is left of the anchor first: " + dropAnchor + briefNote
	}
	if !a.isLeft(m.Indexes[ix.Of], ix, def) {
		return "part of the rollback anchor of migration " + id + ", and not the index it left, so embed-migration rollback refuses: it would put " + def + " back as " + ix.Of +
			". Drop it and build it again: DROP INDEX CONCURRENTLY public." + quoteIdent(ix.Name) + "; " + concurrentBuild(ix.Definition) + ";"
	}
	if inv, invalid := live.InvalidIndexes[ix.Name]; invalid {
		return "part of the rollback anchor of migration " + id + ", and embed-migration rollback, which puts it back as " + ix.Of + ", refuses: " +
			invalidIndexDrift(ix.Name, IndexSpec{}, inv, false).Detail
	}
	return ""
}

// isLeft reports whether def, the definition that stands under ix.Name, is
// what the confirm left: as recorded, or as spec declares ix.Of.
func (a *RollbackAnchor) isLeft(spec IndexSpec, ix AnchorObject, def string) bool {
	return normalizeDef(ix.Definition) == def || a.carries(def) && a.declares(spec, ix, def)
}

// declares reports whether spec is def with the names a rollback gives back.
func (a *RollbackAnchor) declares(spec IndexSpec, ix AnchorObject, def string) bool {
	return spec.definedAs(sha256Hex(a.asDeclared(ix, def))) || spec.definedAs(sha256Hex(a.asDeclared(ix, sinceParked(def))))
}

// sinceParked is def with the condition migration 212 gave the two indexes of
// the backfill's pick. A confirm before it left them without, and a rollback
// puts them back so: the next start gives them the condition again
// (store.SettleIndexes).
func sinceParked(def string) string {
	return strings.Replace(def, "(NOT embed_excluded))", "(NOT embed_excluded) AND (NOT embed_parked))", 1)
}

// carries reports whether an index of the definition def is on columns of the
// anchor and on none that serves. The confirm's renames took every index of
// the serving columns with them, so one that names a serving column was built
// after it, and a rollback leaves it on the column it moves out of the way.
func (a *RollbackAnchor) carries(def string) bool {
	var left, serving []string
	for _, c := range a.Columns {
		left, serving = append(left, c.Name), append(serving, c.Of)
	}
	return namesAny(def, left) && !namesAny(def, serving)
}

// AnchorFlaw is why a rollback cannot take the object that stands under the
// name Name.
type AnchorFlaw struct{ Name, Detail string }

// RollbackAnchorFlaws is the rollback's question before it swaps, by the
// rules of the contract. A rollback finds its objects by name: columns and
// indexes are the ones it puts back, each with the name it gets (Of). The
// answer names each that stands and is not what the newest confirm left, or
// is INVALID. Three things differ from the contract's findings:
//
//   - An index the confirm recorded nothing of (an older release's confirm, an
//     optional index that did not exist) is compared with the index that
//     serves under its name now, which the verify gate built as its twin.
//     Storage parameters may differ: a store may have confirmed with the ones
//     of before migration 115.
//   - The storage and the default of a column are no flaw: a rollback restores
//     the same values.
//   - An object that does not stand is not named: which ones a rollback cannot
//     do without is the rollback's own list.
func RollbackAnchorFlaws(ctx context.Context, q Querier, columns, indexes []AnchorObject) ([]AnchorFlaw, error) {
	c, err := readConfirmedMigration(ctx, q)
	if err != nil || c == nil {
		return nil, err
	}
	live := LiveSnapshot{Tables: map[string]TableSpec{}}
	err = underFixedSettings(ctx, q, func(q Querier) error {
		if err := introspectTables(ctx, q, &live, []string{anchorTable}); err != nil {
			return fmt.Errorf("introspect tables: %w", err)
		}
		if err := introspectIndexes(ctx, q, &live, declaredTables()); err != nil {
			return fmt.Errorf("introspect indexes: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return anchorFlaws(Embedded(), live, c, columns, indexes), nil
}

func anchorFlaws(m Manifest, live LiveSnapshot, c *confirmedMigration, columns, indexes []AnchorObject) []AnchorFlaw {
	var flaws []AnchorFlaw
	flaw := func(name, finding string) {
		if finding != "" {
			flaws = append(flaws, AnchorFlaw{Name: name, Detail: finding})
		}
	}
	var gone []string
	for _, col := range columns {
		i := columnAt(live.Tables[anchorTable], col.Name)
		if i < 0 {
			continue
		}
		if mc, declared := columnOf(m.Tables[anchorTable], col.Of); declared {
			live.Tables[anchorTable].Columns[i].Storage = mc.Storage
			live.Tables[anchorTable].Columns[i].Default = mc.Default
		}
		finding, isGone := anchorColumnFinding(m, live, c.id, col)
		if isGone {
			gone = append(gone, col.Name)
		}
		flaw(col.Name, finding)
	}
	a := &RollbackAnchor{Columns: columns}
	if c.anchor != nil {
		a.Indexes = c.anchor.Indexes
	}
	for _, ix := range indexes {
		def, stands := live.IndexDefs[ix.Name]
		if !stands {
			continue
		}
		// The twin is worded by the same server as def: equal to it, def is the
		// index that was left, also where another major version of PostgreSQL
		// words the recorded and the declared definition otherwise.
		twin := a.asLeft(ix, live.IndexDefs[ix.Of])
		same := def == twin
		if i := slices.IndexFunc(a.Indexes, func(r AnchorObject) bool { return r.Name == ix.Name }); i >= 0 {
			ix = a.Indexes[i]
		} else {
			ix.Definition = twin
			plain := func(def string) string { return storageParamsRe.ReplaceAllLiteralString(def, "") }
			same = plain(def) == plain(twin) || plain(sinceParked(def)) == plain(twin)
		}
		if same {
			ix.Definition = def
		}
		if !namesAny(ix.Definition, gone) {
			flaw(ix.Name, anchorIndexFinding(m, live, c.id, a, ix))
		}
	}
	return flaws
}

// storageParamsRe is the clause of pg_get_indexdef with an index's storage
// parameters.
var storageParamsRe = regexp.MustCompile(` WITH \([^)]*\)`)

// asDeclared is the definition of an anchor index with the names a rollback
// gives back: compared with the manifest, it also knows an index that went
// through a restore, whose definition PostgreSQL may word otherwise
// (IndexSpec.RestoreHash).
func (a *RollbackAnchor) asDeclared(ix AnchorObject, def string) string {
	for _, o := range append([]AnchorObject{ix}, a.Columns...) {
		def = wordRe(o.Name).ReplaceAllLiteralString(def, o.Of)
	}
	return def
}

// asLeft is the way back of asDeclared: def, the definition of the index that
// serves as ix.Of, with the names a confirm gives.
func (a *RollbackAnchor) asLeft(ix AnchorObject, def string) string {
	for _, o := range append([]AnchorObject{ix}, a.Columns...) {
		def = wordRe(o.Of).ReplaceAllLiteralString(def, o.Name)
	}
	return def
}

// wordRe matches name as a whole identifier.
func wordRe(name string) *regexp.Regexp {
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`)
}

func namesAny(def string, names []string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return wordRe(n).MatchString(def) })
}

// anchorFromCatalog is the anchor of a migration without a record, confirmed
// by a release before issue #693 and not cleaned up by this one: while the
// embedding_old of its confirm stands, the two _old columns, which every
// confirm leaves, and each index that is a declared one of context_blocks
// under its name with _old and on those columns. Another index of such a name
// stays unknown, and an index that is gone cannot be missed. nil when that
// embedding_old is gone, whatever has its name since: that release's cleanup
// dropped the anchor and wrote nothing.
func anchorFromCatalog(m Manifest, live LiveSnapshot) *RollbackAnchor {
	a := &RollbackAnchor{}
	for _, name := range []string{"embedding_old", "embed_model_old"} {
		a.Columns = append(a.Columns, AnchorObject{Name: name, Of: strings.TrimSuffix(name, "_old")})
	}
	if t := live.Tables[anchorTable]; columnAt(t, a.Columns[0].Name) < 0 || addedAfterConfirm(t, a.Columns[0]) {
		return nil
	}
	for name, def := range live.IndexDefs {
		of, isOld := strings.CutSuffix(name, "_old")
		spec, declared := m.Indexes[of]
		ix := AnchorObject{Name: name, Of: of, Definition: def}
		if isOld && declared && a.carries(def) && a.declares(spec, ix, def) {
			a.Indexes = append(a.Indexes, ix)
		}
	}
	return a
}
