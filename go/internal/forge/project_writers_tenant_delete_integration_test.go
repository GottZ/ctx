//go:build integration

// Every writer of a project beside a tenant delete ends without a deadlock
// (issues #618, #619): each writer, against the delete of the project's own
// tenant and of another one, for each part the deleted tenant's key had in the
// project — it created it, it set the forge token, the webhook secret, both,
// or none of it — and for both orders the foreign keys of a deleted key fire
// in (testdb.KeyDeleteFiresFirst: it differs per install).
//
// What keeps them apart:
//
//   - the project's own tenant: every writer that takes more than one row
//     holds the tenant's gate (store.HoldProjectTenant, holdProjectWriter),
//     the one the delete waits for before it touches a row;
//   - another tenant, for which no writer of the project holds a gate. Its key
//     may stand in the project or its secrets: its key step takes the project
//     rows, then the secret rows in id order (store.detachKeyRefs), and so
//     does every writer — DeleteProject, the one that takes two secrets, among
//     them. The project's issues may lie in its scope, moved there with their
//     mappings: the delete takes the mappings with the project row held, as
//     the writers do, before it takes a block (pruneForeignMaps). And a block
//     of its scope may be the parent of the project's issues: it lets them go
//     in id order, as a pull takes them.
//
// A scope purge is no writer of a project either and holds no gate, but it is
// the other delete that takes blocks and, by the cascade, their mappings, in
// the order of its own plan. The supersedes lock of the scope keeps the two
// apart, the delete's step on the mappings among them (issue #509).
//
// A write of a mapped block takes the mapping behind it (migration 213). One that
// writes several has them in the order of its plan, and the delete of another
// tenant, which takes the mappings without the blocks (pruneForeignMaps), keeps
// it off with the lock of the project's mappings (store.lockSyncMaps).
//
// The embed-exclusion reconcile is no writer of a project, but takes its
// issues' blocks without a gate, in id order; the delete takes them so too.
//
// The interleaving is forced. A connection of the test's own holds one row the
// two sides meet at; the writer and the delete run, in either order, until
// each is done or waits; then the row goes. A cell runs once per row its
// writer can wait at, per order of the two, and per order of the rows they
// take several of (matrixWriter.stands). A deadlock is counted by the
// database's own counter too: a writer that only logs its failure cannot hide
// one. CTX_LOCK_ROUNDS repeats all of it, every second time with the other
// kind of plans (plans).
//
//	go test -tags=integration ./internal/forge/ -run TestProjectWritersBesideATenantDelete -count=1 -v
//	CTX_LOCK_ROUNDS=20 go test -race -tags=integration ./internal/forge/ -run TestProjectWritersBesideATenantDelete -count=1 -timeout 60m
package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// The rows a round can hold, $1 the project, $2 the key that goes.
const (
	holdProject = `SELECT 1 FROM context_projects WHERE id = $1::uuid AND $2::uuid IS NOT NULL FOR UPDATE`
	holdToken   = `SELECT 1 FROM context_secrets WHERE name = 'forge.token.' || $1::text AND $2::uuid IS NOT NULL FOR UPDATE`
	holdWebhook = `SELECT 1 FROM context_secrets WHERE name = 'webhook.github.' || $1::text AND $2::uuid IS NOT NULL FOR UPDATE`
	holdIssue   = `SELECT 1 FROM context_blocks b JOIN context_project_sync_map m ON b.id = m.block_id WHERE m.project_id = $1::uuid AND $2::uuid IS NOT NULL AND b.metadata->>'n' = '2' FOR UPDATE OF b`
	holdMapping = `SELECT 1 FROM context_project_sync_map m JOIN context_blocks b ON b.id = m.block_id WHERE m.project_id = $1::uuid AND $2::uuid IS NOT NULL AND b.metadata->>'n' = '2' FOR UPDATE OF m`
	holdRun     = `SELECT 1 FROM context_project_sync_runs WHERE project_id = $1::uuid AND $2::uuid IS NOT NULL AND stats->>'n' = '2' FOR UPDATE`
	holdEvent   = `SELECT 1 FROM context_webhook_events WHERE project_id = $1::uuid AND $2::uuid IS NOT NULL AND delivery_id = '2' FOR UPDATE`
	holdKey     = `SELECT 1 FROM context_api_keys WHERE $1::uuid IS NOT NULL AND id = $2::uuid FOR UPDATE`
)

// matrixRound is what one round built: the project, its tenant's slug, the
// tenant that goes, and the key of it.
type matrixRound struct {
	p                store.ProjectRow
	slug             string
	deleted, goingID string
	going            context.Context // a request of the key that goes
}

type matrixWriter struct {
	name   string
	holds  []string
	issues string // the issues the project has, "" for none (seedIssues, seedDeliveries)
	write  func(ctx context.Context, r matrixRound) error
	taken  int // of the project (1) and its two secrets, what the writer takes away
}

// matrixRoles are the parts the key that goes had in the project.
var matrixRoles = []struct {
	name                    string
	created, token, webhook bool
}{
	{"created it", true, false, false},
	{"set its token", false, true, false},
	{"set its webhook secret", false, false, true},
	{"set both secrets", false, true, true},
	{"created it and set both secrets", true, true, true},
	{"had no part in it", false, false, false},
}

type matrixEnv struct {
	pool   *pgxpool.Pool
	m      *SyncManager
	sa     store.RequestKey
	saCtx  context.Context
	conn   *pgx.Conn // holds
	watch  *pgx.Conn // looks
	writer []matrixWriter
}

func (e *matrixEnv) webhookSecret(ctx context.Context, p store.ProjectRow, set bool) error {
	// The transaction of handler.WebhookSecretHandler.
	return pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		if ok, err := store.LockProjectForSecret(ctx, tx, p.ID); err != nil || !ok {
			return err
		}
		name := store.WebhookSecretName(p.ID)
		if !set {
			if _, err := store.DeleteSecret(ctx, tx, name, p.Scope, store.RequestActor(ctx)); err != nil {
				return err
			}
			return store.ClearProjectWebhookSecretRef(ctx, tx, p.ID)
		}
		if _, err := store.PutSecret(ctx, tx, name, p.Scope, []byte("nonce"), []byte("sealed"), 1, store.RequestActor(ctx)); err != nil {
			return err
		}
		return store.SetProjectWebhookSecretRef(ctx, tx, p.ID, name)
	})
}

// newMatrixEnv is a database whose delete triggers fire for first first.
func newMatrixEnv(t *testing.T, first string) *matrixEnv {
	t.Helper()
	pool, m := lockOrderEnv(t)
	testdb.KeyDeleteFiresFirst(t, pool, first)
	e := &matrixEnv{pool: pool, m: m, sa: serverAdminKey(t, pool), conn: testdb.OwnConn(t, pool), watch: testdb.OwnConn(t, pool)}
	e.saCtx = store.WithRequestKey(context.Background(), e.sa)
	reg := blocktype.NewRegistry()
	reg.Boot(context.Background(), pool)
	applier := NewApplier(pool, reg.SnapshotForTenant, unbounded)
	pusher := NewPusher(pool, reg.SnapshotForTenant)
	resolver := NewResolver(pool, reg.SnapshotForTenant)
	secrets := []string{holdProject, holdToken, holdWebhook}
	project, maps := []string{holdProject}, []string{holdProject, holdMapping}
	stamp := store.APIStamp("", "matrix")
	patch := func(ctx context.Context, r matrixRound, base string, h store.ForgeHistory) error {
		_, _, err := store.UpdateProject(ctx, pool, r.p.ID, nil, lockOrderForge(base), h)
		return err
	}
	purge := func(ctx context.Context, r matrixRound) error {
		scope := r.p.Scope
		if r.deleted != r.p.TenantID {
			scope = r.slug + "x:main"
		}
		var n int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE scope = $1`, scope).Scan(&n); err != nil {
			return err
		}
		_, err := store.PurgeScope(ctx, pool, store.PurgeQuery{Scope: scope, AllTenants: true, ConfirmBlocks: &n, Stamp: stamp})
		if errors.Is(err, store.ErrPurgeScopeNotFound) || errors.Is(err, store.ErrPurgeConfirmMismatch) {
			return nil // the delete took the scope, or some of its blocks
		}
		return err
	}
	provision := func(ctx context.Context, slug, identity, by string) error {
		_, err := store.ProvisionProject(ctx, pool, store.ProvisionParams{Slug: slug, DisplayName: slug, Scope: slug + ":main", Identity: identity, CreatedBy: by})
		return err
	}
	e.writer = []matrixWriter{
		{"webhook secret rotated", secrets, "", func(ctx context.Context, r matrixRound) error { return e.webhookSecret(ctx, r.p, true) }, 0},
		{"webhook deactivated", secrets, "", func(ctx context.Context, r matrixRound) error { return e.webhookSecret(ctx, r.p, false) }, 1},
		{"forge-token-set", secrets, "", func(ctx context.Context, r matrixRound) error { return m.SetToken(ctx, r.p, "rotated") }, 0},
		{"PATCH that drops the token", secrets, "", func(ctx context.Context, r matrixRound) error { return patch(ctx, r, lockOrderB, "") }, 1},
		{"project delete", secrets, "", func(ctx context.Context, r matrixRound) error {
			_, err := store.DeleteProject(ctx, pool, r.p.ID)
			return err
		}, 3},
		{"the going key's rotation of the webhook secret", project, "", func(_ context.Context, r matrixRound) error { return e.webhookSecret(r.going, r.p, true) }, 0},
		{"the going key's forge-token-set", project, "", func(_ context.Context, r matrixRound) error { return m.SetToken(r.going, r.p, "by the going key") }, 0},
		{"the going key's project delete", project, "", func(_ context.Context, r matrixRound) error {
			_, err := store.DeleteProject(r.going, pool, r.p.ID)
			return err
		}, 3},
		{"PATCH that keeps the token", project, "", func(ctx context.Context, r matrixRound) error { return patch(ctx, r, lockOrderA, "") }, 0},
		{"PATCH with forge_history new", maps, "flagged", func(ctx context.Context, r matrixRound) error {
			return patch(ctx, r, lockOrderB, store.ForgeHistoryNew)
		}, 1},
		{"provisioning, again", project, "", func(ctx context.Context, r matrixRound) error {
			return provision(ctx, r.slug, r.p.Identity, e.sa.ID)
		}, 0},
		{"project create, again", project, "", func(ctx context.Context, r matrixRound) error {
			_, _, err := store.CreateProject(ctx, pool, store.CreateProjectParams{TenantID: r.p.TenantID, ScopeName: r.p.Scope, Identity: r.p.Identity, CreatedBy: e.sa.ID})
			return err
		}, 0},
		{"provisioning by the going key", []string{holdKey}, "", func(_ context.Context, r matrixRound) error {
			return provision(r.going, r.slug+"n", r.p.Identity+"n", r.goingID)
		}, 0},
		{"sync: the run's row, state and cursor", project, "", func(ctx context.Context, r matrixRound) error {
			run, err := store.StartSyncRun(ctx, pool, r.p.ID)
			if err != nil {
				return err
			}
			idle := "idle"
			return errors.Join(store.SetProjectSyncState(ctx, pool, r.p.ID, store.SyncStatePatch{SyncStatus: &idle}),
				store.CommitFetchCursor(ctx, pool, r.p.ID, "issues", "e", time.Now(), "", true, nil),
				store.FinishSyncRun(ctx, pool, run.ID, "done", "", nil))
		}, 0},
		{"sync: the repository's record", maps, "aside", func(ctx context.Context, r matrixRound) error {
			return store.RecordForgeRepository(ctx, pool, r.p.ID, matrixRepository(r.p), true)
		}, 0},
		{"sync: the pending holds", maps, "flagged", func(ctx context.Context, r matrixRound) error {
			m.setPendingHolds(ctx, r.p.ID)
			return nil
		}, 0},
		{"project delete, with issues", []string{holdMapping}, "flagged", func(ctx context.Context, r matrixRound) error {
			_, err := store.DeleteProject(ctx, pool, r.p.ID)
			return err
		}, 3},
		{"purge of the scope the issues lie in", []string{holdMapping, holdIssue}, "flagged", purge, 0},
		{"embed-exclusion reconcile", []string{holdIssue}, "marked", func(ctx context.Context, _ matrixRound) error {
			_, err := store.ReconcileEmbedExcluded(ctx, pool)
			return err
		}, 0},
		// A write of a mapped block takes its mapping (trg_block_sync_ahead), and
		// this one writes all three in one transaction.
		{"guard resolution of the issues", []string{holdIssue, holdMapping}, "flagged", func(ctx context.Context, r matrixRound) error {
			var ids []string
			if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(block_id::text ORDER BY forge_id), '{}') FROM context_project_sync_map WHERE project_id = $1::uuid`, r.p.ID).Scan(&ids); err != nil || len(ids) == 0 {
				return err // none: the delete took them
			}
			_, _, err := store.GuardResolveBatch(ctx, pool, ids, "keep", []string{r.p.Scope, r.slug + "x:main"})
			return err
		}, 0},
		{"sync: a pulled issue that names others", []string{holdIssue}, "family", func(ctx context.Context, r matrixRound) error {
			_, err := applier.ApplyIssues(ctx, r.p, []IssueRemote{{Number: 12, Title: "two", State: "open", Body: "see #11 and #13", UpdatedAt: time.Now()}})
			return err
		}, 0},
		{"sync: a pushed draft", []string{holdIssue, holdMapping}, "draft", func(ctx context.Context, r matrixRound) error {
			_, err := pusher.PushProject(ctx, enablePush(r.p), matrixForge{&fakeForge{}}, RepoRef{Owner: "o", Repo: "r"}, alwaysAllow)
			return err
		}, 0},
		{"boot: the interrupted runs closed", []string{holdRun}, "deliveries", func(ctx context.Context, _ matrixRound) error {
			_, _, err := store.NormalizeInterruptedSyncs(ctx, pool)
			return err
		}, 0},
		{"janitor: the old webhook events", []string{holdEvent}, "deliveries", func(ctx context.Context, _ matrixRound) error {
			_, err := store.EvictWebhookEvents(ctx, pool, time.Hour)
			return err
		}, 0},
		{"stamp reset of the project", maps, "flagged", func(ctx context.Context, r matrixRound) error {
			_, err := resolver.ResetStamps(ctx, r.p, "", stamp)
			return err
		}, 0},
		{"conflict resolved", append(slices.Clone(maps), holdIssue), "flagged", func(ctx context.Context, r matrixRound) error {
			var block string
			if err := pool.QueryRow(ctx, `SELECT b.id::text FROM context_blocks b JOIN context_project_sync_map m ON m.block_id = b.id WHERE m.project_id = $1::uuid AND b.metadata->>'n' = '2'`, r.p.ID).Scan(&block); errors.Is(err, pgx.ErrNoRows) {
				return nil // the delete took it
			} else if err != nil {
				return err
			}
			_, err := resolver.ResolveConflict(ctx, r.p, block, ResolveLocal, "", stamp)
			return err
		}, 0},
	}
	return e
}

// matrixForge answers a push.
type matrixForge struct{ *fakeForge }

func (matrixForge) CreateIssue(context.Context, RepoRef, IssueCreate) (int64, *time.Time, error) {
	now := time.Now()
	return 40, &now, nil
}

func (matrixForge) UpdateIssue(context.Context, RepoRef, int64, IssuePatch) (*time.Time, error) {
	now := time.Now()
	return &now, nil
}

// build makes the round's project and tenants, the parts of the key that goes
// and those of the server-admin. layout is the order of the rows a side takes
// several of: 0 as they were made; 1 against their ids; for the issues, 2
// against their numbers.
func (e *matrixEnv) build(t *testing.T, slug string, own bool, created, token, webhook bool, issues string, layout int) matrixRound {
	t.Helper()
	ctx := context.Background()
	r := matrixRound{p: lockOrderProject(t, e.pool, slug), slug: slug}
	r.deleted = r.p.TenantID
	home := r.p.Scope
	if !own {
		other, err := store.CreateTenant(ctx, e.pool, slug+"x", slug+"x")
		if err != nil {
			t.Fatal(err)
		}
		r.deleted, home = other.ID, slug+"x:main"
		if _, err := store.AssignTenantScope(ctx, e.pool, other.ID, home, nil); err != nil {
			t.Fatal(err)
		}
	}
	key, _, err := store.CreateApiKey(ctx, e.pool, slug+"-going", home, nil, r.deleted)
	if err != nil {
		t.Fatal(err)
	}
	r.goingID, r.going = key.ID, store.WithRequestKey(ctx, store.RequestKey{ID: key.ID, HomeScope: home})
	by := func(goes bool) (string, context.Context) {
		if goes {
			return r.goingID, r.going
		}
		return e.sa.ID, e.saCtx
	}
	creator, _ := by(created)
	if _, err := e.pool.Exec(ctx, `UPDATE context_projects SET created_by = $2::uuid WHERE id = $1::uuid`, r.p.ID, creator); err != nil {
		t.Fatal(err)
	}
	_, tctx := by(token)
	_, wctx := by(webhook)
	if err := errors.Join(e.webhookSecret(wctx, r.p, true), e.m.SetToken(tctx, r.p, "first")); err != nil {
		t.Fatal(err)
	}
	// The webhook secret is the older row. Written again it lies behind the
	// token in the table; a scan then meets the two against their ids.
	if layout == 1 {
		if err := e.webhookSecret(wctx, r.p, true); err != nil {
			t.Fatal(err)
		}
	}
	switch issues {
	case "":
	case "deliveries":
		e.seedDeliveries(t, r.p, layout)
	default:
		e.seedIssues(t, r.p, issues, layout, home)
	}
	return r
}

// seedIssues gives the project three issues, the middle one the row a round
// holds: "flagged", each with a flag and a hold that is pending; "aside", each
// with its mapping set aside (store.RecordForgeRepository takes them up);
// "draft", the middle one a draft with a comment and the two others pulled;
// "marked", each with an embed-exclusion marker the reconcile clears; "family",
// all of them children of one block. Beside another tenant's delete they, or
// the family's parent alone, have been moved to home, a scope of that tenant.
func (e *matrixEnv) seedIssues(t *testing.T, p store.ProjectRow, kind string, layout int, home string) {
	t.Helper()
	ctx := context.Background()
	var ids []string
	if err := e.pool.QueryRow(ctx, `SELECT array_agg(id::text ORDER BY id) FROM (SELECT uuidv7() AS id FROM generate_series(1, 3)) u`).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	if layout == 1 {
		slices.Reverse(ids)
	}
	for i, id := range ids {
		n, number, meta := i+1, int64(11+i), `{"hold_pending": null}`
		if layout == 2 {
			number = int64(13 - i)
		}
		draft := kind == "draft" && n == 2
		if draft {
			number = 0
		}
		if _, err := e.pool.Exec(ctx, `INSERT INTO context_blocks (id, category, title, content, scope, type_name, type_source, workflow_status, guard_status, metadata)
			  VALUES ($1::uuid, 'issue', $2, 'body', $3, 'issue', 'manual', 'backlog', 'possible_duplicate', jsonb_build_object('n', $4::text))`,
			id, fmt.Sprintf("#%d issue %d", number, n), p.Scope, strconv.Itoa(n)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(ctx, `INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash, conflict, forge_updated_at, metadata)
			  VALUES ($1::uuid, 'issue', $2, $3::uuid, 'base', $4, now() - interval '1 day', $5::jsonb)`,
			p.ID, number, id, kind == "flagged", meta); err != nil {
			t.Fatal(err)
		}
		if draft {
			seedLocalComment(t, e.pool, p, id, "#0.cL1", "a comment")
		}
	}
	if kind == "aside" {
		if err := store.RecordForgeRepository(ctx, e.pool, p.ID, matrixRepository(p), false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.UpdateProject(ctx, e.pool, p.ID, nil, p.Forge, store.ForgeHistoryNew); err != nil {
			t.Fatal(err)
		}
	}
	moved := ids
	if kind == "family" {
		var parent string
		if err := e.pool.QueryRow(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('projects', 'epic', 'x', $1) RETURNING id::text`, p.Scope).Scan(&parent); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(ctx, `UPDATE context_blocks SET parent_id = $1::uuid WHERE id = ANY($2::uuid[])`, parent, ids); err != nil {
			t.Fatal(err)
		}
		moved = []string{parent}
	}
	if home != p.Scope {
		for _, id := range moved {
			if b, _, err := store.UpdateBlock(ctx, e.pool, id, store.UpdateBlockData{Scope: &home}, []string{p.Scope, home}); err != nil || b == nil {
				t.Fatalf("move: %v %v", b, err)
			}
		}
	}
	if kind == "marked" {
		e.markExcluded(t, ids, home)
	}
}

// markExcluded sets the embed-exclusion marker of the blocks in scope and
// queues the reconcile that clears it: the type is not excluded. The marker's
// own trigger would answer false at once, so the triggers are off for it.
func (e *matrixEnv) markExcluded(t *testing.T, ids []string, scope string) {
	t.Helper()
	ctx := context.Background()
	if err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE context_blocks SET embed_excluded = true WHERE id = ANY($1::uuid[])`, ids); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO context_embed_excluded_queue (name, grp) VALUES ('issue', 's:' || $1::text) ON CONFLICT DO NOTHING`, scope)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// seedDeliveries gives the project three runs nobody closed and three webhook
// events past their retention, the older first or, from layout 1 on, last.
func (e *matrixEnv) seedDeliveries(t *testing.T, p store.ProjectRow, layout int) {
	t.Helper()
	for n := 1; n <= 3; n++ {
		age := n
		if layout == 0 {
			age = 4 - n
		}
		for _, sql := range []string{
			`INSERT INTO context_project_sync_runs (project_id, started_at, stats) VALUES ($1::uuid, now() - make_interval(days => $2), jsonb_build_object('n', $3::text))`,
			`INSERT INTO context_webhook_events (project_id, received_at, processed_at, delivery_id, event, payload) VALUES ($1::uuid, now() - make_interval(days => $2), now(), $3, 'issues', '{}')`,
		} {
			if _, err := e.pool.Exec(context.Background(), sql, p.ID, age, strconv.Itoa(n)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// matrixRepository is what the sync state of p is recorded to be built against.
func matrixRepository(p store.ProjectRow) store.ForgeRepository {
	target, _ := store.ForgeTargetText(p.Forge)
	return store.ForgeRepository{Target: target, ID: "71 2020-01-02T03:04:05Z"}
}

// stands waits until every side that has started is done or stands: it waits
// for a lock, or it is the delete that looks again and again for the holders
// of its tenant's gate.
func (e *matrixEnv) stands(t *testing.T, since time.Time, sides ...<-chan struct{}) {
	t.Helper()
	looks := map[time.Time]bool{}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		open := 0
		for _, s := range sides {
			select {
			case <-s:
			default:
				open++
			}
		}
		if open == 0 {
			return
		}
		var waiting int
		var look *time.Time
		if err := e.watch.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE wait_event_type = 'Lock')::int,
			  max(query_start) FILTER (WHERE query LIKE '%pg_locks l%ctx:run-tenant%' AND pid <> pg_backend_pid() AND query_start > $1)
			  FROM pg_stat_activity WHERE datname = current_database()`, since).Scan(&waiting, &look); err != nil {
			t.Fatal(err)
		}
		if look != nil {
			looks[*look] = true
		}
		if len(looks) >= 2 {
			waiting++
		}
		if waiting >= open {
			return
		}
	}
	t.Fatal("a side neither ended nor waits within 20 s")
}

// deadlocks is the database's own count.
func (e *matrixEnv) deadlocks(t *testing.T) (n int) {
	t.Helper()
	if err := e.watch.QueryRow(context.Background(), `SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// matrixRefused are the ends of a writer the delete came before.
func matrixRefused(err error) bool {
	var pe *pgconn.PgError
	return errors.Is(err, store.ErrTenantOffboarding) || errors.Is(err, store.ErrRunTenantGone) || errors.Is(err, store.ErrRequestKeyGone) ||
		errors.Is(err, store.ErrForgeTargetChanged) || errors.Is(err, ErrConflictNotFound) || errors.As(err, &pe) && pe.Code == "23503"
}

// round runs one forced round and answers whether it deadlocked.
func (e *matrixEnv) round(t *testing.T, r matrixRound, w matrixWriter, hold string, writerFirst bool) bool {
	t.Helper()
	ctx := context.Background()
	tx, err := e.conn.Begin(ctx) //nolint:forbidigo // the row is held across steps of the test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a round that stops early lets the row go
	if tag, err := tx.Exec(ctx, hold, r.p.ID, r.goingID); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("hold: %v, %v", tag, err)
	}
	var since time.Time
	if err := e.watch.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	var errWrite, errPrune error
	start := func(into *error, f func() error) <-chan struct{} {
		done := make(chan struct{})
		go func() { defer close(done); *into = f() }()
		return done
	}
	write := func() <-chan struct{} { return start(&errWrite, func() error { return w.write(e.saCtx, r) }) }
	prune := func() <-chan struct{} {
		return start(&errPrune, func() error { return store.PruneTenant(ctx, e.pool, r.deleted, store.APIStamp("", "matrix")) })
	}
	first, second := write, prune
	if !writerFirst {
		first, second = prune, write
	}
	a := first()
	e.stands(t, since, a)
	b := second()
	e.stands(t, since, a, b)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	within(t, "the first side", a)
	within(t, "the second side", b)
	if isDeadlock(errWrite) || isDeadlock(errPrune) {
		t.Logf("deadlock: writer %v, tenant delete %v", errWrite, errPrune)
		return true
	}
	if errPrune != nil || errWrite != nil && !matrixRefused(errWrite) {
		t.Errorf("writer %v, tenant delete %v — want the delete done and the writer done or refused", errWrite, errPrune)
	}
	// The tenant is gone and nothing names its key; of another tenant's project
	// the writer alone took anything.
	want := 0
	if r.deleted != r.p.TenantID {
		if want = 3; errWrite == nil {
			want -= w.taken
		}
	}
	var tenants, named, left int
	if err := e.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM context_tenants WHERE id = $1::uuid),
		  (SELECT count(*) FROM context_projects WHERE created_by = $2::uuid) + (SELECT count(*) FROM context_secrets WHERE $2::uuid IN (created_by, rotated_by)),
		  (SELECT count(*) FROM context_projects WHERE id = $3::uuid) + (SELECT count(*) FROM context_secrets WHERE scope = $4)`,
		r.deleted, r.goingID, r.p.ID, r.p.Scope).Scan(&tenants, &named, &left); err != nil {
		t.Fatal(err)
	}
	if tenants != 0 || named != 0 || left != want {
		t.Errorf("after the delete: %d row(s) of the tenant, %d that name its key, %d of the project and its secrets — want 0, 0, %d (writer: %v)", tenants, named, left, want, errWrite)
	}
	return false
}

// plans makes the database's sessions read by index scans alone, or as the
// planner likes: the order several rows of one statement are taken in is the
// plan's, and small test tables get another one than a grown database.
func (e *matrixEnv) plans(t *testing.T, indexOnly bool) {
	t.Helper()
	for _, scan := range []string{"enable_seqscan", "enable_bitmapscan"} {
		if _, err := e.watch.Exec(context.Background(), fmt.Sprintf(`DO $$ BEGIN EXECUTE format('ALTER DATABASE %%I SET %s = %%s', current_database(), '%t'); END $$`, scan, !indexOnly)); err != nil {
			t.Fatal(err)
		}
	}
	e.pool.Reset()
}

// matrixStand is one way a round is forced: the row held, the order the two
// sides come in, the order of the rows a side takes several of.
type matrixStand struct {
	hold        string
	writerFirst bool
	layout      int
}

// stands of a cell: one per row the writer can wait at, the writer first; all
// of them for the key that created the project and set both secrets, and for
// every key of another tenant with a part in it where the writer takes a
// secret: there the part decides which rows the two sides share.
func (w matrixWriter) stands(own, created, token, webhook bool) (out []matrixStand) {
	secrets, both, layouts := slices.Contains(w.holds, holdToken), token && webhook, 1
	switch {
	case secrets && both:
		layouts = 2
	case w.issues != "":
		layouts = 3
	}
	full := both && created || secrets && !own && (created || token || webhook)
	for _, hold := range w.holds {
		for layout := range layouts {
			for _, writerFirst := range []bool{true, false} {
				if full || writerFirst && layout == layouts-1 {
					out = append(out, matrixStand{hold, writerFirst, layout})
				}
			}
		}
	}
	return out
}

func TestProjectWritersBesideATenantDelete(t *testing.T) {
	repeat := lockRounds(t)
	only := os.Getenv("CTX_LOCK_WRITER") // part of a writer's name
	for i, first := range []string{"secrets", "projects"} {
		t.Run(first+" first", func(t *testing.T) {
			t.Parallel()
			e := newMatrixEnv(t, first)
			n, cells, rounds, dead := 0, 0, 0, 0
			for r := range repeat {
				e.plans(t, (i+r)%2 == 1)
				for _, w := range e.writer {
					if !strings.Contains(w.name, only) {
						continue
					}
					for _, own := range []bool{true, false} {
						tenant := map[bool]string{true: "its tenant's delete", false: "another tenant's delete"}[own]
						for _, role := range matrixRoles {
							cells++
							t.Run(w.name+"/"+tenant+"/the key "+role.name, func(t *testing.T) {
								for _, s := range w.stands(own, role.created, role.token, role.webhook) {
									n++
									rounds++
									r := e.build(t, fmt.Sprintf("mx%c%d", first[0], n), own, role.created, role.token, role.webhook, w.issues, s.layout)
									if e.round(t, r, w, s.hold, s.writerFirst) {
										dead++
										t.Errorf("a deadlock: %q held, writer first %v, layout %d", s.hold, s.writerFirst, s.layout)
									}
								}
							})
						}
					}
				}
			}
			t.Logf("%d cells, %d rounds, %d deadlocks; the database counts %d", cells, rounds, dead, e.deadlocks(t))
			if e.deadlocks(t) != 0 {
				t.Error("the database counted a deadlock")
			}
		})
	}
}

// A row that names the going key only since the key step took its locks is not
// taken out of order: the step's first transaction holds no key gate, and a
// request of that key rotated a project's webhook secret while the step held
// the project's token and waited for another secret. A project delete holds the
// webhook secret then and waits for the token; the step leaves that secret to
// its second pass, behind the key's gate.
func TestAKeyStepWritesOnlyTheSecretsItLocked(t *testing.T) {
	e := newMatrixEnv(t, "secrets")
	ctx := context.Background()
	q := e.build(t, "late", false, false, true, false, "", 0) // the going key set its token
	other := e.build(t, "laterow", false, false, false, false, "", 0)
	if err := e.m.SetToken(q.going, other.p, "by the going key"); err != nil { // and a younger one
		t.Fatal(err)
	}
	tx, err := e.conn.Begin(ctx) //nolint:forbidigo // the row is held across steps of the test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if tag, err := tx.Exec(ctx, holdToken, other.p.ID, q.goingID); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("hold: %v %v", tag, err)
	}
	var since time.Time
	if err := e.watch.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	var errPrune, errDelete error
	pruned, deleted := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(pruned)
		errPrune = store.PruneTenant(ctx, e.pool, q.deleted, store.APIStamp("", "late"))
	}()
	e.stands(t, since, pruned)
	if err := e.webhookSecret(q.going, q.p, true); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(deleted)
		_, errDelete = store.DeleteProject(e.saCtx, e.pool, q.p.ID)
	}()
	e.stands(t, since, pruned, deleted)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	within(t, "the tenant delete", (<-chan struct{})(pruned))
	within(t, "the project delete", (<-chan struct{})(deleted))
	if errPrune != nil || errDelete != nil || e.deadlocks(t) != 0 {
		t.Errorf("tenant delete %v, project delete %v, %d deadlock(s) — want both done", errPrune, errDelete, e.deadlocks(t))
	}
}
