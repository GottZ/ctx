//go:build integration

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/packexport"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// packFixture is a store with two scopes no tenant owns: the one an export is
// taken from and one beside it.
type packFixture struct {
	pool *pgxpool.Pool
	ids  map[string]string
}

const (
	packAdminKey  = "00000000-0000-7000-8000-000000000000"
	packTenantKey = "00000000-0000-7000-8000-000000000001"
	packScope     = "packexp-a"
	// packDefaultTenant owns the scope "private" of a fresh store.
	packDefaultTenant = "00000000-0000-0000-0000-0000000d3fa0"
	packBeside        = "packexp-b"
	// A key in the shape the credentials detector knows.
	packSecret = "AKIAIOSFODNN7EXAMPLE and aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
)

func (f *packFixture) put(t *testing.T, scope, title, level string, tags []string, metadata map[string]any) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), f.pool, "packexp", title, "text of "+title, tags, metadata, scope, true,
		store.SensitivityWrite{Value: backends.Sensitivity(level), Manual: true}, "")
	if err != nil {
		t.Fatalf("seed %s: %v", title, err)
	}
	f.ids[title] = b.ID
	return b.ID
}

func (f *packFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func newPackFixture(t *testing.T) *packFixture {
	t.Helper()
	f := &packFixture{pool: testdb.SetupTestDB(t), ids: map[string]string{}}
	// The keys of the tests: an export books a row for its key.
	for _, id := range []string{packAdminKey, packTenantKey} {
		f.exec(t, `WITH p AS (INSERT INTO context_principals (display_name) VALUES ('packexp') RETURNING id)
			INSERT INTO context_api_keys (id, key_hash, label, home_scope, allowed_scopes, principal_id)
			SELECT $1::uuid, 'packexp-hash-'||$1::text, 'packexp', $2, $3, p.id FROM p`, id, packScope, []string{packScope})
	}
	// Metadata with keys that stay on the instance, a number whose text must
	// survive, and characters a line of a pack never holds raw.
	f.put(t, packScope, "first", "public", []string{"keep", "a, b"}, map[string]any{
		"source": "docs\u007f\u202e", "is_meta": true, "guard_verdict": "keep", "n": 1.5,
	})
	f.put(t, packScope, "second", "public", []string{"keep"}, nil)
	f.put(t, packScope, "inner", "internal", nil, nil)
	f.put(t, packScope, "secret", "credentials", nil, nil)
	f.put(t, packScope, "leaky", "public", nil, nil)
	f.put(t, packScope, "insight", "public", nil, nil)
	f.put(t, packScope, "issue", "public", nil, nil)
	f.put(t, packScope, "agent", "public", nil, nil)
	f.put(t, packScope, "evidence", "public", nil, nil)
	f.put(t, packScope, "foreign", "public", nil, nil)
	f.put(t, packScope, "sourced", "public", nil, nil)
	f.put(t, packScope, "late", "public", nil, nil)
	f.put(t, packScope, "gone", "public", nil, nil)
	f.put(t, packBeside, "beside", "public", nil, nil)
	f.put(t, packBeside, "beside-inner", "internal", nil, nil)

	// What no write path of the store produces is set in the table: a secret
	// in a block that stayed public, the types and marks that keep a block
	// out, a time the format cannot spell.
	f.exec(t, `UPDATE context_blocks SET content = $2 WHERE id = $1`, f.ids["leaky"], packSecret)
	f.exec(t, `UPDATE context_blocks SET type_name = 'insight' WHERE id = $1`, f.ids["insight"])
	f.exec(t, `UPDATE context_blocks SET type_name = 'issue' WHERE id = $1`, f.ids["issue"])
	// evidence is of a type marked untrusted; agent was one and left it, which
	// the store records in untrusted_origin.
	kind := blocks0Type(t, f)
	f.exec(t, `UPDATE context_blocks SET type_name = 'tool-evidence' WHERE id = ANY($1::uuid[])`, []string{f.ids["agent"], f.ids["evidence"]})
	f.exec(t, `UPDATE context_blocks SET type_name = $2 WHERE id = $1`, f.ids["agent"], kind)
	// foreign is of a type that only a row of the scope marks untrusted: the
	// registry of a caller homed elsewhere does not know it.
	f.exec(t, `INSERT INTO context_block_types (name, scope, config) VALUES ('pack-foreign', $1, '{"retrieval": {"untrusted": true}}')`, packScope)
	f.exec(t, `UPDATE context_blocks SET type_name = 'pack-foreign' WHERE id = $1`, f.ids["foreign"])
	f.exec(t, `UPDATE context_blocks SET metadata = '{"provenance": {"sources": []}}' WHERE id = $1`, f.ids["sourced"])
	f.exec(t, `UPDATE context_blocks SET created_at = '10000-01-01T00:00:00Z' WHERE id = $1`, f.ids["late"])
	f.exec(t, `UPDATE context_blocks SET parent_id = $2 WHERE id = $1`, f.ids["second"], f.ids["first"])
	f.exec(t, `UPDATE context_blocks SET parent_id = $2 WHERE id = $1`, f.ids["first"], f.ids["beside"])
	if _, err := store.DeleteBlock(context.Background(), f.pool, f.ids["gone"], []string{packScope}); err != nil {
		t.Fatal(err)
	}

	dream := func(source, target, relationship string) {
		f.exec(t, `INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope, pinned, rationale, dream_version, metadata)
			VALUES ($1, $2, $3, 0.7, 0.9, $4, true, $5, 3, '{"guard_note": 1, "why": "x"}')`,
			f.ids[source], f.ids[target], relationship, packScope, "because\u202eof")
	}
	dream("first", "second", "topical")
	dream("second", "first", "causal")
	dream("first", "beside", "factual")
	dream("first", "beside-inner", "factual")
	dream("first", "inner", "factual")
	dream("first", "leaky", "factual")
	dream("first", "gone", "factual")
	// A refused block with a link to a readable block of another scope: the
	// link stays behind with or without links_outward.
	dream("leaky", "beside", "factual")
	f.exec(t, `INSERT INTO context_structural_links (source_block_id, target_block_id, link_class, scope, origin)
		VALUES ($1, $2, 'references', $3, 'manual'), ($2, $1, 'Not A Class', $3, 'manual')`,
		f.ids["second"], f.ids["first"], packScope)
	return f
}

// export runs the route for body with the key ar and returns the status and
// the answer.
func (f *packFixture) export(t *testing.T, ar *auth.AuthResult, cfg *config.Config, body map[string]any) (int, []byte) {
	t.Helper()
	if cfg == nil {
		cfg = &config.Config{Pack: config.PackConfig{ExportCeiling: backends.SensPublic}}
	}
	h := NewPackExportHandler(f.pool, staticConfigStore{cfg: cfg}, blocktype.NewRegistry())
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/pack/export", bytes.NewReader(raw))
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
	rec := httptest.NewRecorder()
	h.HandleExport(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func packAdmin() *auth.AuthResult {
	return &auth.AuthResult{IsValid: true, IsAdmin: true, ApiKeyID: packAdminKey,
		HomeScope: packScope, ReadScopes: []string{packScope, packBeside}}
}

// receive writes the answer as a pack and returns what it held, by title.
func (f *packFixture) receive(t *testing.T, answer []byte) (res packexport.Result, blocks map[string]packfmt.Frontmatter, links []packfmt.Link, refused map[string]string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "pack")
	refused = map[string]string{}
	res, err := packexport.Receive(bytes.NewReader(answer), packexport.Pack{
		Out: out, Name: "runbooks", Version: 2, Title: "Runbooks", License: "proprietary",
		OnRefused: func(r packexport.Refusal) { refused[r.ID] = r.Code },
	})
	if err != nil {
		t.Fatalf("receive: %v\n%s", err, answer)
	}
	if !res.Report.OK() || !res.Written {
		t.Fatalf("the written pack: %+v", res.Report)
	}
	blocks = map[string]packfmt.Frontmatter{}
	entries, err := os.ReadDir(filepath.Join(out, "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(out, "blocks", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fm, content, err := packfmt.ParseFrontmatter(data)
		if err != nil {
			t.Fatal(err)
		}
		var stored string
		if err := f.pool.QueryRow(context.Background(), `SELECT content FROM context_blocks WHERE id = $1`, fm.ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if string(content) != stored {
			t.Errorf("block %s: content %q, the store holds %q", fm.Title, content, stored)
		}
		blocks[fm.Title] = fm
	}
	if data, err := os.ReadFile(filepath.Join(out, "links.jsonl")); err == nil {
		for _, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
			if bytes.ContainsAny(line, "\u007f") || strings.ContainsRune(string(line), 0x202e) {
				t.Errorf("a link line holds a raw control or bidi character: %q", line)
			}
			var link packfmt.Link
			if err := json.Unmarshal(line, &link); err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			links = append(links, link)
		}
	}
	return res, blocks, links, refused
}

func (f *packFixture) title(id string) string {
	for title, have := range f.ids {
		if have == id {
			return title
		}
	}
	return id
}

func (f *packFixture) ends(links []packfmt.Link) []string {
	var out []string
	for _, l := range links {
		out = append(out, l.Kind+" "+f.title(l.Source)+">"+f.title(l.Target)+" "+l.Relationship)
	}
	slices.Sort(out)
	return out
}

func titles(blocks map[string]packfmt.Frontmatter) []string {
	out := make([]string, 0, len(blocks))
	for title := range blocks {
		out = append(out, title)
	}
	slices.Sort(out)
	return out
}

// An export under the default ceiling holds the public blocks of the scope
// that no rule keeps out, and the links between them.
func TestPackExportDefault_Integration(t *testing.T) {
	f := newPackFixture(t)
	code, answer := f.export(t, packAdmin(), nil, map[string]any{"name": "runbooks", "scope": packScope})
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, answer)
	}
	res, blocks, links, refused := f.receive(t, answer)

	if got, want := titles(blocks), []string{"first", "second"}; !slices.Equal(got, want) {
		t.Fatalf("blocks %v, want %v", got, want)
	}
	if res.Head.Ceiling != "public" || res.End.Blocks != 2 {
		t.Errorf("head %+v, end %+v", res.Head, res.End)
	}
	wantLeft := map[string]int{
		packexport.CodeAboveCeiling: 2, packexport.CodeDerived: 2, packexport.CodeIssueDomain: 1,
		packexport.CodeUntrustedOrigin: 3, packexport.CodeDetectorHit: 1, packexport.CodeUnrepresentable: 2,
		// What links_outward would have added (first>beside and the parent of
		// first, beside), and the link of the refused leaky. The links to
		// blocks above the ceiling and to the archived one are not counted:
		// links_outward would not write them.
		packexport.CodeLinkOutside: 1, packexport.CodeParentOutside: 1, packexport.CodeLinkOfRefused: 2,
	}
	for code, n := range wantLeft {
		if res.End.LeftOut[code] != n {
			t.Errorf("left out %s: %d, want %d (all: %v)", code, res.End.LeftOut[code], n, res.End.LeftOut)
		}
	}
	if len(res.End.LeftOut) != len(wantLeft) {
		t.Errorf("left out %v, want the codes of %v", res.End.LeftOut, wantLeft)
	}
	if refused[f.ids["leaky"]] != packexport.CodeDetectorHit || refused[f.ids["late"]] != packexport.CodeUnrepresentable {
		t.Errorf("refusals %v, want the detector for leaky and the time for late", refused)
	}

	// The links of the pack: both ends in it. The structural row whose class
	// is no name is refused by itself.
	if got, want := f.ends(links), []string{"dream first>second topical", "dream second>first causal", "structural second>first references"}; !slices.Equal(got, want) {
		t.Fatalf("links %v, want %v", got, want)
	}
	for _, l := range links {
		if l.Kind != packfmt.KindDream {
			if l.Origin == nil || *l.Origin != "manual" || l.CreatedAt == nil {
				t.Errorf("structural link %+v", l)
			}
			continue
		}
		if l.Confidence == nil || *l.Confidence != 0.7 || l.RawConfidence == nil || *l.RawConfidence != 0.9 ||
			l.Pinned == nil || !*l.Pinned || l.DreamVersion == nil || *l.DreamVersion != 3 ||
			l.Rationale == nil || *l.Rationale != "because\u202eof" || string(l.Metadata) != `{"why":"x"}` || l.CreatedAt == nil {
			t.Errorf("dream link %+v (metadata %s)", l, l.Metadata)
		}
	}

	// A block carries its columns; the keys that stay on the instance do not
	// travel, and the number keeps its text.
	first := blocks["first"]
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(first.Metadata, &metadata); err != nil {
		t.Fatal(err)
	}
	if len(metadata) != 2 || string(metadata["n"]) != "1.5" || string(metadata["source"]) != `"docs\u007f\u202e"` {
		t.Errorf("metadata of first: %s", first.Metadata)
	}
	if !slices.Equal(first.Tags, []string{"keep", "a, b"}) || first.Sensitivity != "public" || first.Type == "" || first.CreatedAt == "" || first.UpdatedAt == "" {
		t.Errorf("first: %+v", first)
	}
	// The parent of first lies outside the pack and is not named; the parent
	// of second is first.
	if first.Parent != "" || blocks["second"].Parent != f.ids["first"] {
		t.Errorf("parents: first %q, second %q", first.Parent, blocks["second"].Parent)
	}
	if _, err := time.Parse("2006-01-02T15:04:05Z", res.Head.GeneratedAt); err != nil {
		t.Errorf("generated_at %q", res.Head.GeneratedAt)
	}
}

// The identities are the same in every export of one pack, differ between two
// names, and are not the instance id.
func TestPackExportIdentity_Integration(t *testing.T) {
	f := newPackFixture(t)
	head := func(name string) packexport.Head {
		t.Helper()
		_, answer := f.export(t, packAdmin(), nil, map[string]any{"name": name, "scope": packScope, "dry_run": true})
		res, err := packexport.Receive(bytes.NewReader(answer), packexport.Pack{DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		return res.Head
	}
	a, again, b := head("runbooks"), head("runbooks"), head("notes")
	instance, _, err := store.LoadInstanceIdentity(context.Background(), f.pool)
	if err != nil {
		t.Fatal(err)
	}
	if a.PackID != again.PackID || a.Source != again.Source {
		t.Errorf("two exports of one pack: %+v and %+v", a, again)
	}
	if a.PackID == b.PackID || a.Source != b.Source {
		t.Errorf("two names: %+v and %+v", a, b)
	}
	if a.PackID == instance || a.Source == instance || a.PackID == a.Source {
		t.Errorf("identities %+v beside the instance id %s", a, instance)
	}
}

// The ceiling of one export, the kinds a flag admits, the filters, and the
// links that go outward.
func TestPackExportSelection_Integration(t *testing.T) {
	f := newPackFixture(t)
	run := func(t *testing.T, cfg *config.Config, body map[string]any) (packexport.Result, []string, []string) {
		t.Helper()
		body["name"], body["scope"] = "runbooks", packScope
		code, answer := f.export(t, packAdmin(), cfg, body)
		if code != http.StatusOK {
			t.Fatalf("status %d: %s", code, answer)
		}
		res, blocks, links, _ := f.receive(t, answer)
		return res, titles(blocks), f.ends(links)
	}

	t.Run("a_ceiling_for_one_export", func(t *testing.T) {
		_, got, _ := run(t, nil, map[string]any{"sensitivity": "internal"})
		if want := []string{"first", "inner", "second"}; !slices.Equal(got, want) {
			t.Errorf("blocks %v, want %v", got, want)
		}
	})
	t.Run("the_settings_key_is_the_default", func(t *testing.T) {
		cfg := &config.Config{Pack: config.PackConfig{ExportCeiling: backends.SensInternal}}
		res, got, _ := run(t, cfg, map[string]any{})
		if want := []string{"first", "inner", "second"}; !slices.Equal(got, want) || res.Head.Ceiling != "internal" {
			t.Errorf("blocks %v under %q, want %v under internal", got, res.Head.Ceiling, want)
		}
	})
	t.Run("credentials_takes_the_block_with_the_secret", func(t *testing.T) {
		res, got, _ := run(t, nil, map[string]any{"sensitivity": "credentials"})
		if want := []string{"first", "inner", "leaky", "second", "secret"}; !slices.Equal(got, want) {
			t.Errorf("blocks %v, want %v", got, want)
		}
		if res.End.LeftOut[packexport.CodeDetectorHit] != 0 || res.End.LeftOut[packexport.CodeAboveCeiling] != 0 {
			t.Errorf("left out %v", res.End.LeftOut)
		}
	})
	t.Run("a_floor_of_the_scope_above_the_ceiling_takes_every_block_out", func(t *testing.T) {
		cfg := &config.Config{
			Pack: config.PackConfig{ExportCeiling: backends.SensPublic},
			Pool: config.PoolConfig{ScopeSensitivityFloor: config.ScopeFloor{packScope: backends.SensInternal}},
		}
		_, answer := f.export(t, packAdmin(), cfg, map[string]any{"name": "runbooks", "scope": packScope})
		res, err := packexport.Receive(bytes.NewReader(answer), packexport.Pack{Out: filepath.Join(t.TempDir(), "p"), Name: "runbooks", Version: 1, Title: "t", License: "l"})
		if !errors.Is(err, packexport.ErrNoBlocks) || res.End.LeftOut[packexport.CodeAboveCeiling] != 12 {
			t.Errorf("err %v, left out %v, want no block and all twelve above the ceiling", err, res.End.LeftOut)
		}
	})
	t.Run("a_floor_at_the_ceiling_is_the_level_the_blocks_are_written_at", func(t *testing.T) {
		// The operator declared the scope personal. Its public and internal
		// blocks go in under a ceiling of personal, and the pack says personal
		// for them: the target has no such floor.
		for _, ceiling := range []string{"personal", "credentials"} {
			cfg := &config.Config{
				Pack: config.PackConfig{ExportCeiling: backends.SensPublic},
				Pool: config.PoolConfig{ScopeSensitivityFloor: config.ScopeFloor{packScope: backends.SensPersonal}},
			}
			code, answer := f.export(t, packAdmin(), cfg, map[string]any{"name": "runbooks", "scope": packScope, "sensitivity": ceiling})
			if code != http.StatusOK {
				t.Fatalf("status %d: %s", code, answer)
			}
			_, blocks, _, _ := f.receive(t, answer)
			for title, want := range map[string]string{"first": "personal", "second": "personal", "inner": "personal"} {
				if got := blocks[title].Sensitivity; got != want {
					t.Errorf("ceiling %s: %s is written as %q, want %q", ceiling, title, got, want)
				}
			}
			if got, in := blocks["secret"].Sensitivity, ceiling == "credentials"; in && got != "credentials" || !in && got != "" {
				t.Errorf("ceiling %s: the credentials block is written as %q", ceiling, got)
			}
		}
	})
	t.Run("derived_and_issue_blocks_by_flag", func(t *testing.T) {
		_, got, _ := run(t, nil, map[string]any{"include_derived": true, "include_issues": true})
		if want := []string{"first", "insight", "issue", "second", "sourced"}; !slices.Equal(got, want) {
			t.Errorf("blocks %v, want %v", got, want)
		}
	})
	t.Run("filters", func(t *testing.T) {
		_, got, links := run(t, nil, map[string]any{"tags_all": []string{"keep", "a, b"}})
		if want := []string{"first"}; !slices.Equal(got, want) || len(links) != 0 {
			t.Errorf("blocks %v, links %v, want %v and no link", got, links, want)
		}
		_, got, _ = run(t, nil, map[string]any{"tags": []string{"keep"}, "types": []string{blocks0Type(t, f)}, "category": "packexp"})
		if want := []string{"first", "second"}; !slices.Equal(got, want) {
			t.Errorf("blocks %v, want %v", got, want)
		}
	})
	t.Run("links_outward", func(t *testing.T) {
		// beside is public and readable; beside-inner and inner are above the
		// ceiling, leaky is refused, gone is archived.
		res, _, links := run(t, nil, map[string]any{"links_outward": true})
		want := []string{"dream first>beside factual", "dream first>second topical", "dream second>first causal", "structural second>first references"}
		if !slices.Equal(links, want) {
			t.Errorf("links %v, want %v", links, want)
		}
		if res.End.LeftOut[packexport.CodeLinkOutside] != 0 || res.End.LeftOut[packexport.CodeParentOutside] != 0 || res.End.LeftOut[packexport.CodeLinkOfRefused] != 2 {
			t.Errorf("left out %v, want nothing outside and the two links of the refused block", res.End.LeftOut)
		}
		_, answer := f.export(t, packAdmin(), nil, map[string]any{"name": "runbooks", "scope": packScope, "links_outward": true})
		_, blocks, _, _ := f.receive(t, answer)
		if blocks["first"].Parent != f.ids["beside"] {
			t.Errorf("parent of first %q, want beside", blocks["first"].Parent)
		}
	})
	t.Run("outward_ends_at_the_scopes_the_key_reads", func(t *testing.T) {
		ar := packAdmin()
		ar.ReadScopes = []string{packScope}
		_, answer := f.export(t, ar, nil, map[string]any{"name": "runbooks", "scope": packScope, "links_outward": true})
		_, blocks, links, _ := f.receive(t, answer)
		if got := f.ends(links); slices.Contains(got, "dream first>beside factual") || blocks["first"].Parent != "" {
			t.Errorf("links %v, parent %q: a block the key does not read is named", got, blocks["first"].Parent)
		}
	})
}

func blocks0Type(t *testing.T, f *packFixture) string {
	t.Helper()
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT type_name FROM context_blocks WHERE id = $1`, f.ids["first"]).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// Who may export a scope, and what the route refuses before it reads.
func TestPackExportRefusals_Integration(t *testing.T) {
	f := newPackFixture(t)
	f.put(t, "private", "owned", "public", nil, nil)
	member := &auth.AuthResult{IsValid: true, ApiKeyID: packTenantKey, TenantID: packDefaultTenant,
		TenantRole: auth.RoleMember, HomeScope: "private", ReadScopes: []string{"private", packScope}}
	admin := *member
	admin.TenantRole = auth.RoleAdmin
	elsewhere := admin
	elsewhere.TenantID = "00000000-0000-7000-8000-00000000beef"

	cases := []struct {
		name string
		ar   *auth.AuthResult
		body map[string]any
		want int
	}{
		{"a tenant admin exports a scope of the tenant", &admin, map[string]any{"name": "p", "scope": "private"}, http.StatusOK},
		{"a member does not", member, map[string]any{"name": "p", "scope": "private"}, http.StatusForbidden},
		{"an admin of another tenant does not", &elsewhere, map[string]any{"name": "p", "scope": "private"}, http.StatusForbidden},
		{"a scope no tenant owns takes the server admin", &admin, map[string]any{"name": "p", "scope": packScope}, http.StatusForbidden},
		{"a scope the key does not read", packAdmin(), map[string]any{"name": "p", "scope": "private"}, http.StatusForbidden},
		{"no scope", packAdmin(), map[string]any{"name": "p"}, http.StatusBadRequest},
		{"a name that is none", packAdmin(), map[string]any{"name": "Pack_1", "scope": packScope}, http.StatusBadRequest},
		{"a level that is none", packAdmin(), map[string]any{"name": "p", "scope": packScope, "sensitivity": "secret"}, http.StatusBadRequest},
		{"no key", &auth.AuthResult{}, map[string]any{"name": "p", "scope": packScope}, http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			code, answer := f.export(t, c.ar, nil, c.body)
			if code != c.want {
				t.Fatalf("status %d, want %d: %s", code, c.want, answer)
			}
			if code != http.StatusOK && (bytes.Contains(answer, []byte(`"kind"`)) || !bytes.Contains(answer, []byte(`"success":false`))) {
				t.Errorf("a refusal that is no envelope: %s", answer)
			}
		})
	}
}

// An export holds a connection of the pool until its client has read it, so
// only so many run at a time, and of those a tenant holds its share; the next
// is answered 429 and told when to come back. Each one books a row that the
// read budget counts and that names who exported.
func TestPackExportBoundAndBooking_Integration(t *testing.T) {
	f := newPackFixture(t)
	cfg := &config.Config{Pack: config.PackConfig{ExportCeiling: backends.SensPublic}, Query: config.QueryConfig{RateLimitRead: 2}}
	h := NewPackExportHandler(f.pool, staticConfigStore{cfg: cfg}, blocktype.NewRegistry())
	if want := max(1, int(f.pool.Config().MaxConns)/4); h.places.total != want {
		t.Fatalf("%d exports at a time, want a quarter of the pool's %d connections", h.places.total, f.pool.Config().MaxConns)
	}
	call := func(ar *auth.AuthResult) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{"name": "runbooks", "scope": packScope, "sensitivity": "internal", "dry_run": true})
		req := httptest.NewRequest(http.MethodPost, "/api/pack/export", bytes.NewReader(raw))
		req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
		rec := httptest.NewRecorder()
		h.HandleExport(rec, req)
		return rec
	}
	booked := func() (n int) {
		t.Helper()
		// The row carries the principal of the key, as every row of the log
		// does that a reader attributes to a person.
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_access_log l
			WHERE l.api_key_id = $1::uuid AND l.action = 'query' AND l.block_id IS NULL
			  AND l.metadata->'pack_export'->>'scope' = $2 AND l.metadata->'pack_export'->>'ceiling' = 'internal'
			  AND l.principal_id = (SELECT k.principal_id FROM context_api_keys k WHERE k.id = $1::uuid)`, packAdminKey, packScope).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	tenant, _, _, err := store.TenantOfScope(context.Background(), f.pool, packScope)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(what, wantText string, held []func()) {
		t.Helper()
		rec := call(packAdmin())
		if rec.Code != http.StatusTooManyRequests || strings.Contains(rec.Body.String(), `"kind"`) || !strings.Contains(rec.Body.String(), wantText) {
			t.Fatalf("%s: %d %s", what, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "30" {
			t.Errorf("%s: Retry-After %q, want 30", what, got)
		}
		if n := booked(); n != 0 {
			t.Fatalf("%s: a refused export booked %d rows", what, n)
		}
		for _, release := range held {
			release()
		}
	}

	// Every place taken, by tenants other than the scope's: refused, and
	// nothing booked.
	var held []func()
	for i := range h.places.total {
		release, _ := h.places.take(fmt.Sprintf("other-%d", i))
		if release == nil {
			t.Fatalf("place %d of %d not given", i+1, h.places.total)
		}
		held = append(held, release)
	}
	refused("with every place taken", "as many as this instance runs", held)

	// The tenant's share taken by its own exports, places left: refused as
	// well, and told that it is the tenant's share.
	if h.places.share < h.places.total {
		held = nil
		for range h.places.share {
			release, _ := h.places.take(tenant)
			held = append(held, release)
		}
		refused("with the tenant's share taken", "exports of this tenant", held)
	}

	// Two exports are the key's read budget of two; the third is refused, and
	// every place is free again.
	for i := range 2 {
		if rec := call(packAdmin()); rec.Code != http.StatusOK {
			t.Fatalf("export %d: %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	if n := booked(); n != 2 {
		t.Errorf("two exports booked %d rows with the key's principal", n)
	}
	if rec := call(packAdmin()); rec.Code != http.StatusTooManyRequests {
		t.Errorf("past the read budget: %d %s", rec.Code, rec.Body.String())
	}
	if h.places.taken != 0 || len(h.places.by) != 0 {
		t.Errorf("%d places still taken after the exports ended (%v)", h.places.taken, h.places.by)
	}

	// A key deleted since it authenticated: the booking finds no key, the
	// answer is the 401 of any such request, and no line of an export.
	gone := packAdmin()
	gone.ApiKeyID = "0198c0de-0000-7000-8000-0000000000ff"
	if rec := call(gone); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), `"kind"`) {
		t.Errorf("a key deleted meanwhile: %d %s", rec.Code, rec.Body.String())
	}
	if h.places.taken != 0 {
		t.Errorf("%d places still taken after the refused key", h.places.taken)
	}
}

// flushRecorder records what had been written at each flush, and when the
// write deadline was set.
type flushRecorder struct {
	*httptest.ResponseRecorder
	atFlush []string
	mu      sync.Mutex
	setAt   []time.Time
	// first, when set, is closed at the first deadline: the answer has begun.
	first chan struct{}
}

func (r *flushRecorder) Flush() { r.atFlush = append(r.atFlush, r.Body.String()) }

func (r *flushRecorder) SetWriteDeadline(time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.setAt = append(r.setAt, time.Now()); len(r.setAt) == 1 && r.first != nil {
		close(r.first)
	}
	return nil
}

func (r *flushRecorder) sets() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.setAt)
}

// The head line reaches the client before the blocks are read: the first
// flush carries the head and nothing else.
func TestPackExportFlushesItsHead_Integration(t *testing.T) {
	f := newPackFixture(t)
	h := NewPackExportHandler(f.pool, staticConfigStore{cfg: &config.Config{Pack: config.PackConfig{ExportCeiling: backends.SensPublic}}}, blocktype.NewRegistry())
	raw, _ := json.Marshal(map[string]any{"name": "runbooks", "scope": packScope})
	req := httptest.NewRequest(http.MethodPost, "/api/pack/export", bytes.NewReader(raw))
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, packAdmin()))
	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.HandleExport(rec, req)
	if rec.Code != http.StatusOK || len(rec.atFlush) < 2 {
		t.Fatalf("status %d, %d flushes: want the head's and the end's", rec.Code, len(rec.atFlush))
	}
	first := rec.atFlush[0]
	if strings.Count(first, "\n") != 1 || !strings.Contains(first, `"kind":"head"`) {
		t.Errorf("at the first flush the answer held %q, want the head line alone", first)
	}
	if last := rec.atFlush[len(rec.atFlush)-1]; last != rec.Body.String() || !strings.Contains(last, `"kind":"end"`) {
		t.Errorf("the last flush did not carry the whole answer")
	}
}

// The write deadline of an export through the route: every line is written
// under a deadline of its own and leaves a new one behind, the deadline moves
// on while the store is waited for, and nothing moves it once the export has
// answered.
func TestPackExportMovesItsDeadline_Integration(t *testing.T) {
	f := newPackFixture(t)
	const window = 400 * time.Millisecond
	h := NewPackExportHandler(f.pool, staticConfigStore{cfg: &config.Config{Pack: config.PackConfig{ExportCeiling: backends.SensPublic}}}, blocktype.NewRegistry())
	h.window = window
	export := func(began chan struct{}) *flushRecorder {
		raw, _ := json.Marshal(map[string]any{"name": "runbooks", "scope": packScope})
		req := httptest.NewRequest(http.MethodPost, "/api/pack/export", bytes.NewReader(raw))
		req = req.WithContext(context.WithValue(req.Context(), authResultKey, packAdmin()))
		rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder(), first: began}
		h.HandleExport(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"kind":"end"`) {
			t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
		}
		return rec
	}

	// An export the store answers at once: a deadline before and after each
	// line and each flush, whatever the keeper adds.
	rec := export(nil)
	if lines, sets := strings.Count(rec.Body.String(), "\n"), len(rec.sets()); sets < 2*lines {
		t.Errorf("%d lines under %d deadlines, want one before and one after each", lines, sets)
	}

	// An export that waits for the store four windows long: the table of the
	// dream links, which its last statement reads, is held by another
	// transaction.
	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `LOCK TABLE context_dream_links IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	// The wait is measured from the first deadline of the answer, its head
	// line: what the route does before it answers (the owner of the scope,
	// the floors, the booking) is not under this deadline.
	const held = 4 * window
	began := make(chan struct{})
	type span struct{ from, until time.Time }
	released := make(chan span, 1)
	go func() {
		select {
		case <-began:
		case <-time.After(time.Minute):
			// No deadline at all: let the export go, or it waits for good.
			_ = tx.Rollback(context.Background())
			released <- span{}
			return
		}
		from := time.Now()
		time.Sleep(held)
		until := time.Now()
		_ = tx.Rollback(context.Background())
		released <- span{from, until}
	}()
	rec = export(began)
	wait := <-released
	if wait.from.IsZero() {
		t.Fatal("the export set no deadline in a minute")
	}
	// While it waited the deadline was never left alone for a window.
	last, moved := wait.from, 0
	for _, at := range rec.sets() {
		if at.Before(wait.from) {
			continue
		}
		if at.After(wait.until) {
			break
		}
		if gap := at.Sub(last); gap >= window {
			t.Errorf("the deadline stood for %v during the wait, a window is %v", gap, window)
		}
		last = at
		moved++
	}
	if gap := wait.until.Sub(last); gap >= window || moved < 4 {
		t.Errorf("moved %d times in a wait of four windows, the last %v before its end", moved, gap)
	}
	// Answered, the export moves nothing more.
	n := len(rec.sets())
	time.Sleep(window)
	if after := len(rec.sets()); after != n {
		t.Errorf("the deadline was moved %d times after the export had answered", after-n)
	}
}

// What a tenant owns is counted and named for that tenant, whoever exports
// it: a server admin's export of a tenant's scope takes a place of the
// tenant's share, and the pack is the tenant's, not the one a scope without a
// tenant gives under the same name.
func TestPackExportOfATenantsScope_Integration(t *testing.T) {
	f := newPackFixture(t)
	h := NewPackExportHandler(f.pool, staticConfigStore{cfg: &config.Config{Pack: config.PackConfig{ExportCeiling: backends.SensPublic}}}, blocktype.NewRegistry())
	h.places = newPackExportPlaces(4)
	// A server admin: no tenant of its own, and it reads a scope of the
	// default tenant.
	ar := packAdmin()
	ar.ReadScopes = append(ar.ReadScopes, "private")
	call := func(scope string) (int, packexport.Head, string) {
		raw, _ := json.Marshal(map[string]any{"name": "runbooks", "scope": scope, "dry_run": true})
		req := httptest.NewRequest(http.MethodPost, "/api/pack/export", bytes.NewReader(raw))
		req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
		rec := httptest.NewRecorder()
		h.HandleExport(rec, req)
		var first packexport.Line
		if rec.Code == http.StatusOK {
			line, _, _ := strings.Cut(rec.Body.String(), "\n")
			if err := json.Unmarshal([]byte(line), &first); err != nil || first.Head == nil {
				t.Fatalf("first line %q: %v", line, err)
			}
			return rec.Code, *first.Head, rec.Body.String()
		}
		return rec.Code, packexport.Head{}, rec.Body.String()
	}
	_, unowned, _ := call(packScope)
	code, owned, body := call("private")
	if code != http.StatusOK {
		t.Fatalf("a server admin exports a tenant's scope: %d %s", code, body)
	}
	if owned.PackID == unowned.PackID || owned.Source != unowned.Source {
		t.Errorf("one name from a tenant's scope and from a scope without one: pack ids %s and %s, sources %s and %s; want two packs of one instance",
			owned.PackID, unowned.PackID, owned.Source, unowned.Source)
	}

	// The tenant's share taken: its scope is refused to the server admin as
	// well, and a scope no tenant owns is not.
	var held []func()
	for range h.places.share {
		release, _ := h.places.take(packDefaultTenant)
		held = append(held, release)
	}
	if code, _, body := call("private"); code != http.StatusTooManyRequests || !strings.Contains(body, "exports of this tenant") {
		t.Errorf("the tenant's scope with the tenant's share taken: %d %s", code, body)
	}
	if code, _, body := call(packScope); code != http.StatusOK {
		t.Errorf("a scope without a tenant beside a tenant's full share: %d %s", code, body)
	}
	for _, release := range held {
		release()
	}
	if h.places.taken != 0 {
		t.Errorf("%d places still taken", h.places.taken)
	}
}

// A lookup the plan of an export depends on that fails is a failure of the
// server: no export runs on a tenant or a floor that was not read.
func TestPackExportPlanFailsWithItsLookups_Integration(t *testing.T) {
	f := newPackFixture(t)
	cfg := &config.Config{Pack: config.PackConfig{ExportCeiling: backends.SensPublic}}
	h := NewPackExportHandler(f.pool, staticConfigStore{cfg: cfg}, blocktype.NewRegistry())

	// The owner of the scope, asked under a context that has ended.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if tenant, refusal := h.exportTenant(ended, packAdmin(), packScope); refusal == nil || refusal.err == nil {
		t.Errorf("the owner of the scope could not be read: tenant %q, refusal %+v; want the failure", tenant, refusal)
	}

	// The floors: their rows cannot be read.
	req := packExportRequest{Name: "runbooks", Scope: packScope}
	if _, refusal := h.plan(context.Background(), packAdmin(), cfg, req); refusal != nil {
		t.Fatalf("the plan with every table in place: %+v", refusal)
	}
	f.exec(t, `ALTER TABLE context_settings RENAME TO context_settings_away`)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `ALTER TABLE context_settings_away RENAME TO context_settings`)
	})
	if _, refusal := h.plan(context.Background(), packAdmin(), cfg, req); refusal == nil || refusal.err == nil {
		t.Errorf("the floors could not be read: refusal %+v; want the failure", refusal)
	}
	if code, answer := f.export(t, packAdmin(), cfg, map[string]any{"name": "runbooks", "scope": packScope}); code != http.StatusInternalServerError || bytes.Contains(answer, []byte(`"kind"`)) {
		t.Errorf("an export whose floors could not be read: %d %s", code, answer)
	}
}

// The three statements of an export read one snapshot: a block written while
// the export runs is in none of them.
func TestPackExportOneSnapshot_Integration(t *testing.T) {
	f := newPackFixture(t)
	q := store.PackExportQuery{Scope: packScope, Ceiling: store.SearchSensitivityCeiling{Max: backends.SensPublic}}
	var titles []string
	var end packexport.End
	err := ExportPack(context.Background(), f.pool, q, packExportIdentity{Name: "runbooks"}, func(line packexport.Line) error {
		switch line.Kind {
		case packexport.KindHead:
			// After the snapshot was taken and before the blocks are read.
			f.put(t, packScope, "arrived-meanwhile", "public", nil, nil)
			f.exec(t, `UPDATE context_blocks SET sensitivity = 'credentials' WHERE id = $1`, f.ids["second"])
		case packexport.KindBlock:
			titles = append(titles, line.Block.Title)
		case packexport.KindEnd:
			end = *line.End
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(titles)
	if want := []string{"first", "foreign", "second"}; !slices.Contains(titles, "second") || slices.Contains(titles, "arrived-meanwhile") {
		t.Errorf("blocks %v: want second as it was and no block that arrived meanwhile (of %v)", titles, want)
	}
	if end.LeftOut[packexport.CodeAboveCeiling] != 2 {
		t.Errorf("above the ceiling %d, want the two of the snapshot", end.LeftOut[packexport.CodeAboveCeiling])
	}
}

// A type row of another scope of the same tenant marks its type untrusted
// for every scope of the tenant, as trg_block_retype reads it.
func TestPackExportUntrustedByTheTenantsOtherScope_Integration(t *testing.T) {
	f := newPackFixture(t)
	const tenant = "00000000-0000-7000-8000-0000000a11ce"
	f.exec(t, `INSERT INTO context_tenants (id, slug, display_name) VALUES ($1::uuid, 'packexp', 'packexp')`, tenant)
	f.exec(t, `INSERT INTO context_tenant_scopes (tenant_id, scope) VALUES ($1::uuid, $2), ($1::uuid, 'packexp-sibling')`, tenant, packScope)
	f.exec(t, `INSERT INTO context_block_types (name, scope, config) VALUES ('pack-sibling', 'packexp-sibling', '{"retrieval": {"untrusted": true}}'),
		('pack-stranger', 'packexp-stranger', '{"retrieval": {"untrusted": true}}')`)
	f.exec(t, `UPDATE context_blocks SET type_name = 'pack-sibling' WHERE id = $1`, f.ids["first"])
	// A row of a scope of no tenant of the block marks nothing for it.
	f.exec(t, `UPDATE context_blocks SET type_name = 'pack-stranger' WHERE id = $1`, f.ids["second"])

	_, answer := f.export(t, packAdmin(), nil, map[string]any{"name": "runbooks", "scope": packScope})
	res, blocks, _, _ := f.receive(t, answer)
	if _, in := blocks["first"]; in {
		t.Errorf("a block of a type a sibling scope marks untrusted is in the pack")
	}
	if _, in := blocks["second"]; !in {
		t.Errorf("a block of a type only a foreign scope marks untrusted is not in the pack: %v", res.End.LeftOut)
	}
	if res.End.LeftOut[packexport.CodeUntrustedOrigin] != 4 {
		t.Errorf("untrusted %d, want the three of the fixture and first", res.End.LeftOut[packexport.CodeUntrustedOrigin])
	}
}
