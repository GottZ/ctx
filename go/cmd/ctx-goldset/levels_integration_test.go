//go:build integration

// Issue #750: every subcommand that shows a model something of a block sends it
// at the block's effective level, its sensitivity raised by the floor of its
// scope, and sends nothing to a backend whose trust does not admit it. Up to
// 5.103.123 ctx-goldset read neither: a block of any level went to every
// on-prem backend row.
//
//	go test -tags=integration ./cmd/ctx-goldset/ -run TestNothingGoesOutAboveTheBackendsTrust -count=1 -v
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/goldset"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestNothingGoesOutAboveTheBackendsTrust(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const scope, other, backend = "gst:notes", "gst:home", "gst-lan"
	ctx := context.Background()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		answer := fmt.Sprintf("What was decided on 2026-01-05 about topic %d?", calls.Load())
		if bytes.Contains(body, []byte("You judge retrieval relevance")) {
			answer = "1"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": answer}}}})
	}))
	t.Cleanup(model.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO context_backends (name, base_url, protocol, provider_class, scope, trust, locality, roles, model_map)
	      VALUES ($1, $2, 'openai', 'generic', '_global', 'no-credentials', 'lan', '{chat}', '{"default":{"model":"m"}}')`, backend, model.URL)
	tenant, err := store.CreateTenant(ctx, pool, "gst", "gst")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{scope, other} {
		if _, err := store.AssignTenantScope(ctx, pool, tenant.ID, s, nil); err != nil {
			t.Fatal(err)
		}
	}
	ids := make([]string, 0, 4)
	for i := range 4 {
		b, err := store.UpsertBlock(ctx, pool, "gst", fmt.Sprintf("gst note %d", i), fmt.Sprintf("body of the note %d, long enough to ask about", i),
			[]string{"gsttag"}, nil, scope, true, store.SensitivityWrite{Value: backends.SensInternal}, "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, b.ID)
	}
	report, err := store.UpsertBlock(ctx, pool, "gst", "Report 2026-01-05", "the report of the day, long enough to ask about", nil, nil, scope, true,
		store.SensitivityWrite{Value: backends.SensInternal}, "")
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE context_blocks SET type_name = 'audit-trail', lifecycle_state = 'synthesis' WHERE id = $1`, report.ID)
	exec(`INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, scope) VALUES ($1, $2, 'topical', 0.9, $3)`, ids[0], ids[1], scope)
	var cluster string
	if err := pool.QueryRow(ctx, `INSERT INTO graph_cluster_node (cluster_id, scope, size, repr_block_id, repr_title)
	      VALUES (gen_random_uuid(), $1, 4, $2, 'gst cluster') RETURNING cluster_id::text`, scope, ids[0]).Scan(&cluster); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		exec(`INSERT INTO graph_cluster_member (block_id, cluster_id, scope) VALUES ($1, $2, $3)`, id, cluster, scope)
	}

	slices := slicesOpts{n: 1, minContent: 10, backend: backend, concurrency: 1, timeoutSec: 10, maxGold: 50}
	runs := []struct {
		name string
		run  func(c *common) error
	}{
		{"q", func(c *common) error {
			return cmdQ(c, qOpts{n: 5, minContent: 10, concurrency: 1, backend: backend, checkFrac: 0.1})
		}},
		{"sess", func(c *common) error { return cmdSess(c, slices, 1) }},
		{"mh", func(c *common) error { return cmdMH(c, slices) }},
		{"glob", func(c *common) error { return cmdGlob(c, slices, 2, 5) }},
		{"glob-konstr", func(c *common) error { return cmdGlobKonstr(c, slices, 2, 5) }},
		{"judge", func(c *common) error {
			gstTemplate(t, c.dir, ids)
			return cmdJudge(c, judgeOpts{llm: true, template: "tpl.jsonl", key: "key.json", out: "judged", stampName: goldset.FileStamp, backend: backend, timeoutSec: 10})
		}},
	}
	all := func(t *testing.T, step string, refused bool) {
		t.Run(step, func(t *testing.T) {
			for _, r := range runs {
				t.Run(r.name, func(t *testing.T) {
					calls.Store(0)
					err := r.run(&common{dir: t.TempDir(), allowOutside: true, dsn: dsn, seed: 1, splitSeed: 1})
					switch n := calls.Load(); {
					case refused && (!errors.Is(err, goldset.ErrAboveTrust) || n != 0):
						t.Errorf("err %v after %d calls, want ErrAboveTrust and none", err, n)
					case !refused && (err != nil || n == 0):
						t.Errorf("err %v after %d calls, want a run", err, n)
					}
				})
			}
		})
	}

	all(t, "internal_blocks", false)

	// The floor of the scope, set at another scope of its owner.
	floor, _ := json.Marshal(map[string]string{scope: string(backends.SensCredentials)})
	raw, _ := json.Marshal(string(floor))
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return store.UpsertSetting(ctx, tx, settings.ScopeFloorKey, other, raw, nil)
	}); err != nil {
		t.Fatal(err)
	}
	all(t, "the_owners_floor", true)

	// A floor row that cannot be read is no "no floor".
	exec(`UPDATE context_settings SET value = '"{\"gst:notes\":\"bogus\"}"' WHERE key = $1 AND scope = $2`, settings.ScopeFloorKey, other)
	t.Run("an_unreadable_floor", func(t *testing.T) {
		calls.Store(0)
		err := cmdQ(&common{dir: t.TempDir(), allowOutside: true, dsn: dsn, seed: 1}, qOpts{n: 5, minContent: 10, concurrency: 1, backend: backend})
		if !errors.Is(err, settings.ErrOwnerConfigFallback) || calls.Load() != 0 {
			t.Errorf("err %v after %d calls, want the unread floor and none", err, calls.Load())
		}
	})
	exec(`DELETE FROM context_settings WHERE key = $1 AND scope = $2`, settings.ScopeFloorKey, other)

	// One block above it among others ends the run before the first call.
	exec(`UPDATE context_blocks SET sensitivity = 'credentials' WHERE id = $1`, ids[3])
	t.Run("one_block_above", func(t *testing.T) {
		for _, i := range []int{0, len(runs) - 1} {
			calls.Store(0)
			if err := runs[i].run(&common{dir: t.TempDir(), allowOutside: true, dsn: dsn, seed: 1}); !errors.Is(err, goldset.ErrAboveTrust) || calls.Load() != 0 {
				t.Errorf("%s: err %v after %d calls, want ErrAboveTrust and none", runs[i].name, err, calls.Load())
			}
		}
	})

	// The level of the blocks themselves.
	exec(`UPDATE context_blocks SET sensitivity = 'credentials' WHERE scope = $1`, scope)
	all(t, "the_blocks_level", true)

	// A question of the judge counts at the level of a question.
	exec(`UPDATE context_blocks SET sensitivity = 'public' WHERE scope = $1`, scope)
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return store.UpsertSetting(ctx, tx, "pool.default_query_sensitivity", store.GlobalScope, json.RawMessage(`"credentials"`), nil)
	}); err != nil {
		t.Fatal(err)
	}
	t.Run("the_questions_level", func(t *testing.T) {
		calls.Store(0)
		if err := runs[len(runs)-1].run(&common{dir: t.TempDir(), allowOutside: true, dsn: dsn}); !errors.Is(err, goldset.ErrAboveTrust) || calls.Load() != 0 {
			t.Errorf("err %v after %d calls, want ErrAboveTrust and none", err, calls.Load())
		}
	})
}

// gstTemplate writes a judgement template with one question over ids, and its
// control key.
func gstTemplate(t *testing.T, dir string, ids []string) {
	t.Helper()
	sha := goldset.SHA256Hex("what?")
	line := func(m map[string]any) []byte {
		m["slice"], m["index"], m["query_sha256"] = goldset.SliceReal, 0, sha
		b, _ := json.Marshal(m)
		return append(b, '\n')
	}
	tpl := line(map[string]any{"kind": "query", "query": "what?", "candidates": len(ids)})
	for _, id := range ids {
		tpl = append(tpl, line(map[string]any{"kind": "candidate", "block_id": id, "title": "t", "excerpt": "e"})...)
	}
	key, _ := json.Marshal(goldset.PoolKey{Version: 1, ControlIDs: map[string][]string{goldset.CaseKey(goldset.SliceReal, 0, sha): ids[:1]}})
	for name, b := range map[string][]byte{"tpl.jsonl": tpl, "key.json": key} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
