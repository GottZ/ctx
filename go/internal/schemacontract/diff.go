package schemacontract

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// snapshotException is the fixed code constant carrying the T07-inherited
// hand-snapshot-table exception (design/03 §4.4). It is intentionally NOT a
// settings key: a configurable exception pattern would be exactly the
// bypass hebel a threat actor needs. Scope is drawn as narrowly as possible
// — see snapshotExcluded.
const snapshotException = "_snapshot_"

// snapshotExcluded reports whether name matches the *_snapshot_* naming
// exception (design/03 §4.4, T07's inherited convention, test.sh:315
// `table_name NOT LIKE '%_snapshot_%'`). Callers MUST apply this only to
// ordinary tables (relkind='r') in the unknown_object (live-only) direction
// — never to triggers, functions, indexes, rules or policies. diffDetailed
// enforces that scope structurally: this helper is only ever called from
// the live-only-table branch.
func snapshotExcluded(name string) bool {
	return strings.Contains(name, snapshotException)
}

// Diff is the pure, DB-free bidirectional comparison of a Manifest against
// a LiveSnapshot (design/03 §4.1 — VERBINDLICH signature). It classifies
// every finding into a DriftClass + Severity (design/03 §4.4) but never
// touches the network — Introspect is the only DB-facing half of the pair.
func Diff(m Manifest, live LiveSnapshot) []Drift {
	drifts, _ := diffDetailed(m, live)
	return drifts
}

// diffDetailed is Diff's implementation, additionally returning the count
// of tables excluded by the snapshot-name exception (design/03 §4.1 Report
// field ExcludedSnapshotTables) — Check needs that count, Diff's pinned
// signature has no room for a second return value, so Check calls this
// unexported twin directly instead of duplicating the classification logic.
func diffDetailed(m Manifest, live LiveSnapshot) ([]Drift, int) {
	var drifts []Drift
	excluded := 0

	drifts = append(drifts, diffExtensions(m, live)...)
	tableDrifts, exc := diffTables(m, live)
	drifts = append(drifts, tableDrifts...)
	excluded += exc
	drifts = append(drifts, diffIndexes(m, live)...)
	constraintDrifts, _ := diffConstraints(m, live)
	drifts = append(drifts, constraintDrifts...)
	grantDrifts, _ := diffGrants(m, live)
	drifts = append(drifts, grantDrifts...)
	drifts = append(drifts, diffFunctions(m, live)...)
	drifts = append(drifts, diffTriggers(m, live)...)
	drifts = append(drifts, diffRules(m, live)...)
	drifts = append(drifts, diffPolicies(live)...)
	drifts = append(drifts, diffHypertables(m, live)...)
	drifts = append(drifts, diffBeside(live)...)

	sort.Slice(drifts, func(i, j int) bool {
		if drifts[i].Class != drifts[j].Class {
			return drifts[i].Class < drifts[j].Class
		}
		return drifts[i].Object < drifts[j].Object
	})

	return drifts, excluded
}

func diffExtensions(m Manifest, live LiveSnapshot) []Drift {
	var drifts []Drift
	for name, spec := range m.Extensions {
		liveExt, ok := live.Extensions[name]
		if !ok {
			drifts = append(drifts, Drift{
				Class: ClassMissingObject, Severity: SeverityBreaking,
				Object: "extension:" + name, Detail: "extension not installed",
			})
			continue
		}
		if compareVersions(liveExt.Version, spec.MinVersion) < 0 {
			drifts = append(drifts, Drift{
				Class: ClassExtensionVersion, Severity: SeverityBreaking,
				Object: "extension:" + name,
				Detail: fmt.Sprintf("min_version=%s live=%s", spec.MinVersion, liveExt.Version),
			})
		}
	}
	return drifts
}

// extensionCompanions are extensions a declared one's vendor brings along: the
// timescale/timescaledb-ha image creates timescaledb_toolkit in template1 and
// with it in every database. A note about it would stand on every installation
// on that image and say nothing about it.
var extensionCompanions = map[string]string{
	"timescaledb_toolkit": "timescaledb",
}

// expectedExtension reports whether an extension is the Manifest's or the
// companion of one that is.
func expectedExtension(m Manifest, name string) bool {
	if _, ok := m.Extensions[name]; ok {
		return true
	}
	_, ok := m.Extensions[extensionCompanions[name]]
	return ok
}

// notesOf are the findings that are no drift, ordered as the drifts are; nil
// when there are none.
func notesOf(m Manifest, live LiveSnapshot) []Note {
	_, constraints := diffConstraints(m, live)
	_, grants := diffGrants(m, live)
	notes := slices.Concat(undeclaredExtensions(m, live), undeclaredEventTriggers(m, live), constraints, grants)
	slices.SortFunc(notes, func(a, b Note) int {
		return cmp.Or(strings.Compare(string(a.Class), string(b.Class)), strings.Compare(a.Object, b.Object))
	})
	return notes
}

// undeclaredExtensions names the installed extensions that are neither of the
// Manifest nor the companion of one that is. Notes and not unknown_object drifts,
// as an index or a table of public is: those stand among ctx's own objects, and
// a drift would hold /health at degraded on every store whose operator installed
// pg_stat_statements.
func undeclaredExtensions(m Manifest, live LiveSnapshot) []Note {
	var notes []Note
	for name, ext := range live.Extensions {
		if expectedExtension(m, name) {
			continue
		}
		notes = append(notes, Note{
			Class: ClassUndeclaredExtension, Object: "extension:" + name,
			Detail: "version " + ext.Version + " installed, not declared by ctx",
		})
	}
	return notes
}

// compareVersions compares dotted numeric version strings (e.g. "0.8.2" vs
// "0.8.10"), NOT lexicographically — a naive string compare would rank
// "0.8.10" below "0.8.2". Non-numeric components compare as 0.
func compareVersions(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var av, bv int
		if i < len(as) {
			av, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			bv, _ = strconv.Atoi(bs[i])
		}
		if av != bv {
			if av < bv {
				return -1
			}
			return 1
		}
	}
	return 0
}

func diffTables(m Manifest, live LiveSnapshot) ([]Drift, int) {
	var drifts []Drift

	for name, spec := range m.Tables {
		liveT, ok := live.Tables[name]
		if !ok {
			drifts = append(drifts, Drift{
				Class: ClassMissingObject, Severity: SeverityBreaking,
				Object: "table:" + name, Detail: "table missing",
			})
			continue
		}

		if extension := live.TablesOfExtension[name]; extension != "" {
			drifts = append(drifts, Drift{
				Class: ClassMissingObject, Severity: SeverityBreaking, Object: "table:" + name,
				Detail: fmt.Sprintf("the table belongs to extension %[1]s: DROP EXTENSION drops it, and pg_dump leaves it and its rows out. "+
					"ALTER EXTENSION %[1]s DROP TABLE public.%[2]s; That leaves the table and its rows as they are and takes them out of the extension",
					quoteIdent(extension), quoteIdent(name)),
			})
		}

		if spec.RowSecurity != liveT.RowSecurity {
			// RLS flip: breaking exception within definition_drift, design/03 §4.3/§4.4.
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityBreaking,
				Object: "table:" + name,
				Detail: fmt.Sprintf("row_security: manifest=%v live=%v", spec.RowSecurity, liveT.RowSecurity),
			})
		}

		if liveT.Unlogged {
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam, Object: "table:" + name,
				Detail: fmt.Sprintf("the table is UNLOGGED: a crash of the server empties it, and no replica has its rows. %s It writes the table anew and keeps readers and writers out until it has, and PostgreSQL refuses it while the table refers to another UNLOGGED one: that one first.%s",
					briefly("ALTER TABLE public."+quoteIdent(name)+" SET LOGGED;"), briefNote),
			})
		}

		mCols := map[string]ColumnSpec{}
		for _, c := range spec.Columns {
			mCols[c.Name] = c
		}
		lCols := map[string]ColumnSpec{}
		for _, c := range liveT.Columns {
			lCols[c.Name] = c
		}

		for colName, mc := range mCols {
			lc, ok := lCols[colName]
			if !ok {
				drifts = append(drifts, Drift{
					Class: ClassMissingObject, Severity: SeverityBreaking,
					Object: "table:" + name + "." + colName, Detail: "column missing",
				})
				continue
			}
			constraint, unvalidated := live.UnvalidatedNotNull[name+"."+colName]
			if diff := describeColumnDiff(mc, lc); diff != "" {
				if unvalidated {
					diff += "; not-null constraint " + constraint + " is NOT VALID"
				}
				if mc.Statistics != "" && lc.Statistics == "" {
					diff += fmt.Sprintf("; ALTER TABLE public.%s ALTER COLUMN %s SET STATISTICS %s;", quoteIdent(name), quoteIdent(colName), mc.Statistics)
				}
				drifts = append(drifts, Drift{
					Class: ClassDefinitionDrift, Severity: SeverityParam,
					Object: "table:" + name + "." + colName, Detail: diff,
				})
			} else if unvalidated && mc.NotNull {
				drifts = append(drifts, unvalidatedDrift("table:"+name+"."+colName, name, constraint, "not null by constraint "+constraint+", which is NOT VALID"))
			}
		}
		for colName := range lCols {
			if _, ok := mCols[colName]; !ok {
				drifts = append(drifts, Drift{
					Class: ClassUnknownObject, Severity: SeverityParam,
					Object: "table:" + name + "." + colName, Detail: "extra column not in manifest",
				})
			}
		}
	}

	excluded := 0
	for name, liveT := range live.Tables {
		if _, ok := m.Tables[name]; ok {
			continue
		}
		if snapshotExcluded(name) {
			excluded++
			continue
		}
		_ = liveT
		drifts = append(drifts, Drift{
			Class: ClassUnknownObject, Severity: SeverityParam,
			Object: "table:" + name, Detail: "unknown table not in manifest",
		})
	}

	return drifts, excluded
}

func describeColumnDiff(mc, lc ColumnSpec) string {
	var parts []string
	if mc.Type != lc.Type {
		parts = append(parts, fmt.Sprintf("type: manifest=%s live=%s", mc.Type, lc.Type))
	}
	if mc.NotNull != lc.NotNull {
		parts = append(parts, fmt.Sprintf("not_null: manifest=%v live=%v", mc.NotNull, lc.NotNull))
	}
	if mc.Default != lc.Default {
		parts = append(parts, fmt.Sprintf("default: manifest=%s live=%s", cmp.Or(mc.Default, "(none)"), cmp.Or(lc.Default, "(none)")))
	}
	if mc.GeneratedExprHash != lc.GeneratedExprHash {
		parts = append(parts, "generated_expr_hash differs")
	}
	if mc.Storage != lc.Storage {
		parts = append(parts, fmt.Sprintf("storage: manifest=%s live=%s", mc.Storage, lc.Storage))
	}
	if mc.Collation != lc.Collation {
		parts = append(parts, fmt.Sprintf("collation: manifest=%s live=%s", cmp.Or(mc.Collation, "(the type's)"), cmp.Or(lc.Collation, "(the type's)")))
	}
	if mc.Statistics != "" && lc.Statistics == "" { // another one than the migration's is the operator's own
		parts = append(parts, fmt.Sprintf("statistics target: manifest=%s live=(default)", mc.Statistics))
	}
	return strings.Join(parts, "; ")
}

func diffIndexes(m Manifest, live LiveSnapshot) []Drift {
	var drifts []Drift
	for name, spec := range m.Indexes {
		liveI, ok := live.Indexes[name]
		if !ok {
			drifts = append(drifts, Drift{
				Class: ClassMissingObject, Severity: SeverityBreaking,
				Object: "index:" + name, Detail: "index missing" + missingIndexAdvice(name, spec, live),
			})
			continue
		}
		// An invalid index of the declared definition is the declared index
		// not in effect (issue #753). One of another definition stays a
		// definition drift whose detail names the state as well: it is not
		// ctx's index, so no advice to drop it.
		inv, invalid := live.InvalidIndexes[name]
		if diff := describeIndexDiff(spec, liveI); diff != "" {
			if def := live.IndexDefs[name]; diff == otherIndexDef && spec.definedAs(sha256Hex(sinceParked(def))) {
				diff += supersededIndex
			} else if diff == otherIndexDef {
				diff += otherIndexAdvice(name, spec, live)
			}
			if invalid {
				diff += "; " + invalidState(inv)
			}
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam,
				Object: "index:" + name, Detail: diff,
			})
		} else if invalid {
			drifts = append(drifts, invalidIndexDrift(name, spec, inv, onHypertable(live, inv.TableName)))
		} else if stmts := setStatistics(quoteIdent(name), spec.Statistics, liveI.Statistics); stmts != "" {
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam,
				Object: "index:" + name, Detail: "the statistics target a migration sets is the default one again, and an ANALYZE goes by it:" + stmts,
			})
		}
	}
	for name := range live.Indexes {
		if _, ok := m.Indexes[name]; !ok {
			// No snapshot exception for indexes — design/03 §4.4 draws the
			// exception exclusively around relkind='r' tables.
			detail := "unknown index not in manifest"
			if inv, invalid := live.InvalidIndexes[name]; invalid {
				// The _ccnew leftover of an aborted REINDEX CONCURRENTLY, for one.
				detail += "; " + invalidState(inv)
			}
			drifts = append(drifts, Drift{
				Class: ClassUnknownObject, Severity: SeverityParam,
				Object: "index:" + name, Detail: detail,
			})
		}
	}
	return drifts
}

// onHypertable reports whether the public table of that bare name
// (InvalidIndex.TableName) is one of the live hypertables.
func onHypertable(live LiveSnapshot, table string) bool {
	for _, h := range live.Hypertables {
		if h == table {
			return true
		}
	}
	return false
}

// otherIndexDef is describeIndexDiff's finding for an index that shares no more
// than the name with the declared one.
const otherIndexDef = "indexdef hash differs"

// supersededIndex is the finding for an index of the backfill's pick as a release
// before migration 212 built it, which ctxd replaces itself.
const supersededIndex = ": the definition of a release before migration 212, on which every statement runs meanwhile. Nothing to rename or build: " +
	"ctxd builds the declared one beside it and puts it in its place, within minutes of a start while contract.build_indexes is on (docs/operations.md, \"Migration 212\")"

// besideSuffix names the declared index while it is built beside the one that
// has its name.
const besideSuffix = "_declared"

// otherIndexAdvice says how the index that stands under the name differs from the
// declared one, and what puts that in its place: it is built beside the other,
// which serves and, a unique one, refuses until the swap. A build that failed
// leaves its index INVALID, and the swap is one statement that then refuses:
// pasted into psql it runs whatever became of the one before it. It gives up on
// a lock it does not get, since everybody who comes to the table meanwhile
// queues behind it. An index a migration does not build by its name comes with a
// primary key, a unique constraint or a hypertable; what a change of those takes
// depends on what refers to them, so for one there is no statement to give.
//
// The statements stand together, each with its semicolon and nothing between them
// that is not SQL: they are pasted as they are.
func otherIndexAdvice(name string, spec IndexSpec, live LiveSnapshot) string {
	s := fmt.Sprintf(": another definition has the name, and the statements that read the declared one run without it. Declared: %s. Live: %s. ", spec.Def, live.IndexDefs[name])
	file := migrationBuilding(name)
	head, on, ok := strings.Cut(spec.Def, " "+quoteIdent(name)+" ON ")
	if file == "" || !ok {
		return s + "It comes with a primary key, a unique constraint or a hypertable, so what puts it right is a change of the table"
	}
	beside := quoteIdent(name + besideSuffix)
	build, chunks, undo := head+" "+beside+" ON "+on, "", "DROP INDEX CONCURRENTLY public."+beside+";"
	table, _, _ := strings.Cut(strings.TrimPrefix(on, "public."), " ")
	if onHypertable(live, table) {
		build, chunks, undo = chunkwiseBuild(build), " "+hypertableBuild, bounded("DROP INDEX public."+beside)
	} else {
		build = concurrentBuild(build) + ";"
	}
	undo = strings.ReplaceAll(undo, "'", "''") // it stands in the text of an exception
	return s + uniqueBuild(build) + fmt.Sprintf("Build the declared one beside it, then swap the two: %[1]s%[5]s "+
		briefly("IF NOT (SELECT indisvalid FROM pg_index WHERE indexrelid = 'public.%[3]s'::regclass) THEN "+
			"RAISE EXCEPTION 'the build of %[3]s did not come about. %[6]s Then build it again'; END IF; "+
			"DROP INDEX IF EXISTS public.%[2]s; ALTER INDEX public.%[3]s RENAME TO %[2]s;")+" "+
		"The swap drops the other index, whose definition is the live one above. It needs the table to itself for a moment (ACCESS EXCLUSIVE): "+
		"behind a transaction that has read the table it ends at the lock_timeout, whose 200ms are an example, with nothing changed, and is run again by itself. "+
		"Where a constraint holds the other index PostgreSQL refuses the swap. Drop the constraint, which has the same name: %[8]s Then run the swap again.%[7]s The migration that builds it: %[4]s",
		build, quoteIdent(name), beside, file, setStatistics(beside, spec.Statistics, nil), undo, chunks,
		briefly("ALTER TABLE "+tableOf(live.IndexDefs[name])+" DROP CONSTRAINT "+quoteIdent(name)+";"))
}

// tableOf is the table of an index, as its definition names it.
func tableOf(def string) string {
	_, on, _ := strings.Cut(def, " ON ")
	table, _, _ := strings.Cut(on, " USING ")
	return table
}

// missingIndexAdvice is the build of a declared index that is not there: ctxd
// builds some of them itself (contract.build_indexes) and the others not. "" for
// one that no migration builds by its name (otherIndexAdvice).
func missingIndexAdvice(name string, spec IndexSpec, live LiveSnapshot) string {
	file := migrationBuilding(name)
	if file == "" {
		return ""
	}
	_, on, _ := strings.Cut(spec.Def, " ON public.")
	table, _, _ := strings.Cut(on, " ")
	build, chunks := concurrentBuild(spec.Def)+";", ""
	if onHypertable(live, table) {
		build, chunks = chunkwiseBuild(spec.Def), " "+hypertableBuild
	}
	return ". " + uniqueBuild(build) + "Build it: " + build + setStatistics(quoteIdent(name), spec.Statistics, nil) + " The migration that builds it: " + file + "." + chunks
}

// setStatistics are the statements that give an index the statistics targets
// want, by the number of its column, that have lacks: what a migration sets on an
// index once it is built, so no definition shows it and no build brings it. A
// target of the operator's own is no finding.
func setStatistics(index string, want, have map[string]string) string {
	var stmts strings.Builder
	for _, column := range slices.Sorted(maps.Keys(want)) {
		if have[column] == "" {
			fmt.Fprintf(&stmts, " ALTER INDEX public.%s ALTER COLUMN %s SET STATISTICS %s;", index, column, want[column])
		}
	}
	return stmts.String()
}

func describeIndexDiff(spec, liveI IndexSpec) string {
	var parts []string
	// Reloptions compared field-by-field FIRST so a pure parameter change
	// (ef_construction 128 vs 64) reads as "ef_construction: manifest=128
	// live=64" instead of an opaque "hash mismatch" (design/03 §4.3).
	keys := map[string]bool{}
	for k := range spec.RelOptions {
		keys[k] = true
	}
	for k := range liveI.RelOptions {
		keys[k] = true
	}
	sortedKeys := make([]string, 0, len(keys))
	for k := range keys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)
	for _, k := range sortedKeys {
		mv, mok := spec.RelOptions[k]
		lv, lok := liveI.RelOptions[k]
		if mv != lv || mok != lok {
			parts = append(parts, fmt.Sprintf("reloptions %s: manifest=%s live=%s", k, mv, lv))
		}
	}
	// An index that differs in more than its parameters is another one, whatever
	// they are. (Without them it can be the declared one as a restore reads.)
	plain := storageParamsRe.ReplaceAllString(liveI.Def, "")
	beyond := plain != storageParamsRe.ReplaceAllString(spec.Def, "") && !spec.definedAs(sha256Hex(plain))
	if !spec.definedAs(liveI.DefHash) && (len(parts) == 0 || beyond) {
		return otherIndexDef
	}
	return strings.Join(parts, "; ")
}

func diffFunctions(m Manifest, live LiveSnapshot) []Drift {
	var drifts []Drift
	for key, spec := range m.Functions {
		liveF, ok := live.Functions[key]
		if !ok {
			drifts = append(drifts, Drift{
				Class: ClassMissingObject, Severity: SeverityBreaking,
				Object: "function:" + key, Detail: "function missing",
			})
			continue
		}
		if spec.SrcHash != liveF.SrcHash {
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam,
				Object: "function:" + key, Detail: "function body hash differs",
			})
		}
	}
	for key := range live.Functions {
		if _, ok := m.Functions[key]; !ok {
			// Active code, no snapshot exception (design/03 §4.4).
			drifts = append(drifts, Drift{
				Class: ClassUnknownActiveObject, Severity: SeverityBreaking,
				Object: "function:" + key, Detail: "unknown function not in manifest",
			})
		}
	}
	for _, key := range live.Aggregates {
		drifts = append(drifts, Drift{
			Class: ClassUnknownActiveObject, Severity: SeverityBreaking,
			Object: "aggregate:" + key, Detail: "aggregate present, contract expects none",
		})
	}
	return drifts
}

func diffTriggers(m Manifest, live LiveSnapshot) []Drift {
	var drifts []Drift
	for key, spec := range m.Triggers {
		liveT, ok := live.Triggers[key]
		if !ok {
			drifts = append(drifts, Drift{
				Class: ClassMissingObject, Severity: SeverityBreaking,
				Object: "trigger:" + key, Detail: "trigger missing",
			})
			continue
		}
		// The same rule as for indexes: inactive_object is the declared
		// definition not in effect (issue #753).
		enabled, inactive := live.InactiveTriggers[key]
		if !spec.definedAs(liveT.DefHash) {
			detail := "trigger definition hash differs"
			if inactive {
				detail += "; does not fire in a session of ctx (tgenabled=" + enabled + ")"
			}
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam,
				Object: "trigger:" + key, Detail: detail,
			})
		} else if inactive {
			drifts = append(drifts, inactiveTriggerDrift(key, enabled))
		}
	}
	for key := range live.Triggers {
		if _, ok := m.Triggers[key]; !ok {
			drifts = append(drifts, Drift{
				Class: ClassUnknownActiveObject, Severity: SeverityBreaking,
				Object: "trigger:" + key, Detail: "unknown trigger not in manifest",
			})
		}
	}
	return drifts
}

func diffRules(m Manifest, live LiveSnapshot) []Drift {
	var drifts []Drift
	for key, spec := range m.Rules {
		liveR, ok := live.Rules[key]
		if !ok {
			drifts = append(drifts, Drift{
				Class: ClassMissingObject, Severity: SeverityBreaking,
				Object: "rule:" + key, Detail: "rule missing",
			})
			continue
		}
		if spec.DefHash != liveR.DefHash {
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam,
				Object: "rule:" + key, Detail: "rule definition hash differs",
			})
		}
	}
	for key := range live.Rules {
		if _, ok := m.Rules[key]; !ok {
			drifts = append(drifts, Drift{
				Class: ClassUnknownActiveObject, Severity: SeverityBreaking,
				Object: "rule:" + key, Detail: "unknown rule not in manifest",
			})
		}
	}
	return drifts
}

// diffPolicies: the Manifest never declares policies (design/03 §4.3 —
// expected empty unconditionally), so every live policy is unconditionally
// unknown_active_object; there is no manifest-side missing_object branch.
func diffPolicies(live LiveSnapshot) []Drift {
	var drifts []Drift
	for _, name := range live.Policies {
		drifts = append(drifts, Drift{
			Class: ClassUnknownActiveObject, Severity: SeverityBreaking,
			Object: "policy:" + name, Detail: "policy present, contract expects none",
		})
	}
	return drifts
}

// diffHypertables compares hypertable-conversion status for tables that
// otherwise exist as declared tables on both sides. It never overlaps with
// diffTables' missing/unknown-table findings, which cover column-level
// existence; hypertable-ness is an orthogonal property of an existing
// table (like row_security), so a mismatch is definition_drift, not
// missing/unknown_object.
func diffHypertables(m Manifest, live LiveSnapshot) []Drift {
	var drifts []Drift
	mSet := map[string]bool{}
	for _, n := range m.Hypertables {
		mSet[n] = true
	}
	lSet := map[string]bool{}
	for _, n := range live.Hypertables {
		lSet[n] = true
	}
	for n := range mSet {
		if !lSet[n] {
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam,
				Object: "table:" + n, Detail: "hypertable: manifest=expected live=not-converted",
			})
		}
	}
	for n := range lSet {
		if !mSet[n] {
			drifts = append(drifts, Drift{
				Class: ClassDefinitionDrift, Severity: SeverityParam,
				Object: "table:" + n, Detail: "hypertable: manifest=not-expected live=converted",
			})
		}
	}
	return drifts
}
