//go:build integration

package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

const migration199File = "199_dream_keywords_json_artifacts.sql"

// TestMigration199 applies migration 199 (issue #604) to a database at 198:
// the blocks whose dream keyword 1 is concepts, keywords or error, that hold
// the keyword true anywhere, or that hold a keyword longer than 60
// characters — an archived one included — lose their keywords and the stamp,
// and nothing else of their rows changes (updated_at included); the blocks
// whose keywords are terms keep keywords and stamp, also where concepts or
// error stands at a later position, where a word is spelled with a capital,
// and where a keyword is exactly 60 characters long (umlauts counted as one
// character each, so 60 characters of more than 60 bytes stay). A second
// application writes no row.
func TestMigration199(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, 198)
	testdb.StoreColumns(t, pool)

	cases := []struct {
		title    string
		keywords []string
		archived bool
		reset    bool
	}{
		{"m199 concepts", []string{"concepts", "flash attention", "KV cache", "prompt eviction"}, false, true},
		{"m199 keywords", []string{"keywords", "Traefik", "ACME", "TLS Termination"}, false, true},
		{"m199 error", []string{"error", "message", "The model's maximum context length is 32768 tokens.", "type", "invalid_request_error"}, false, true},
		{"m199 true", []string{"true", "true", "true", "true"}, false, true},
		{"m199 archived", []string{"concepts", "glacier survey", "upper valley"}, true, true},
		{"m199 terms", []string{"flash attention", "KV cache", "prompt eviction"}, false, false},
		{"m199 later", []string{"Error budget", "concepts", "error"}, false, false},
		{"m199 true later", []string{"Reverse Proxy", "true", "TLS Termination"}, false, true},
		{"m199 longer than 60", []string{"Reverse Proxy", strings.Repeat("x", 61)}, false, true},
		{"m199 exactly 60", []string{"Reverse Proxy", strings.Repeat("x", 60)}, false, false},
		{"m199 umlauts 60", []string{"Reverse Proxy", strings.Repeat("ä", 60)}, false, false},
		{"m199 capital", []string{"Keywords", "SEO", "ranking"}, false, false},
		{"m199 none", nil, false, false},
	}
	ids := make([]string, len(cases))
	for i, c := range cases {
		b, err := store.UpsertBlock(ctx, pool, "m199", c.title, "body of "+c.title, nil, nil, "m199", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("write %s: %v", c.title, err)
		}
		ids[i] = b.ID
		if c.keywords != nil {
			// The dream's keyword write (dream.go, step 2).
			if _, err := pool.Exec(ctx,
				`UPDATE context_blocks SET dream_keywords = $2, dream_keywords_generated_at = now() WHERE id = $1`,
				b.ID, c.keywords); err != nil {
				t.Fatal(err)
			}
		}
		if c.archived {
			if _, err := store.DeleteBlock(ctx, pool, b.ID, []string{"m199"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	rest := func(id string) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx,
			`SELECT (to_jsonb(b) - 'dream_keywords' - 'dream_keywords_generated_at')::text FROM context_blocks b WHERE id = $1`,
			id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	keywordsOf := func(id string) ([]string, bool) {
		t.Helper()
		var kws []string
		var stamped bool
		if err := pool.QueryRow(ctx,
			`SELECT dream_keywords, dream_keywords_generated_at IS NOT NULL FROM context_blocks WHERE id = $1`,
			id).Scan(&kws, &stamped); err != nil {
			t.Fatal(err)
		}
		return kws, stamped
	}
	before := make([]string, len(ids))
	for i, id := range ids {
		before[i] = rest(id)
		if kws, stamped := keywordsOf(id); !slices.Equal(kws, cases[i].keywords) || stamped != (cases[i].keywords != nil) {
			t.Fatalf("fixture %s: keywords %q (stamped %v) before 199, want %q", cases[i].title, kws, stamped, cases[i].keywords)
		}
	}

	if err := store.RunMigrationsUpTo(ctx, pool, 199); err != nil {
		t.Fatalf("run migrations: %v", err)
	}

	for i, c := range cases {
		kws, stamped := keywordsOf(ids[i])
		switch {
		case c.reset && (kws != nil || stamped):
			t.Errorf("%s: keywords %q (stamped %v) after 199, want NULL and no stamp", c.title, kws, stamped)
		case !c.reset && (!slices.Equal(kws, c.keywords) || stamped != (c.keywords != nil)):
			t.Errorf("%s: keywords %q (stamped %v) after 199, want %q unchanged", c.title, kws, stamped, c.keywords)
		}
		if got := rest(ids[i]); got != before[i] {
			t.Errorf("%s: 199 changed more than the keywords:\n before %s\n after  %s", c.title, before[i], got)
		}
	}

	body, err := migrations.FS.ReadFile(migration199File)
	if err != nil {
		t.Fatalf("read %s: %v", migration199File, err)
	}
	fingerprint := m182Fingerprint(t, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, string(body)); err != nil {
		t.Fatalf("second application: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if m182Fingerprint(t, pool) != fingerprint {
		t.Error("the second application of 199 wrote rows of context_blocks")
	}
}
