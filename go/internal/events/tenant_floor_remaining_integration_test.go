//go:build integration

// Issue #750, the second wave: the background sends a tenant's floor did not
// reach after #755. The fixture and the wire are those of
// TestTenantFloorHoldsInTheBackground (tenant tfb owns tfb:a, its first
// scope, tfb:m and tfb:x; its tenant admin, home tfb:m, writes its rows
// through PUT /api/settings, so they land at tfb:m; the default tenant's
// admin, home private, writes at private; tenant tfc owns tfc:a and has no
// rows).
//
//   - topic_labels: the label arm sent the titles of a topic to digest at the
//     floor of the base configuration (s.cfg.Snapshot()), so a row of a tenant
//     held nowhere there.
//   - daily_report: the 03:00 report sent the titles and categories of the
//     new blocks of the tenant's home scope at a constant internal.
//   - embed_migration: the migration arm built its router from the base
//     configuration alone, so its rounds sent a floored block to a row below
//     the floor; embed_migration_space_check: the check of a row added beside
//     to_backend embedded an anchor block of any tenant on the same floor.
//   - unbound_pass_head: in the tenant-less pass the embed arm's pick left out
//     only the scopes of the configuration's floor map; a block only a row
//     beside a configuration lifts above every embed backend held the head of
//     the pick, and no younger block was embedded.
//
// Each send runs as the scheduler runs it and the test reads what a backend
// received on the wire. Where a floor can fail to be read, the place also
// runs with the generation of tfb:m failing: tfb sends nothing there, its
// unfloored blocks included, and the other tenants go on.
//
// RED on origin/root 87cfed51: topic_labels, daily_report and the two
// migration subtests send the floored titles; the failing runs send tfb's
// unfloored blocks; unbound_pass_head embeds no younger block.
//
//	go test -tags=integration ./internal/events/ -run TestTenantFloorHoldsInTheRemainingBackground -count=1 -v
package events_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/topiclabel"
)

const (
	bgFromModel = "bg-embed" // the model of the vectors f.block stores
	bgToModel   = "bg-embed-next"
)

// schedulerRows is the production scheduler over the fixture with rows as
// its backend pool.
func (f *bgFixture) schedulerRows(t *testing.T, rows ...backends.Backend) (*events.Scheduler, *backends.Pool) {
	t.Helper()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	s := events.NewScheduler(f.pool, f.cs, bpool, events.StartupConfig{})
	s.SetDispatcher(d)
	s.SetBlocktypeRegistry(f.reg)
	return s, bpool
}

// row is a backend row of the wire with trust, priority and roles.
func (w *bgWire) row(name string, trust backends.Trust, priority int, roles ...string) backends.Backend {
	return backends.Backend{
		ID: name, Name: name, Host: w.srv.URL, Protocol: backends.ProtocolOllama,
		Trust: trust, Locality: "lan", Roles: roles,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: name}},
		Priority: priority, Enabled: true, NumCtx: 8192,
	}
}

// nextRow is an embed row armed for the migration (embed_next), with the
// register rows of both models.
func (w *bgWire) nextRow(name string, trust backends.Trust, priority int) backends.Backend {
	b := w.row(name, trust, priority, backends.RoleEmbed)
	b.ModelMap = map[string]backends.ModelSpec{"default": {Model: bgFromModel}, "embed_next": {Model: bgToModel}}
	b.EmbedProfiles = backends.EmbedProfiles{bgFromModel: {}, bgToModel: {}}
	return b
}

// topic writes one topic of scope over core, stale and unlabelled, as the
// overview rebuild leaves a topic for the label arm (graph_cluster_topic and
// its node row). The rebuild itself (Louvain over the dream links) is not the
// subject here: the rows are its output, the blocks are written through the
// production path.
func (f *bgFixture) topic(t *testing.T, scope string, core []string) {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := f.pool.QueryRow(ctx, `INSERT INTO graph_cluster_topic (scope, core_blocks) VALUES ($1, $2::uuid[]) RETURNING topic_id::text`,
		scope, core).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO graph_cluster_node (cluster_id, scope, size, repr_block_id, repr_title, topic_id, core_hash, core_blocks)
		VALUES ($1::uuid, $2, $3, $1::uuid, 'repr', $4::uuid, $5, $6::uuid[])`, core[0], scope, len(core), id, "core-"+scope, core); err != nil {
		t.Fatal(err)
	}
}

// migration seeds the register rows of both models, the calibration of the
// new one, and the running migration to toBackend.
func (f *bgFixture) migration(t *testing.T, toBackend string) {
	t.Helper()
	ctx := context.Background()
	for _, m := range []string{bgFromModel, bgToModel} {
		if _, err := f.pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims)
			VALUES ($1, 'bg', 1024, 1024) ON CONFLICT (model_key) DO NOTHING`, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := embedmigration.SetCalibration(ctx, f.pool, bgToModel, &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.995, ThresholdReview: 0.935}, Source: "test fixture"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, started_at, reference_text, reference_vector)
		VALUES ($1, $2, $3, 'running', now(), $4, (SELECT array_agg((i % 2) * 2 ORDER BY i)::vector FROM generate_series(0, 1023) i))`,
		bgFromModel, bgToModel, toBackend, embedmigration.ReferenceText); err != nil { // the one vector the wire answers with
		t.Fatal(err)
	}
}

// calls is the number of requests the wire received on path.
func (w *bgWire) calls(path string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.bodies[path])
}

func (f *bgFixture) migrated(t *testing.T, id string) bool {
	t.Helper()
	return f.query(t, `SELECT embedding_next IS NOT NULL FROM context_blocks WHERE id = $1::uuid`, id)
}

func TestTenantFloorHoldsInTheRemainingBackground(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()

	// 6. The topic labels: three blocks per topic, one topic per scope; the
	// digest backend takes public only.
	for _, failing := range []bool{false, true} {
		t.Run(bgName("topic_labels", failing), func(t *testing.T) {
			f, w := bgSetup(t, "CTX_GRAPH_OVERVIEW_ENABLED", "true", "CTX_GRAPH_OVERVIEW_LABEL_MIN_TOPICS", "1"), bgNewWire(t)
			for _, scope := range []string{bgFloored, "private", bgFirst, "shared"} {
				var core []string
				for i := range 3 {
					core = append(core, f.block(t, scope, fmt.Sprintf("bg label %s title %d", scope, i), bgPublic, nil))
				}
				f.topic(t, scope, core)
			}
			f.floors(t)
			if failing {
				f.failHome()
			}
			s := f.scheduler(t, w, backends.RoleDigest)
			states := s.LabelTopicsForTest(ctx)
			t.Logf("label states %v", states)
			if !w.got("/api/chat", "bg label shared title") {
				t.Fatal("premise: the label arm did not label the default tenant's unfloored topic")
			}
			for _, sc := range []string{bgFloored, "private"} {
				if w.got("/api/chat", "bg label "+sc+" title") {
					t.Errorf("the public-only digest backend received the titles of %s, which its tenant floored to internal", sc)
				}
			}
			if !failing {
				if !w.got("/api/chat", "bg label "+bgFirst+" title") {
					t.Error("premise: the label arm did not label tfb's unfloored topic")
				}
				return
			}
			if f.builds.Load() == 0 {
				t.Fatal("premise: the label arm never asked for the generation of tfb:m")
			}
			if w.got("/api/chat", "bg label "+bgFirst+" title") {
				t.Error("tfb's floor could not be read, and the label arm sent the titles of its topic all the same")
			}
			if !slices.Contains(states, topiclabel.StateFloorUnreadable) {
				t.Errorf("label states %v do not say that a tenant's floor could not be read", states)
			}
		})
	}

	// 6, against a regression (the review of this wave): the label arm read
	// the base configuration's floor before. A server admin floors tfb:x at
	// _global, and tfb's admin writes a row of its own at tfb:a, the
	// configuration scope, which replaces the _global map in tfb's
	// configuration. The _global floor still holds for the labels.
	t.Run("topic_labels_keep_the_global_floor", func(t *testing.T) {
		f, w := bgSetup(t, "CTX_GRAPH_OVERVIEW_ENABLED", "true", "CTX_GRAPH_OVERVIEW_LABEL_MIN_TOPICS", "1"), bgNewWire(t)
		for _, scope := range []string{bgFloored, bgFirst} {
			var core []string
			for i := range 3 {
				core = append(core, f.block(t, scope, fmt.Sprintf("bg label %s title %d", scope, i), bgPublic, nil))
			}
			f.topic(t, scope, core)
		}
		k, server, err := store.CreateApiKey(ctx, f.pool, "server-admin", "private", nil, store.DefaultTenantID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE context_api_keys SET is_admin = true WHERE id = $1::uuid`, k.ID); err != nil {
			t.Fatal(err)
		}
		f.put(t, server, bgFloorKey, `{"`+bgFloored+`":"internal"}`, store.GlobalScope)
		f.put(t, f.adminKey(t, "tfb-first-admin", bgFirst, f.tenant), bgFloorKey, `{"`+bgHome+`":"internal"}`, bgFirst)
		s := f.scheduler(t, w, backends.RoleDigest)
		s.LabelTopicsForTest(ctx)
		if !w.got("/api/chat", "bg label "+bgFirst+" title") {
			t.Fatal("premise: the label arm did not label tfb's unfloored topic")
		}
		if w.got("/api/chat", "bg label "+bgFloored+" title") {
			t.Error("the public-only digest backend received the titles of tfb:x, which the _global floor raises to internal")
		}
	})

	// 7. The daily report: the digest backend takes internal (the report's
	// level before the floor) and nothing above. Each tenant's report is of
	// its home scope: tfb:a for tfb (its first scope), private for the
	// default tenant, tfc:a for tfc.
	t.Run("daily_report", func(t *testing.T) {
		f, w := bgSetup(t), bgNewWire(t)
		f.block(t, bgFirst, "bg daily tfb block", bgPublic, nil)
		f.block(t, "private", "bg daily private block", bgPublic, nil)
		f.block(t, bgLoose, "bg daily tfc block", bgPublic, nil)
		f.put(t, f.adminKey(t, "tfb-admin", bgHome, f.tenant), bgFloorKey, `{"`+bgFirst+`":"personal"}`, bgHome)
		f.put(t, f.adminKey(t, "default-admin", "private", store.DefaultTenantID), bgFloorKey, `{"private":"personal"}`, "private")
		s, _ := f.schedulerRows(t, w.row("bg-digest", backends.TrustNonPersonal, 100, backends.RoleDigest))
		s.DailyReportsForTest(ctx)
		if !w.got("/api/chat", "bg daily tfc block") {
			t.Fatal("premise: the report of tfc (no rows) did not reach the digest backend")
		}
		for _, title := range []string{"bg daily tfb block", "bg daily private block"} {
			if w.got("/api/chat", title) {
				t.Errorf("the digest backend, which takes internal only, received %q, whose scope its tenant floored to personal", title)
			}
		}
	})
	t.Run("daily_report_row_generation_fails", func(t *testing.T) {
		f := bgSetup(t)
		f.block(t, bgFirst, "bg daily tfb block", bgPublic, nil)
		f.block(t, bgLoose, "bg daily tfc block", bgPublic, nil)
		f.floors(t) // tfb's row floors tfb:x only: its report scope tfb:a is not floored
		first := bgNewWire(t)
		s, _ := f.schedulerRows(t, first.row("bg-digest", backends.TrustNonPersonal, 100, backends.RoleDigest))
		s.DailyReportsForTest(ctx)
		if !first.got("/api/chat", "bg daily tfb block") {
			t.Fatal("premise: tfb's report did not reach the digest backend while its floor could be read")
		}
		f.failHome()
		w := bgNewWire(t)
		s, _ = f.schedulerRows(t, w.row("bg-digest", backends.TrustNonPersonal, 100, backends.RoleDigest))
		s.DailyReportsForTest(ctx)
		if f.builds.Load() == 0 {
			t.Fatal("premise: the daily report never asked for the generation of tfb:m")
		}
		if !w.got("/api/chat", "bg daily tfc block") {
			t.Fatal("premise: the report of tfc did not reach the digest backend")
		}
		if w.got("/api/chat", "bg daily tfb block") {
			t.Error("tfb's floor could not be read, and its report went to the digest backend all the same")
		}
	})

	// 8. The re-embed migration's rounds: one row, to_backend, takes public
	// only.
	for _, failing := range []bool{false, true} {
		t.Run(bgName("embed_migration", failing), func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			ids := map[string]string{}
			for _, b := range []struct{ scope, title string }{
				{bgFloored, "bg migrate floored tfb:x"}, {"private", "bg migrate floored private"},
				{bgFirst, "bg migrate control tfb:a"}, {"shared", "bg migrate control shared"},
			} {
				ids[b.title] = f.block(t, b.scope, b.title, bgPublic, bgVec(5))
			}
			f.floors(t)
			f.migration(t, "bg-next")
			if failing {
				f.failHome()
			}
			s, _ := f.schedulerRows(t, w.nextRow("bg-next", backends.TrustPublic, 100))
			full := s.RunEmbedMigrationForTest(ctx)
			t.Logf("cycle full=%v", full)
			for _, title := range []string{"bg migrate floored tfb:x", "bg migrate floored private"} {
				if w.got("/api/embed", title) || f.migrated(t, ids[title]) {
					t.Errorf("the public-only row received %q, which its tenant floored to internal", title)
				}
			}
			if !failing {
				for _, title := range []string{"bg migrate control tfb:a", "bg migrate control shared"} {
					if !w.got("/api/embed", title) || !f.migrated(t, ids[title]) {
						t.Errorf("premise: the migration did not migrate %q", title)
					}
				}
				return
			}
			if f.builds.Load() == 0 {
				t.Fatal("premise: the migration never asked for the generation of tfb:m")
			}
			if n := w.calls("/api/embed"); n != 0 {
				t.Errorf("the floor of tfb could not be read, and the cycle sent %d embed calls all the same", n)
			}
		})
	}

	// 8, the check of the rows (the check of #755, B4): to_backend (full
	// trust) migrates the floored blocks first; then a public-only row is
	// added beside it, serves a block, and is checked against a block the
	// migration stored (embedmigration.FindAnchor, the oldest one it may
	// see). That anchor's title and content go to the row.
	t.Run("embed_migration_space_check", func(t *testing.T) {
		f := bgSetup(t, "CTX_EMBED_MIGRATION_BATCH_PER_CYCLE", "4")
		full, pub := bgNewWire(t), bgNewWire(t)
		for _, b := range []struct{ scope, title string }{
			{bgFloored, "bg space floored tfb:x"}, {"private", "bg space floored private"},
			{bgFirst, "bg space control tfb:a"}, {"shared", "bg space control shared"},
			{bgLoose, "bg space late tfc"},
		} {
			f.block(t, b.scope, b.title, bgPublic, bgVec(6))
		}
		f.floors(t)
		f.migration(t, "bg-full")
		s, bpool := f.schedulerRows(t, full.nextRow("bg-full", backends.TrustFull, 100))
		s.RunEmbedMigrationForTest(ctx)
		if !full.got("/api/embed", "bg space floored tfb:x") || full.got("/api/embed", "bg space late tfc") {
			t.Fatal("premise: the first cycle did not migrate the four oldest blocks on to_backend alone")
		}
		bpool.SeedSnapshotForTest([]backends.Backend{full.nextRow("bg-full", backends.TrustFull, 100), pub.nextRow("bg-pub", backends.TrustPublic, 200)})
		for range 3 {
			s.RunEmbedMigrationForTest(ctx)
		}
		for _, title := range []string{"bg space floored tfb:x", "bg space floored private"} {
			if pub.got("/api/embed", title) {
				t.Errorf("the check of the public-only row embedded %q on it, which its tenant floored to internal", title)
			}
		}
		if !pub.got("/api/embed", "bg space control tfb:a") {
			t.Error("premise: the added row was not checked against the oldest stored block it may see")
		}
	})

	// B2 of the check of #755: the tenant-less pass (the tenant register
	// cannot be read). The embed backend takes public only, the oldest two
	// blocks are floored by rows beside the configurations.
	t.Run("unbound_pass_head", func(t *testing.T) {
		f, w := bgSetup(t), bgNewWire(t)
		floored := f.block(t, bgFloored, "bg head floored tfb:x", bgPublic, nil)
		private := f.block(t, "private", "bg head floored private", bgPublic, nil)
		first := f.block(t, bgFirst, "bg head younger tfb:a", bgPublic, nil)
		shared := f.block(t, "shared", "bg head younger shared", bgPublic, nil)
		f.floors(t)
		s := f.scheduler(t, w, backends.RoleEmbed)
		s.SetTenantlessForTest()
		runUntil(t, s.RunEmbedBackfillArmForTest, 25*time.Second, time.Second, func() bool {
			return f.embedded(t, first) && f.embedded(t, shared)
		})
		if !f.embedded(t, first) || !f.embedded(t, shared) {
			t.Error("the oldest blocks, which rows beside the configurations lift above every embed backend, held the head of the tenant-less pass: a younger block was not embedded")
		}
		for _, b := range []struct{ id, title string }{{floored, "bg head floored tfb:x"}, {private, "bg head floored private"}} {
			if w.got("/api/embed", b.title) || f.embedded(t, b.id) {
				t.Errorf("the public-only embed backend received %q, which its tenant floored to internal", b.title)
			}
		}
	})
}
