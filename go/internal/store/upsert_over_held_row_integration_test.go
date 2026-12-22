//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestUpsertComputesTheFullTextVectorsOnce (#525): an upsert computes
// the two full-text vectors of a block when it stores a text the block did not
// hold, and then once. RED before: over a row that was there the INSERT
// computed them for the row it proposed, and the DO UPDATE computed them again
// for a changed content; for an unchanged one the first computation was for
// nothing. The trigger function is replaced by one that counts its calls.
func TestUpsertComputesTheFullTextVectorsOnce(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		CREATE SEQUENCE fulltext_calls;
		ALTER FUNCTION context_blocks_fulltext() RENAME TO context_blocks_fulltext_kept;
		CREATE FUNCTION context_blocks_fulltext() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM nextval('fulltext_calls');
			NEW.ts_de := to_tsvector('pg_catalog.german', coalesce(NEW.title::text, '') || ' ' || NEW.content);
			NEW.ts_en := to_tsvector('pg_catalog.english', coalesce(NEW.title::text, '') || ' ' || NEW.content);
			RETURN NEW;
		END $$;
		CREATE OR REPLACE TRIGGER trg_block_fulltext BEFORE INSERT OR UPDATE OF ts_de, ts_en ON context_blocks
			FOR EACH ROW EXECUTE FUNCTION context_blocks_fulltext();
		CREATE OR REPLACE TRIGGER trg_block_fulltext_text BEFORE UPDATE OF title, content ON context_blocks FOR EACH ROW
			WHEN (OLD.title IS DISTINCT FROM NEW.title OR OLD.content IS DISTINCT FROM NEW.content)
			EXECUTE FUNCTION context_blocks_fulltext();`); err != nil {
		t.Fatal(err)
	}
	last := int64(1) // the sequence's first value
	calls := func() int64 {
		t.Helper()
		var v int64
		if err := pool.QueryRow(ctx, `SELECT nextval('fulltext_calls')`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		n := v - last
		last = v + 1
		return n
	}
	single := func(content string, tags ...string) error {
		_, err := store.UpsertBlock(ctx, pool, "c", "single", content, tags, nil, "private", true, store.SensitivityWrite{}, "")
		return err
	}
	batch := func(content string, tags ...string) error {
		_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{Category: "c", Title: "batch", Content: content, Tags: tags, Scope: "private", ScopeExplicit: true}}, "", nil, nil)
		return err
	}
	for _, c := range []struct {
		name string
		do   func() error
		want int64
	}{
		{"a new block", func() error { return single("the first text") }, 1},
		{"the same content with other tags", func() error { return single("the first text", "a") }, 0},
		{"another content", func() error { return single("the second text") }, 1},
		{"a new block in a batch", func() error { return batch("the first text") }, 1},
		{"the same content with other tags in a batch", func() error { return batch("the first text", "a") }, 0},
		{"another content in a batch", func() error { return batch("the second text") }, 1},
	} {
		if err := c.do(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := calls(); got != c.want {
			t.Errorf("%s: the vectors were computed %d times, want %d", c.name, got, c.want)
		}
	}
	var stale int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks
		WHERE ts_de IS DISTINCT FROM to_tsvector('german', coalesce(title::text, '') || ' ' || content)
		   OR ts_en IS DISTINCT FROM to_tsvector('english', coalesce(title::text, '') || ' ' || content)`).Scan(&stale); err != nil || stale != 0 {
		t.Errorf("%d blocks carry the vectors of another text (err %v)", stale, err)
	}
}

// TestUpsertOverAHeldRowIsTheConflictBranch: the two forms of an upsert over
// a row that is there — the UPDATE of the held row, and the DO UPDATE an INSERT
// ends in when another writer created the row meanwhile — leave the same row and
// answer the same block, over every intent a write can carry.
func TestUpsertOverAHeldRowIsTheConflictBranch(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	prov := func(arm string) map[string]any {
		return map[string]any{"provenance": map[string]any{"v": 1, "arm": arm, "stratum": "s"}, "k": "of the write"}
	}
	secret := "aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	stored := []struct {
		name, content, typ string
		metadata           map[string]any
		sens               store.SensitivityWrite
	}{
		{name: "a knowledge block", content: "the stored text", metadata: map[string]any{"k": "stored", "own": 1}},
		{name: "a manual one", content: "the stored text", typ: "reference", sens: store.SensitivityWrite{Value: backends.SensPersonal, Manual: true}},
		{name: "a derivative", content: "the stored text", metadata: prov("arm-a"), sens: store.SensitivityWrite{Value: backends.SensInternal, Derived: true}},
		{name: "an issue", content: "the stored text", typ: store.IssueTypeName, metadata: map[string]any{"milestone": ""}},
	}
	writes := []struct {
		name, content, typ string
		tags               []string
		metadata           map[string]any
		sens               store.SensitivityWrite
		explicit           bool
	}{
		{name: "the same content", content: "the stored text", tags: []string{"t"}, metadata: map[string]any{"k": "new"}, explicit: true},
		{name: "another content am 12.03.2026", content: "another text of 2026-03-12", tags: []string{"t", "u"}, metadata: map[string]any{"k": "new"}, explicit: true},
		{name: "without a scope", content: "another text"},
		{name: "a type", content: "another text", typ: "reference", explicit: true},
		{name: "manual, higher", content: "another text", sens: store.SensitivityWrite{Value: backends.SensCredentials, Manual: true}, explicit: true},
		{name: "manual, lower", content: "another text", sens: store.SensitivityWrite{Value: backends.SensPublic, Manual: true}, explicit: true},
		{name: "internal", content: "another text", sens: store.SensitivityWrite{Value: backends.SensInternal}, explicit: true},
		{name: "a secret", content: secret, explicit: true},
		{name: "derived by its own arm", content: "another text", metadata: prov("arm-a"), sens: store.SensitivityWrite{Value: backends.SensPersonal, Derived: true}, typ: "insight", explicit: true},
		{name: "derived by another arm", content: "another text", metadata: prov("arm-b"), sens: store.SensitivityWrite{Value: backends.SensPersonal, Derived: true}, explicit: true},
	}
	// The row and the answer without what two rows never share.
	bare := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"id", "category", "created_at", "updated_at"} {
			delete(m, k)
		}
		out, _ := json.Marshal(m)
		return string(out)
	}
	n, refused := 0, 0
	for i, st := range stored {
		for j, w := range writes {
			var rows, answers, errs [2]string
			for form, category := range []string{"held", "conflict"} {
				title := fmt.Sprintf("row %d-%d", i, j)
				// The arm types and the issue's are written as their own writers do.
				if _, err := store.UpsertBlock(ctx, pool, category, title, st.content, []string{"old"}, st.metadata, "private", true, st.sens, st.typ); err != nil {
					t.Fatalf("%s: %v", st.name, err)
				}
				write := store.UpsertBlock
				if form == 1 {
					write = store.UpsertOnConflictForTest
				}
				b, err := write(ctx, pool, category, title, w.content, w.tags, w.metadata, "private", w.explicit, w.sens, w.typ)
				if err != nil {
					errs[form] = err.Error()
				} else {
					answers[form] = bare(b)
				}
				var row map[string]any
				if err := pool.QueryRow(ctx, `SELECT to_jsonb(b) FROM context_blocks b WHERE category = $1 AND title = $2`, category, title).Scan(&row); err != nil {
					t.Fatal(err)
				}
				rows[form] = bare(row)
			}
			n++
			if errs[0] != "" {
				refused++
			}
			if errs[0] != errs[1] || answers[0] != answers[1] || rows[0] != rows[1] {
				t.Errorf("%s, written with %s:\n  held     %s %s\n           %s\n  conflict %s %s\n           %s",
					st.name, w.name, errs[0], answers[0], rows[0], errs[1], answers[1], rows[1])
			}
		}
	}
	if refused == 0 || refused == n {
		t.Fatalf("%d of %d writes were refused: the matrix does not reach both answers", refused, n)
	}
}
