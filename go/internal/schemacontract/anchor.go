package schemacontract

import (
	"context"
	"encoding/json"
	"errors"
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
// leave that is gone or changed before the cleanup is ClassRollbackAnchor.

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

// The two answers of readConfirmedMigration's statement that say there is no
// migration to expect an anchor of: a database before migration 114 has no
// context_embed_migrations, and a role that checks the catalog may not read
// the table. Nothing is hidden by either: without an anchor its objects are
// unknown_object, as before issue #693.
const (
	sqlstateUndefinedTable        = "42P01"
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
		errors.As(err, &pgErr) && (pgErr.Code == sqlstateUndefinedTable || pgErr.Code == sqlstateInsufficientPrivilege):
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
		finding, missing := anchorColumnFinding(m, live, c.id, col)
		if missing {
			gone = append(gone, col.Name)
		}
		settle("table:"+anchorTable+"."+col.Name, finding)
	}
	for _, ix := range a.Indexes {
		if _, stands := live.Indexes[ix.Name]; !stands && namesAny(ix.Definition, gone) {
			continue // it went with its column, whose finding stands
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

// anchorColumnFinding compares a column of the anchor with the declared
// column it was: "" when it stands as such.
func anchorColumnFinding(m Manifest, live LiveSnapshot, id string, col AnchorObject) (finding string, missing bool) {
	lc, ok := columnOf(live.Tables[anchorTable], col.Name)
	if !ok {
		return anchorLost(id) + ". Its values are gone with it, so embed-migration rollback refuses and the way back is a new migration in the opposite direction. " +
			"To end this finding drop what is left of the anchor, then run embed-migration cleanup", true
	}
	if mc, declared := columnOf(m.Tables[anchorTable], col.Of); declared {
		if diff := describeColumnDiff(mc, lc); diff != "" {
			return "part of the rollback anchor of migration " + id + ", and not the column it left: a rollback puts it back as " + col.Of + " with " + diff, false
		}
	}
	return "", false
}

func columnOf(t TableSpec, name string) (ColumnSpec, bool) {
	i := slices.IndexFunc(t.Columns, func(c ColumnSpec) bool { return c.Name == name })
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
			"; or give up the way back with embed-migration cleanup (which refuses while an object the rollback needs is missing: then drop what is left of the anchor first)"
	}
	if normalizeDef(ix.Definition) != def && !m.Indexes[ix.Of].definedAs(sha256Hex(a.asDeclared(ix, def))) {
		return "part of the rollback anchor of migration " + id + ", and not the index it left: a rollback puts " + def + " back as " + ix.Of
	}
	if inv, invalid := live.InvalidIndexes[ix.Name]; invalid {
		return "part of the rollback anchor of migration " + id + ", and a rollback puts it back as " + ix.Of + ": " + invalidIndexDrift(ix.Name, inv, false).Detail
	}
	return ""
}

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

// wordRe matches name as a whole identifier.
func wordRe(name string) *regexp.Regexp {
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`)
}

func namesAny(def string, names []string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return wordRe(n).MatchString(def) })
}

// anchorFromCatalog is the anchor of a migration without a record, confirmed
// by a release before issue #693 and not cleaned up by this one: while
// embedding_old stands, the two _old columns, which every confirm leaves, and each index that is a declared one
// of context_blocks under its name with _old and on those columns. Another
// index of such a name stays unknown, and an index that is gone cannot be
// missed. nil when embedding_old is gone: that release's cleanup dropped the
// anchor and wrote nothing.
func anchorFromCatalog(m Manifest, live LiveSnapshot) *RollbackAnchor {
	columns := []string{"embedding_old", "embed_model_old"}
	if _, stands := columnOf(live.Tables[anchorTable], columns[0]); !stands {
		return nil
	}
	a := &RollbackAnchor{}
	for _, name := range columns {
		a.Columns = append(a.Columns, AnchorObject{Name: name, Of: strings.TrimSuffix(name, "_old")})
	}
	for name, def := range live.IndexDefs {
		of, isOld := strings.CutSuffix(name, "_old")
		spec, declared := m.Indexes[of]
		ix := AnchorObject{Name: name, Of: of, Definition: def}
		if isOld && declared && namesAny(def, columns) && spec.definedAs(sha256Hex(a.asDeclared(ix, def))) {
			a.Indexes = append(a.Indexes, ix)
		}
	}
	return a
}
