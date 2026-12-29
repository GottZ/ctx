// Package schemacontract is the Clean-Room schema-contract checker
// (Evokoa-Clean-Room design/03-contract-observability.md, W03-2/W03-3). It
// carries a generated, embedded expectation of the live Postgres schema
// (Manifest), introspects the real catalog into the same canonical shape
// (LiveSnapshot), and produces a bidirectional, severity-classed diff
// (Drift/Report).
//
// Since W03-3 this package owns its own boot-callable surface:
// RunCheckSingleFlight (Check + the §4.4 env-dominant contract.mode
// resolution + the process-wide Report holder, single-flight guarded)
// is what cmd/ctxd's schemaContractBoot and periodic re-check ticker call —
// this package deliberately stays free of internal/config/internal/settings
// even so (mode.go reads os.Getenv + context_settings directly), so the
// enforce/os.Exit DECISION and the boot-time LOUD logging stay in cmd/ctxd,
// the only place entitled to end the process. No API/CLI surface yet
// (W03-4).
package schemacontract

import "time"

// Severity is the fail-closed classification of a Drift (design/03 §4.4):
// breaking stops an enforce-mode boot, param never does.
type Severity string

const (
	SeverityBreaking Severity = "breaking"
	SeverityParam    Severity = "param"
)

// DriftClass names the kind of bidirectional diff finding (design/03 §4.4).
type DriftClass string

const (
	// ClassMissingObject: declared in the Manifest, absent from the live
	// catalog (table, column, index, function, trigger, rule, hypertable,
	// extension). Always breaking, a constraint apart (param, diffConstraints).
	ClassMissingObject DriftClass = "missing_object"
	// ClassUnknownObject: present live, not declared — passive/structural
	// object (table, column, index, constraint), or a right of PUBLIC on a
	// table of ctx. Always param. The *_snapshot_*
	// exception (Diff, tables only) removes matching hand-added tables from
	// this class entirely (counted separately, never silently).
	ClassUnknownObject DriftClass = "unknown_object"
	// ClassUnknownActiveObject: present live, not declared — active code in
	// the write path (trigger, function, aggregate, rule, policy). Always
	// breaking.
	// The *_snapshot_* exception never applies here (design/03 §4.4).
	ClassUnknownActiveObject DriftClass = "unknown_active_object"
	// ClassDefinitionDrift: present in both, definitions differ (indexdef,
	// reloptions, function src hash, GENERATED expr, trigger def, constraint). Param,
	// EXCEPT a row-security flip on a declared table, which is breaking
	// (design/03 §4.3/§4.4).
	ClassDefinitionDrift DriftClass = "definition_drift"
	// ClassMigrationIntegrity: checksum mismatch or version gap between the
	// embedded migration chain and _migrations. Always breaking.
	ClassMigrationIntegrity DriftClass = "migration_integrity"
	// ClassGucProbeFailed: the library-load + set_config + pg_settings
	// three-step probe (design/03 §4.3) could not confirm a GUC the
	// contract functions depend on. Always breaking.
	ClassGucProbeFailed DriftClass = "guc_probe_failed"
	// ClassExtensionVersion: an installed extension is below the Manifest's
	// declared minimum. Always breaking.
	ClassExtensionVersion DriftClass = "extension_version"
	// ClassModeSourceDBOff: reserved for W03-3 (contract.mode=off written
	// from the DB is not honored). Not emitted by this package's Check —
	// no settings wiring exists yet in W03-2.
	ClassModeSourceDBOff DriftClass = "mode_source_db_off"
	// ClassInactiveObject: declared, present with the declared definition,
	// and not in effect (issue #753). An index PostgreSQL does not use
	// (indisvalid false): breaking like a missing index when nothing builds
	// it (the leftover of an aborted CREATE INDEX CONCURRENTLY), param while a
	// build of it runs, so a boot in mode enforce during the build starts. A
	// trigger that does not fire in an ordinary session (tgenabled D or R):
	// breaking like a missing trigger. A not-null, CHECK or foreign-key
	// constraint that is NOT VALID: param like a missing one.
	ClassInactiveObject DriftClass = "inactive_object"
	// ClassRollbackAnchor: an object the confirm of a re-embed migration left
	// for its rollback is gone, INVALID or another one before the cleanup
	// (issue #693, anchor.go). Param: nothing that serves reads the anchor, so
	// a boot in mode enforce starts — a refused start would add an outage to a
	// way back that is lost already —, and /health says attention, since the
	// operator counts on that way back until the cleanup.
	ClassRollbackAnchor DriftClass = "rollback_anchor"
	// ClassTextEncoding: the server converts the text this process sends
	// (issue #619, encoding.go), so what it stores is not the UTF-8 the
	// binary hashes. Param: every read and most writes work. Where the
	// conversion also keeps the check from reading the schema, the report is
	// unchecked beside it, which ends a boot in mode enforce as ever.
	ClassTextEncoding DriftClass = "text_encoding"
	// ClassSessionSetting: a setting of ctx's sessions under which its own
	// statements do something else (checkSessionSettings). The contract reads the
	// schema under settings of its own and finds the definitions as declared, so
	// it is this finding that says so. Param: most reads and writes work.
	ClassSessionSetting DriftClass = "session_setting"
	// ClassUndeclaredExtension: an extension is installed that the Manifest
	// does not declare. The class of a Note, never of a Drift: operators
	// install extensions on purpose, pg_stat_statements for one. What it
	// brings to public is no drift either (ofExtension).
	ClassUndeclaredExtension DriftClass = "undeclared_extension"
	// ClassUndeclaredEventTrigger: an event trigger of no extension the
	// Manifest declares. The class of a Note (undeclaredEventTriggers).
	ClassUndeclaredEventTrigger DriftClass = "undeclared_event_trigger"
	// ClassUndeclaredConstraint: a foreign key of a table that is not ctx's onto
	// one that is, or a key a migration left to the operator. The class of a
	// Note; a constraint on a table of ctx is ClassUnknownObject.
	ClassUndeclaredConstraint DriftClass = "undeclared_constraint"
	// ClassUndeclaredGrant: a role that is neither the owner nor ctx's own holds
	// rights on tables of ctx. The class of a Note; rights of PUBLIC are
	// ClassUnknownObject (diffGrants).
	ClassUndeclaredGrant DriftClass = "undeclared_grant"
)

// Drift is a single finding of the bidirectional diff.
type Drift struct {
	Class    DriftClass `json:"class"`
	Severity Severity   `json:"severity"`
	Object   string     `json:"object"` // e.g. "index:idx_embedding_hnsw", "table:context_blocks.embed_status"
	Detail   string     `json:"detail"` // e.g. "reloptions ef_construction: manifest=128 live=64"
}

// Note is a finding that is no drift: it is named in the Report and changes
// neither its Status nor /health, and no boot ends for it.
type Note struct {
	Class  DriftClass `json:"class"`
	Object string     `json:"object"` // e.g. "extension:pageinspect"
	Detail string     `json:"detail"`
}

// Report status values (design/03 §4.1/§4.6). "off" is a W03-3
// health-aggregation concept built on top of Report, not a Status this
// package's Check ever assigns.
const (
	StatusOK        = "ok"
	StatusDrift     = "drift"
	StatusUnchecked = "unchecked"
)

// DefaultMode/DefaultModeSource are the static placeholders Check writes
// into Report.Mode/ModeSource until W03-3 wires contract.mode through
// settings (design/03 §4.4 default is "warn"; source "default" mirrors the
// resolution-order fallback documented there).
const (
	DefaultMode       = "warn"
	DefaultModeSource = "default"
)

// Report is the outcome of one Check call (design/03 §4.1 — VERBINDLICH
// struct shape). Mode/ModeSource are wire-shape placeholders in W03-2 (see
// package doc); real resolution lands in W03-3.
type Report struct {
	Status    string    `json:"status"` // ok | drift | unchecked
	CheckedAt time.Time `json:"checked_at"`
	// AgeSeconds: how long ago the check ended, for a stored report (LatestReport);
	// CheckedAt is its begin.
	AgeSeconds int64 `json:"age_seconds"`
	// Stale: why a stored report that a check once made counts as unchecked now
	// (LatestReport); its other fields are what that check found.
	Stale                  string  `json:"stale,omitempty"`
	ManifestMax            int     `json:"manifest_max"`
	LiveMax                int     `json:"live_max"`
	Mode                   string  `json:"mode"`
	ModeSource             string  `json:"mode_source"`
	ExcludedSnapshotTables int     `json:"excluded_snapshot_tables"`
	Drifts                 []Drift `json:"drifts"`
	// Notes are the findings that are no drift; Status can be ok with them.
	// nil when there are none, and when the check could not run.
	Notes []Note `json:"notes"`
	// RollbackAnchor names the objects a confirmed re-embed migration keeps
	// for its rollback until its cleanup (issue #693). They are expected: no
	// entry of Drifts, and Status can be ok with them. nil when no confirmed
	// migration waits for its cleanup, and when the check could not run.
	RollbackAnchor *AnchorReport `json:"rollback_anchor"`

	// read is when the check had read the schema, its end, by a clock that nobody
	// sets; took before it the check began. The zero time for a report that none
	// made.
	read time.Time
	// took is how long the check ran, tookBefore how long the one before it did; 0
	// without one.
	took, tookBefore time.Duration
}

// GeneratedAgainst records the provenance of a generated Manifest
// (design/03 §4.9): which migration chain built it, against which Postgres
// major version and image. Check compares PGMajor against the live server
// and reports unchecked (never a schema drift) on a major mismatch, because
// pg_get_functiondef/pg_get_expr deparse can differ across majors.
type GeneratedAgainst struct {
	MigrationMax   int `json:"migration_max"`
	MigrationCount int `json:"migration_count"`
	// MigrationChainSHA256 names the migration chain the generator ran: the
	// sha256 of the `sha256sum` listing of every go/migrations/*.sql in byte
	// order of the names, whose per-file hashes are the checksums the runner
	// records in _migrations. Any byte change of a migration changes it, a schema-neutral
	// edit included, so a regenerated manifest always differs from a stale
	// one. Nothing at runtime reads it — Check, the boot check and the API
	// compare the schema — the pre-commit hook (Gate 3) and
	// TestManifestNamesTheMigrationChain compare it with the chain beside the
	// manifest (issue #397).
	MigrationChainSHA256 string `json:"migration_chain_sha256"`
	PGMajor              int    `json:"pg_major"`
	Image                string `json:"image"`
}

// ExtSpec is the Manifest's expectation for one extension: a minimum
// version (design/03 E-03-3 — minimum-pin, not exact-pin, so a routine
// image bump never bricks an enforce boot).
type ExtSpec struct {
	MinVersion string `json:"min_version"`
}

// ColumnSpec is one column of a TableSpec.
type ColumnSpec struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	NotNull bool   `json:"not_null"`
	// Default is the deparsed DEFAULT expression, empty for a column without one:
	// what a write of ctx that leaves the column out stores.
	Default string `json:"default,omitempty"`
	// GeneratedExprHash is sha256(hex) of the deparsed GENERATED expression
	// (pg_get_expr(adbin, adrelid)), empty for ordinary columns.
	GeneratedExprHash string `json:"generated_expr_hash,omitempty"`
	// Storage is the raw pg_attribute.attstorage code (p/e/m/x).
	Storage string `json:"storage"`
	// Collation is the column's where it is not its type's.
	Collation string `json:"collation,omitempty"`
	// Statistics is the statistics target of the column where it has one of its
	// own: in the Manifest, one a migration sets.
	Statistics string `json:"statistics,omitempty"`
}

// TableSpec is one table's expected columns and row-security posture.
// RowSecurity is expected false for every table in v1 (design/03 §4.3 — no
// contract table declares RLS today; a flip is definition_drift/breaking).
type TableSpec struct {
	Columns     []ColumnSpec `json:"columns"`
	RowSecurity bool         `json:"row_security"`
	Unlogged    bool         `json:"unlogged,omitempty"`
}

// IndexSpec is one index's normalized definition hash and reloptions.
// RelOptions is kept as its own map (not folded into DefHash) so a drift
// report can say "ef_construction: manifest=128 live=64" instead of just
// "hash mismatch" (design/03 §4.3).
type IndexSpec struct {
	DefHash string `json:"def_hash"`
	// Def is the definition as text, the operatorParams included: what a finding
	// shows beside the live one, and the statement that builds the index.
	Def        string            `json:"def"`
	RelOptions map[string]string `json:"rel_options,omitempty"`
	// Statistics are the statistics targets of its columns that have one of their
	// own, by the column's number. pg_get_indexdef does not show them.
	Statistics map[string]string `json:"statistics,omitempty"`
	// RestoreHash is the hash of the definition a restore makes of this
	// index where it differs from DefHash (issue #666, point 6): pg_dump
	// writes pg_get_indexdef, pg_restore parses that text again, and
	// PostgreSQL deparses some definitions differently the second time (an
	// IN list over a varchar column: the array cast moves into its
	// elements). Set by the generator from a second deparse; a live hash
	// equal to either is the declared index. Empty: both deparses agree.
	RestoreHash string `json:"restore_hash,omitempty"`
}

// definedAs reports whether a live index definition hash is the declared
// definition: as the migrations build it, or as a restore of it reads.
func (s IndexSpec) definedAs(liveHash string) bool {
	return liveHash == s.DefHash || (s.RestoreHash != "" && liveHash == s.RestoreHash)
}

// FuncSpec is one function's pg_get_functiondef hash. Keyed by
// "proname(identity_arguments)" so overloaded/generational signatures
// (ctx_rrf Gen14 vs Gen15) are distinct manifest entries.
type FuncSpec struct {
	SrcHash string `json:"src_hash"`
}

// TriggerSpec is one trigger's pg_get_triggerdef hash. Keyed by
// "table.trigger".
type TriggerSpec struct {
	DefHash string `json:"def_hash"`
	// RestoreHash as in IndexSpec (issue #666, point 6): a WHEN clause of a
	// row comparison (ROW(...) IS DISTINCT FROM ROW(...)) is stored as nested
	// ORs and deparsed with their parentheses; parsed again, the ORs are one
	// flat list.
	RestoreHash string `json:"restore_hash,omitempty"`
}

// definedAs as IndexSpec.definedAs.
func (s TriggerSpec) definedAs(liveHash string) bool {
	return liveHash == s.DefHash || (s.RestoreHash != "" && liveHash == s.RestoreHash)
}

// ConstraintSpec is one CHECK or foreign-key constraint's pg_get_constraintdef
// hash (introspectConstraints). Keyed by "table.constraint".
type ConstraintSpec struct {
	DefHash string `json:"def_hash"`
	// NotValid: enforced and NOT VALID. In the Manifest, the constraint a
	// migration leaves so (144); that one may be validated and is the same.
	NotValid bool `json:"not_valid,omitempty"`
	// RestoreHash as in IndexSpec (issue #666, point 6): an IN list over a
	// varchar column.
	RestoreHash string `json:"restore_hash,omitempty"`
}

// definedAs as IndexSpec.definedAs.
func (s ConstraintSpec) definedAs(liveHash string) bool {
	return liveHash == s.DefHash || (s.RestoreHash != "" && liveHash == s.RestoreHash)
}

// RuleSpec is one rewrite rule's definition hash. Keyed by "table.rulename".
// The Manifest is expected to declare none in v1 (design/03 §4.3).
type RuleSpec struct {
	DefHash string `json:"def_hash"`
}

// GucProbe is one entry of the library-load + set_config + pg_settings
// three-step probe (design/03 §4.3) — the exact GUC name and value the
// contract functions depend on at runtime (e.g. hnsw.iterative_scan /
// relaxed_order, 073_rrf_policy_params.sql:100).
type GucProbe struct {
	Name       string `json:"name"`
	ProbeValue string `json:"probe_value"`
}

// Manifest is the eingebettete Erwartungs-Stand, generated against a fresh
// migration chain (design/03 §4.1 — VERBINDLICH struct shape). All maps are
// keyed by object name (see each Spec type's doc for the exact key shape).
type Manifest struct {
	ManifestVersion  int                       `json:"manifest_version"`
	GeneratedAgainst GeneratedAgainst          `json:"generated_against"`
	Extensions       map[string]ExtSpec        `json:"extensions"`
	Tables           map[string]TableSpec      `json:"tables"`
	Indexes          map[string]IndexSpec      `json:"indexes"`
	Constraints      map[string]ConstraintSpec `json:"constraints"`
	Functions        map[string]FuncSpec       `json:"functions"`
	Triggers         map[string]TriggerSpec    `json:"triggers"`
	Rules            map[string]RuleSpec       `json:"rules"`
	Hypertables      []string                  `json:"hypertables"`
	GucProbes        []GucProbe                `json:"guc_probes"`
}

// LiveExtension is one introspected extension's installed version.
type LiveExtension struct {
	Version string
}

// LiveSnapshot is the live catalog read into the same canonical shape as
// Manifest (design/03 §4.1 doc: "Introspect ... liest den Live-Katalog in
// dieselbe kanonische Form wie das Manifest"). Its shape is this package's
// own (not pinned by design/03 §4.1, which only pins Manifest/Drift/Report)
// — Policies has no Manifest counterpart because the contract expects zero
// policies unconditionally (design/03 §4.3: "Manifest erwartet ... leer");
// any live policy is unconditionally unknown_active_object.
type LiveSnapshot struct {
	Extensions  map[string]LiveExtension
	Tables      map[string]TableSpec
	Indexes     map[string]IndexSpec
	Functions   map[string]FuncSpec
	Triggers    map[string]TriggerSpec
	Rules       map[string]RuleSpec
	Hypertables []string
	// Policies are fully qualified "table.polname" identifiers of every
	// pg_policy row on a public table. Always unknown_active_object.
	Policies []string
	// Aggregates are the "proname(identity_arguments)" of every aggregate of
	// public that belongs to no extension. The contract expects none, as it
	// expects no policy: always unknown_active_object.
	Aggregates []string
	// Constraints are the CHECK and foreign-key constraints of ctx's tables,
	// ConstraintDefs their normalized definitions, both keyed
	// "table.constraint".
	Constraints    map[string]ConstraintSpec
	ConstraintDefs map[string]string
	// References are the foreign keys onto ctx's tables, those of ctx's own
	// tables included.
	References []Reference
	// EventTriggers and Grants: the Manifest declares none, as no migration
	// creates one.
	EventTriggers []EventTrigger
	Grants        []Grant
	// Heirs are the tables of other schemas that inherit from a table of ctx.
	Heirs []Heir
	// ForeignKeysOff: the tables of ctx on which the triggers of ctx's foreign
	// keys do not fire.
	ForeignKeysOff []ForeignKeysOff
	// Publications are those that make PostgreSQL refuse writes of ctx.
	Publications []Publication
	// TablesOfExtension: the tables of ctx that an extension has taken in, and
	// its own that inherit from one of ctx's, with its name; nil when there are
	// none.
	TablesOfExtension map[string]string
	// IndexDefs is the normalized pg_get_indexdef of every index of Indexes,
	// less the operatorParams: the text their DefHash is taken from, which the
	// comparison of a rollback anchor needs (anchor.go).
	IndexDefs map[string]string
	// PGMajor is the live server's major version (server_version_num / 10000).
	PGMajor int

	// The objects of the maps above that PostgreSQL holds but does not apply
	// (issue #753); the maps above list them all the same, with their
	// definitions. Nil when there are none.
	//
	// InvalidIndexes: the indexes with indisvalid false, keyed like Indexes.
	InvalidIndexes map[string]InvalidIndex
	// InactiveTriggers: the triggers that do not fire in a session of
	// session_replication_role origin (ctx's sessions), keyed like Triggers,
	// with their pg_trigger.tgenabled ("D" or "R").
	InactiveTriggers map[string]string
	// UnvalidatedNotNull: "table.column" of the columns whose not-null
	// constraint is NOT VALID, with the constraint's name. PostgreSQL 18 sets
	// attnotnull for such a column, so Tables reads it as not null.
	UnvalidatedNotNull map[string]string
}

// Reference is a foreign key onto a table of ctx.
type Reference struct {
	// Table has the key: a bare name in public, else schema-qualified.
	Table, Name string
	// To is the table of ctx it refers to.
	To  string
	Def string
}

// Heir is a table that inherits from Parent, a table of ctx (Direct) or another
// heir of one; both schema-qualified and quoted.
type Heir struct {
	Name, Parent string
	Direct       bool
}

// ForeignKeysOff are the declared foreign keys ("table.constraint") with a trigger on Table
// that does not fire in a session of ctx, and those triggers, quoted.
type ForeignKeysOff struct {
	Table                 string
	Constraints, Triggers []string
}

// Publication is one that publishes updates or deletes of Tables, which have no
// replica identity it can send, so that PostgreSQL refuses them.
type Publication struct {
	Name   string
	Tables []string
	// Identities: the replica identity for each of Tables, DEFAULT where a primary
	// key is there to be it.
	Identities []string
	// Generated is the publication, quoted, when one of Tables has to be FULL and
	// has a generated column that is not published; else "".
	Generated string
}

// EventTrigger is one row of pg_event_trigger.
type EventTrigger struct {
	Name, Event string
	Tags        string // evttags, "" for every statement of the event
	Enabled     string // evtenabled, the letters of tgenabled: O, A, R, D
	Function    string
	Extension   string // the extension it is a member of, or ""
}

// Grant is a right on a public table held by neither its owner nor the role of
// the check's session.
type Grant struct {
	Table     string
	Role      string // publicRole, or the role quoted as PostgreSQL quotes it
	Privilege string // "SELECT", or "SELECT (content, title)" on columns
}

// InvalidIndex is what the catalog says about an index with indisvalid false.
type InvalidIndex struct {
	// OID is the index's pg_class OID: which index a read saw under its name,
	// so that a later read can tell it from one built again under the same
	// name (issue #761).
	OID uint32
	// Table is the indexed relation, schema-qualified and quoted as
	// PostgreSQL quotes it; TableName is its bare name in public.
	Table     string
	TableName string
	// Def is pg_get_indexdef: the statement that builds it again.
	Def string
	// Ready is pg_index.indisready: every write maintains the index, which
	// no read uses.
	Ready bool
	// Building: a CREATE INDEX or REINDEX may be building it right now, or a
	// build's last step has not committed yet.
	Building bool
	// Build names it: "<command>, phase <phase>" from
	// pg_stat_progress_create_index, the transaction whose update of the
	// index's pg_index row has not committed yet, or "" when the progress
	// row belongs to a role whose target this role cannot read (no
	// pg_read_all_stats) and holds or awaits a lock on the index or Table.
	Build string
}
