package schemacontract

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// The rollback anchor of issue #693 without a database: a store right after
// the confirm of migration "m-1", whose anchor is two columns and one index.

const (
	anchorDefDeclared = "CREATE INDEX idx_pending ON public.context_blocks USING btree (created_at) WHERE (embedding IS NULL)"
	anchorDefLeft     = "CREATE INDEX idx_pending_old ON public.context_blocks USING btree (created_at) WHERE (embedding_old IS NULL)"
)

func anchorManifest() Manifest {
	return Manifest{
		Tables: map[string]TableSpec{"context_blocks": {Columns: []ColumnSpec{
			{Name: "embedding", Type: "vector(1024)", Storage: "e"}, {Name: "embed_model", Type: "text", Storage: "x"}}}},
		Indexes: map[string]IndexSpec{"idx_pending": {DefHash: sha256Hex(anchorDefDeclared)}},
	}
}

func anchorLive() LiveSnapshot {
	return LiveSnapshot{
		Tables: map[string]TableSpec{"context_blocks": {Columns: []ColumnSpec{
			{Name: "embedding_old", Type: "vector(1024)", Storage: "e"}, {Name: "embed_model_old", Type: "text", Storage: "x"},
			{Name: "embedding", Type: "vector(1024)", Storage: "e"}, {Name: "embed_model", Type: "text", Storage: "x"}}}},
		Indexes: map[string]IndexSpec{
			"idx_pending":     {DefHash: sha256Hex(anchorDefDeclared)},
			"idx_pending_old": {DefHash: sha256Hex(anchorDefLeft)},
		},
		IndexDefs: map[string]string{"idx_pending": anchorDefDeclared, "idx_pending_old": anchorDefLeft},
	}
}

func anchorRecord() *RollbackAnchor {
	return &RollbackAnchor{
		Columns: []AnchorObject{{Name: "embedding_old", Of: "embedding"}, {Name: "embed_model_old", Of: "embed_model"}},
		Indexes: []AnchorObject{{Name: "idx_pending_old", Of: "idx_pending", Definition: anchorDefLeft}},
	}
}

// setIndex replaces the definition of the live index name.
func setIndex(live LiveSnapshot, name, def string) {
	live.IndexDefs[name] = def
	live.Indexes[name] = IndexSpec{DefHash: sha256Hex(def)}
}

// addAgain drops the column name of the live context_blocks and adds it again,
// behind every other one.
func addAgain(live LiveSnapshot, name string) {
	t := live.Tables["context_blocks"]
	i := columnAt(t, name)
	c := t.Columns[i]
	t.Columns = append(slices.Delete(t.Columns, i, i+1), c)
	live.Tables["context_blocks"] = t
}

// onBothColumns declares and records an index that names both columns of the
// pair, and builds the anchor's one on embedding_old and embed_model.
func onBothColumns(m *Manifest, live *LiveSnapshot, c *confirmedMigration) {
	def := func(name, vector, model string) string {
		return "CREATE INDEX " + name + " ON public.context_blocks USING btree (created_at) WHERE ((" + vector + " IS NULL) AND (" + model + " IS NULL))"
	}
	m.Indexes["idx_pending"] = IndexSpec{DefHash: sha256Hex(def("idx_pending", "embedding", "embed_model"))}
	setIndex(*live, "idx_pending", def("idx_pending", "embedding", "embed_model"))
	setIndex(*live, "idx_pending_old", def("idx_pending_old", "embedding_old", "embed_model"))
	c.anchor.Indexes[0].Definition = def("idx_pending_old", "embedding_old", "embed_model_old")
}

func TestFoldRollbackAnchor(t *testing.T) {
	whole := []string{"index:idx_pending_old", "table:context_blocks.embed_model_old", "table:context_blocks.embedding_old"}
	cleaned := time.Now()
	// PostgreSQL's wording of the index after a dump and a restore.
	const restored = "CREATE INDEX idx_pending_old ON public.context_blocks USING btree (created_at) WHERE ((embedding_old IS NULL))"

	for _, c := range []struct {
		name string
		// change alters the store, the manifest or the record of the case.
		change func(m *Manifest, live *LiveSnapshot, c *confirmedMigration)
		// drifts as "class object"; expected are the anchor's objects, nil for
		// no anchor in the report.
		drifts   []string
		expected []string
		detail   string
	}{
		{name: "whole", expected: whole},
		{name: "no confirmed migration",
			change: func(_ *Manifest, _ *LiveSnapshot, c *confirmedMigration) { c.id = "" },
			drifts: []string{"unknown_object index:idx_pending_old", "unknown_object table:context_blocks.embed_model_old", "unknown_object table:context_blocks.embedding_old"}},
		{name: "cleaned up",
			change: func(_ *Manifest, _ *LiveSnapshot, c *confirmedMigration) { c.anchor.CleanedUpAt = &cleaned },
			drifts: []string{"unknown_object index:idx_pending_old", "unknown_object table:context_blocks.embed_model_old", "unknown_object table:context_blocks.embedding_old"}},
		{name: "an index the confirm did not leave",
			change:   func(_ *Manifest, _ *LiveSnapshot, c *confirmedMigration) { c.anchor.Indexes = nil },
			drifts:   []string{"unknown_object index:idx_pending_old"},
			expected: whole[1:]},
		{name: "a release after the confirm declares the index otherwise",
			change: func(m *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				const def = "CREATE INDEX idx_pending ON public.context_blocks USING btree (created_at, id) WHERE (embedding IS NULL)"
				m.Indexes["idx_pending"] = IndexSpec{DefHash: sha256Hex(def)}
				setIndex(*live, "idx_pending", def)
			},
			expected: whole},
		{name: "restored from a dump",
			change: func(m *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				spec := m.Indexes["idx_pending"]
				spec.RestoreHash = sha256Hex("CREATE INDEX idx_pending ON public.context_blocks USING btree (created_at) WHERE ((embedding IS NULL))")
				m.Indexes["idx_pending"] = spec
				setIndex(*live, "idx_pending_old", restored)
			},
			expected: whole},
		{name: "another definition",
			change: func(_ *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				setIndex(*live, "idx_pending_old", restored)
			},
			drifts:   []string{"rollback_anchor index:idx_pending_old"},
			expected: whole[1:], detail: "not the index it left"},
		{name: "the declared definition on the serving column",
			change: func(_ *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				setIndex(*live, "idx_pending_old", strings.Replace(anchorDefDeclared, "idx_pending", "idx_pending_old", 1))
			},
			drifts:   []string{"rollback_anchor index:idx_pending_old"},
			expected: whole[1:], detail: "Drop it and build it again: DROP INDEX CONCURRENTLY public.idx_pending_old; CREATE INDEX CONCURRENTLY idx_pending_old ON public.context_blocks"},
		{name: "the declared definition on a column of the anchor and a serving one",
			change:   onBothColumns,
			drifts:   []string{"rollback_anchor index:idx_pending_old"},
			expected: whole[1:], detail: "not the index it left"},
		{name: "a column added again, its index gone with it",
			change: func(_ *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				addAgain(*live, "embedding_old")
				delete(live.Indexes, "idx_pending_old")
				delete(live.IndexDefs, "idx_pending_old")
			},
			drifts:   []string{"rollback_anchor table:context_blocks.embedding_old"},
			expected: whole[1:2], detail: "was added to context_blocks after it"},
		{name: "a column added again, its index built again",
			change:   func(_ *Manifest, live *LiveSnapshot, _ *confirmedMigration) { addAgain(*live, "embedding_old") },
			drifts:   []string{"rollback_anchor table:context_blocks.embedding_old", "unknown_object index:idx_pending_old"},
			expected: whole[1:2], detail: "was added to context_blocks after it"},
		{name: "a column gone, its index built on the serving one",
			change: func(_ *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				t := live.Tables["context_blocks"]
				t.Columns = slices.Delete(t.Columns, 0, 1)
				live.Tables["context_blocks"] = t
				setIndex(*live, "idx_pending_old", strings.Replace(anchorDefDeclared, "idx_pending", "idx_pending_old", 1))
			},
			drifts:   []string{"rollback_anchor table:context_blocks.embedding_old", "unknown_object index:idx_pending_old"},
			expected: whole[1:2], detail: "missing"},
		{name: "INVALID",
			change: func(_ *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				live.InvalidIndexes = map[string]InvalidIndex{"idx_pending_old": {Def: anchorDefLeft}}
			},
			drifts:   []string{"rollback_anchor index:idx_pending_old"},
			expected: whole[1:], detail: "INVALID"},
		{name: "being built again",
			change: func(_ *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				live.InvalidIndexes = map[string]InvalidIndex{"idx_pending_old": {Def: anchorDefLeft, Building: true, Build: "CREATE INDEX CONCURRENTLY, phase building index"}}
			},
			drifts:   []string{"rollback_anchor index:idx_pending_old"},
			expected: whole[1:], detail: "nothing to do but let it finish"},
		{name: "a column of another type",
			change: func(_ *Manifest, live *LiveSnapshot, _ *confirmedMigration) {
				live.Tables["context_blocks"].Columns[1].Type = "character varying(8)"
			},
			drifts:   []string{"rollback_anchor table:context_blocks.embed_model_old"},
			expected: []string{whole[0], whole[2]}, detail: "type: manifest=text live=character varying(8)"},
		{name: "no record, another definition",
			change: func(_ *Manifest, live *LiveSnapshot, c *confirmedMigration) {
				c.anchor = nil
				setIndex(*live, "idx_pending_old", restored)
			},
			drifts:   []string{"unknown_object index:idx_pending_old"},
			expected: whole[1:]},
		{name: "no record, the columns added after the confirm",
			change: func(_ *Manifest, live *LiveSnapshot, c *confirmedMigration) {
				c.anchor = nil
				addAgain(*live, "embedding_old")
				addAgain(*live, "embed_model_old")
			},
			drifts: []string{"unknown_object index:idx_pending_old", "unknown_object table:context_blocks.embed_model_old", "unknown_object table:context_blocks.embedding_old"}},
		{name: "no record, the declared definition on a column of the anchor and a serving one",
			change: func(m *Manifest, live *LiveSnapshot, c *confirmedMigration) {
				onBothColumns(m, live, c)
				c.anchor = nil
			},
			drifts:   []string{"unknown_object index:idx_pending_old"},
			expected: whole[1:]},
		{name: "no record, a declared definition on the serving column",
			change: func(_ *Manifest, live *LiveSnapshot, c *confirmedMigration) {
				c.anchor = nil
				setIndex(*live, "idx_pending_old", strings.Replace(anchorDefDeclared, "idx_pending", "idx_pending_old", 1))
			},
			drifts:   []string{"unknown_object index:idx_pending_old"},
			expected: whole[1:]},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, live := anchorManifest(), anchorLive()
			confirmed := &confirmedMigration{id: "m-1", anchor: anchorRecord()}
			if c.change != nil {
				c.change(&m, &live, confirmed)
			}
			if confirmed.id == "" {
				confirmed = nil
			}
			drifts, report := foldRollbackAnchor(m, live, confirmed, Diff(m, live))
			var got []string
			for _, d := range drifts {
				got = append(got, string(d.Class)+" "+d.Object)
				if d.Severity != SeverityParam {
					t.Errorf("%+v, want severity param", d)
				}
				if d.Class == ClassRollbackAnchor && (!strings.Contains(d.Detail, c.detail) || !strings.Contains(d.Detail, "migration m-1")) {
					t.Errorf("detail %q, want %q and the migration in it", d.Detail, c.detail)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, c.drifts) {
				t.Errorf("drifts %q, want %q", got, c.drifts)
			}
			if (report == nil) != (c.expected == nil) {
				t.Fatalf("anchor %+v, want objects %q", report, c.expected)
			}
			if report != nil && (report.MigrationID != "m-1" || !slices.Equal(report.Objects, c.expected)) {
				t.Errorf("anchor %+v, want migration m-1 with %q", report, c.expected)
			}
		})
	}
}

// TestAnchorFlaws: the rollback's answer where it differs from the contract's,
// and where a server words a definition otherwise than the record and the
// manifest do.
func TestAnchorFlaws(t *testing.T) {
	const (
		reworded    = "CREATE INDEX idx_pending ON public.context_blocks USING btree (created_at) WHERE embedding IS NULL"
		rewordedOld = "CREATE INDEX idx_pending_old ON public.context_blocks USING btree (created_at) WHERE embedding_old IS NULL"
	)
	noRecord := func(c *confirmedMigration) { c.anchor = nil }
	for _, c := range []struct {
		name   string
		change func(live *LiveSnapshot, c *confirmedMigration)
		flaws  []string
		detail string
	}{
		{name: "whole", change: func(*LiveSnapshot, *confirmedMigration) {}},
		{name: "whole, no record", change: func(_ *LiveSnapshot, c *confirmedMigration) { noRecord(c) }},
		{name: "both indexes worded otherwise", change: func(live *LiveSnapshot, _ *confirmedMigration) {
			setIndex(*live, "idx_pending", reworded)
			setIndex(*live, "idx_pending_old", rewordedOld)
		}},
		{name: "other storage parameters", change: func(live *LiveSnapshot, _ *confirmedMigration) {
			setIndex(*live, "idx_pending_old", strings.Replace(anchorDefLeft, " WHERE", " WITH (fillfactor='70') WHERE", 1))
		}, flaws: []string{"idx_pending_old"}, detail: "not the index it left"},
		{name: "no record, other storage parameters", change: func(live *LiveSnapshot, c *confirmedMigration) {
			noRecord(c)
			setIndex(*live, "idx_pending_old", strings.Replace(anchorDefLeft, " WHERE", " WITH (fillfactor='70') WHERE", 1))
		}},
		{name: "no record, on another table", change: func(live *LiveSnapshot, c *confirmedMigration) {
			noRecord(c)
			setIndex(*live, "idx_pending_old", strings.Replace(anchorDefLeft, "context_blocks", "blocks_copy", 1))
		}, flaws: []string{"idx_pending_old"},
			detail: "Drop it and build it again: DROP INDEX CONCURRENTLY public.idx_pending_old; " +
				"CREATE INDEX CONCURRENTLY idx_pending_old ON public.context_blocks USING btree (created_at) WHERE (embedding_old IS NULL)"},
		{name: "a column added again, its index on the serving one", change: func(live *LiveSnapshot, _ *confirmedMigration) {
			addAgain(*live, "embedding_old")
			setIndex(*live, "idx_pending_old", strings.Replace(anchorDefDeclared, "idx_pending", "idx_pending_old", 1))
		}, flaws: []string{"embedding_old"}, detail: "was added to context_blocks after it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			live, confirmed := anchorLive(), &confirmedMigration{id: "m-1", anchor: anchorRecord()}
			c.change(&live, confirmed)
			a := anchorRecord()
			for i := range a.Indexes {
				a.Indexes[i].Definition = "" // the rollback knows the names only
			}
			var got []string
			for _, f := range anchorFlaws(anchorManifest(), live, confirmed, a.Columns, a.Indexes) {
				got = append(got, f.Name)
				if !strings.Contains(f.Detail, c.detail) || !strings.Contains(f.Detail, "migration m-1") {
					t.Errorf("%s: %q, want %q and the migration in it", f.Name, f.Detail, c.detail)
				}
			}
			if !slices.Equal(got, c.flaws) {
				t.Errorf("flaws %q, want %q", got, c.flaws)
			}
		})
	}
}
