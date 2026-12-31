//go:build integration

package packfmt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// storeRow is what a pack carries of one row of the store.
type storeRow struct {
	id, category, title, content, typeName, sensitivity, parent string
	tags                                                        []string
	created, updated                                            time.Time
	metadata                                                    []byte
}

func storeRows(t *testing.T, pool *pgxpool.Pool) []storeRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT id::text, category, title, content, type_name, sensitivity,
		COALESCE(parent_id::text, ''), COALESCE(tags, '{}'), created_at, updated_at, COALESCE(metadata, '{}')::text
		FROM context_blocks ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (storeRow, error) {
		var r storeRow
		err := row.Scan(&r.id, &r.category, &r.title, &r.content, &r.typeName, &r.sensitivity, &r.parent, &r.tags, &r.created, &r.updated, &r.metadata)
		return r, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

const stampLayout = "2006-01-02T15:04:05.999999Z"

// file is the row as a block file of a pack.
func (r storeRow) file() string {
	var b strings.Builder
	fmt.Fprintf(&b, "---\nid: %s\ncategory: %s\ntitle: %s\n", r.id, headerText(r.category, false), headerText(r.title, false))
	if len(r.tags) > 0 {
		tags := make([]string, len(r.tags))
		for i, tag := range r.tags {
			tags[i] = headerText(tag, true)
		}
		fmt.Fprintf(&b, "tags: [%s]\n", strings.Join(tags, ", "))
	}
	fmt.Fprintf(&b, "type: %s\nsensitivity: %s\ncreated_at: %s\nupdated_at: %s\n", r.typeName, r.sensitivity,
		r.created.UTC().Format(stampLayout), r.updated.UTC().Format(stampLayout))
	if r.parent != "" {
		fmt.Fprintf(&b, "parent: %s\n", r.parent)
	}
	fmt.Fprintf(&b, "metadata: %s\n---\n%s", r.metadata, r.content)
	return b.String()
}

// What the store's own writers store is a valid part of a pack and comes back
// from it byte for byte: a category, a title and a tag with any character but
// NUL, an empty one, an updated_at before the created_at, and one category and
// title of an archived block, of a live one and of one in another scope.
func TestPackCarriesWhatAStoreHolds(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	scopes := []string{"private"}
	put := func(category, title string, tags []string) string {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, category, title, "text of "+title, tags, map[string]any{"source": "test\n"}, "private", false, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("category %q, title %q, tags %q: %v", category, title, tags, err)
		}
		return b.ID
	}
	for i, c := range storeTexts {
		put("title", "t"+c.text, nil)
		put("c"+c.text, "category", nil)
		put("tag", fmt.Sprint(i), []string{c.text, "x", c.text})
		if c.text != "" {
			put(c.text, c.text, nil)
		}
	}
	// An update takes the empty text for a title and for a category.
	empty := ""
	for _, data := range []store.UpdateBlockData{{Title: &empty}, {Category: &empty}, {Title: &empty, Category: &empty}} {
		if _, _, err := store.UpdateBlock(ctx, pool, put("empty", "soon"+fmt.Sprint(data.Title != nil, data.Category != nil), nil), data, scopes); err != nil {
			t.Fatal(err)
		}
	}
	// A write stamps updated_at with the start of its transaction. One that
	// begins before a block is there may still write it.
	early, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = early.Rollback(ctx) }()
	child, parent := put("late", "child", nil), put("late", "parent", nil)
	if err := store.PutBlockParent(ctx, early, child, parent, scopes); err != nil {
		t.Fatal(err)
	}
	if err := early.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteBlock(ctx, pool, put("shared", "pair", nil), scopes); err != nil {
		t.Fatal(err)
	}
	put("shared", "pair", nil)
	if _, err := store.UpsertBlock(ctx, pool, "shared", "pair", "text", nil, nil, "shared", true, store.SensitivityWrite{}, ""); err != nil {
		t.Fatal(err)
	}
	// NUL is the one character no text of the store holds.
	var pgErr *pgconn.PgError
	if _, err := store.UpsertBlock(ctx, pool, "nul", "a\x00b", "x", nil, nil, "private", false, store.SensitivityWrite{}, ""); !errors.As(err, &pgErr) || pgErr.Code != "22021" {
		t.Fatalf("a title with NUL: %v, want SQLSTATE 22021", err)
	}

	rows := storeRows(t, pool)
	f := &fixture{files: map[string]string{}, before: func(m *Manifest) { m.Ceiling = "credentials" }}
	for _, r := range rows {
		f.order = append(f.order, r.id)
		f.files[blockPath(r.id)] = r.file()
	}
	dir := f.write(t)
	rep := verifyDir(t, dir)
	wantOnly(t, rep)
	if want := 4*len(storeTexts) - 1 + 3 + 2 + 3; rep.Blocks != want {
		t.Fatalf("%d blocks, want %d", rep.Blocks, want)
	}
	before, emptyTitles, emptyCategories, pairs := 0, 0, 0, 0
	for _, r := range rows {
		data, err := os.ReadFile(filepath.Join(dir, blockPath(r.id)))
		if err != nil {
			t.Fatal(err)
		}
		fm, content, err := ParseFrontmatter(data)
		if err != nil {
			t.Fatal(err)
		}
		if fm.ID != r.id || fm.Category != r.category || fm.Title != r.title || !slices.Equal(fm.Tags, r.tags) || fm.Parent != r.parent ||
			fm.Type != r.typeName || fm.Sensitivity != r.sensitivity || string(fm.Metadata) != string(r.metadata) || string(content) != r.content {
			t.Fatalf("the block came back as %+v %q, the store holds %+v", fm, content, r)
		}
		for stamp, at := range map[string]time.Time{fm.CreatedAt: r.created, fm.UpdatedAt: r.updated} {
			if got, err := time.Parse(time.RFC3339Nano, stamp); err != nil || !got.Equal(at) {
				t.Fatalf("%s came back as %s (%v)", at, stamp, err)
			}
		}
		if !json.Valid(fm.Metadata) {
			t.Fatalf("metadata %s", fm.Metadata)
		}
		if r.updated.Before(r.created) {
			before++
		}
		if r.title == "" {
			emptyTitles++
		}
		if r.category == "" {
			emptyCategories++
		}
		if r.category == "shared" && r.title == "pair" {
			pairs++
		}
	}
	// The store does hold what this test is about.
	if before != 1 || emptyTitles != 2 || emptyCategories != 2 || pairs != 3 {
		t.Fatalf("%d blocks updated before they were created, %d empty titles, %d empty categories, %d blocks of one pair, want 1, 2, 2 and 3", before, emptyTitles, emptyCategories, pairs)
	}
}
