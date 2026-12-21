package packfmt

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	idA      = "0198c0de-0000-7000-8000-00000000000a"
	idB      = "0198c0de-0000-7000-8000-00000000000b"
	idC      = "0198c0de-0000-7000-8000-00000000000c"
	idOther  = "0198c0de-0000-7000-8000-0000000000ff"
	packID   = "5f0c1f0e-1111-5222-8333-444444444444"
	sourceID = "6a0c1f0e-1111-5222-8333-555555555555"
	// canonicalVectorHash is the SHA-256 of the canonical form of the vector
	// in TestCanonicalManifestBytes, computed outside this package.
	canonicalVectorHash = "5d87f10682a37b2dca66f4435d26d24989e683252a778e929710a986ea283c88"
)

func blockPath(id string) string { return "blocks/" + id + ".md" }

// block renders a block file in the strict ctx-pack/1 frontmatter; extra is
// further header lines, each ending in a line feed.
func block(id, category, title, extra, content string) string {
	return "---\nid: " + id + "\ncategory: " + category + "\ntitle: " + title + "\n" + extra + "---\n" + content
}

// fixture is a pack before it is written: the block files in manifest order,
// further files, and the two points at which a test bends the manifest.
type fixture struct {
	order []string          // block ids in manifest order
	files map[string]string // every block file, by path
	extra map[string]string // other files, by path
	links *string           // links.jsonl, hashed into the manifest
	// before runs on the manifest before manifest_sha256 is computed, after
	// once it is.
	before, after func(*Manifest)
	// raw rewrites the bytes of pack.json.
	raw func([]byte) []byte
}

func twoBlocks() *fixture {
	return &fixture{
		order: []string{idA, idB},
		files: map[string]string{
			blockPath(idA): block(idA, "infrastructure", "Proxmox-Host neu starten", "tags: [proxmox, reboot]\ntype: knowledge\n", "Ein Host-Neustart.\n"),
			blockPath(idB): block(idB, "infrastructure", "Vaultwarden-Backup", "", "Backup läuft nächtlich.\n"),
		},
	}
}

func oneBlock(file string) *fixture {
	return &fixture{order: []string{idA}, files: map[string]string{blockPath(idA): file}}
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func writeFile(t *testing.T, dir, name, data string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// write lays the pack out in a fresh directory and returns it.
func (f *fixture) write(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blocks"), 0o755); err != nil {
		t.Fatal(err)
	}
	man := &Manifest{
		Format:      FormatV1,
		PackID:      packID,
		Source:      sourceID,
		Name:        "test-pack",
		Version:     1,
		Title:       "Test pack",
		License:     "proprietary",
		Ceiling:     "internal",
		GeneratedBy: "ctx test",
		GeneratedAt: "2026-12-11T16:00:00Z",
	}
	for name, data := range f.files {
		writeFile(t, dir, name, data)
	}
	for name, data := range f.extra {
		writeFile(t, dir, name, data)
	}
	for _, id := range f.order {
		man.Blocks = append(man.Blocks, ManifestEntry{File: blockPath(id), SHA256: sha(f.files[blockPath(id)])})
	}
	if f.links != nil {
		writeFile(t, dir, "links.jsonl", *f.links)
		man.LinksSHA256 = sha(*f.links)
	}
	if f.before != nil {
		f.before(man)
	}
	h, err := ManifestHash(*man)
	if err != nil {
		t.Fatal(err)
	}
	man.ManifestSHA256 = h
	if f.after != nil {
		f.after(man)
	}
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if f.raw != nil {
		raw = f.raw(raw)
	}
	writeFile(t, dir, "pack.json", string(raw))
	return dir
}

func verifyDir(t *testing.T, dir string) Report {
	t.Helper()
	type result struct {
		rep Report
		err error
	}
	done := make(chan result, 1)
	go func() {
		rep, err := Verify(os.DirFS(dir))
		done <- result{rep, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("Verify returned error: %v", r.err)
		}
		return r.rep
	case <-time.After(10 * time.Second):
		t.Fatal("Verify did not return: it opened something that blocks")
		return Report{}
	}
}

func codes(rep Report) []string {
	out := make([]string, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		out = append(out, f.Code)
	}
	return out
}

// wantOnly asserts that the report holds exactly these finding codes (sorted
// by file, then code, as the report is).
func wantOnly(t *testing.T, rep Report, want ...string) {
	t.Helper()
	got := codes(rep)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("findings = %v, want %v\n%v", got, want, rep.Findings)
	}
}

func TestVerifyValid(t *testing.T) {
	rep := verifyDir(t, twoBlocks().write(t))
	wantOnly(t, rep)
	if rep.Blocks != 2 || rep.Name != "test-pack" || rep.Version != 1 || rep.PackID != packID || rep.Links != 0 || rep.SignatureUnchecked {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

// The pack is the root of a git repository: dot entries at the top level are
// not part of the pack and are never read, whatever they are.
func TestVerifySkipsTopLevelDotEntries(t *testing.T) {
	f := twoBlocks()
	f.extra = map[string]string{
		".gitignore":          "*.tmp\n",
		".git/HEAD":           "ref: refs/heads/main\n",
		".git/objects/ab/cde": "\x00\x01",
		".github/ci.yml":      "on: push\n",
		"README.md":           "# Test pack\n",
		"LICENSE":             "All rights reserved.\n",
	}
	dir := f.write(t)
	if err := os.Symlink("/dev/zero", filepath.Join(dir, ".link")); err != nil {
		t.Fatal(err)
	}
	wantOnly(t, verifyDir(t, dir))
}

func TestVerifyTopLevelEntries(t *testing.T) {
	cases := []struct {
		name, file, want string
	}{
		{"website", "index.html", "unexpected_entry"},
		{"reserved_signature", "pack.sig", "reserved_name"},
		{"reserved_blobs", "blobs/x", "reserved_name"},
		{"directory", "docs/a.md", "unexpected_entry"},
		{"dot_entry_below_blocks", "blocks/.hidden", "file_not_in_manifest"},
		{"directory_below_blocks", "blocks/sub/x.md", "not_regular_file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := twoBlocks()
			f.extra = map[string]string{c.file: "x\n"}
			wantOnly(t, verifyDir(t, f.write(t)), c.want)
		})
	}
}

// A block's file name is its id and nothing else: the order of the blocks is
// the order of the manifest, so the same files verify in either order, and the
// two orders are two manifests.
func TestVerifyOrderLivesInTheManifest(t *testing.T) {
	forward, backward := twoBlocks(), twoBlocks()
	backward.order = []string{idB, idA}
	var hashes [2]string
	for i, f := range []*fixture{forward, backward} {
		f.after = func(m *Manifest) { hashes[i] = m.ManifestSHA256 }
		wantOnly(t, verifyDir(t, f.write(t)))
	}
	if hashes[0] == hashes[1] {
		t.Fatal("manifest_sha256 does not depend on the order of the blocks")
	}
}

func TestVerifyBlockFiles(t *testing.T) {
	cases := []struct {
		name string
		bend func(f *fixture)
		// touch runs on the written directory.
		touch func(t *testing.T, dir string)
		want  []string
	}{
		{name: "changed_after_export", touch: func(t *testing.T, dir string) {
			writeFile(t, dir, blockPath(idA), block(idA, "infrastructure", "Proxmox-Host neu starten", "", "Nachtrag.\n"))
		}, want: []string{"hash_mismatch"}},
		{name: "file_not_in_manifest", bend: func(f *fixture) {
			f.files[blockPath(idC)] = block(idC, "infrastructure", "Nicht im Manifest", "", "x\n")
		}, want: []string{"file_not_in_manifest"}},
		{name: "file_missing", touch: func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, blockPath(idB))); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"file_missing"}},
		{name: "blocks_directory_missing", touch: func(t *testing.T, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, "blocks")); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"file_missing", "file_missing"}},
		{name: "identity_collision", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Proxmox-Host neu starten", "", "zweiter\n")
		}, want: []string{"identity_collision"}},
		{name: "id_is_not_the_file_name", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idC, "infrastructure", "Vaultwarden-Backup", "", "x\n")
		}, want: []string{"id_mismatch"}},
		{name: "id_is_no_uuid", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block("vault", "infrastructure", "Vaultwarden-Backup", "", "x\n")
		}, want: []string{"id_invalid"}},
		{name: "id_in_upper_case", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(strings.ToUpper(idB), "infrastructure", "Vaultwarden-Backup", "", "x\n")
		}, want: []string{"id_invalid"}},
		{name: "unknown_frontmatter_key", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "owner: x\n", "x\n")
		}, want: []string{"frontmatter_invalid"}},
		{name: "frontmatter_unclosed", bend: func(f *fixture) {
			f.files[blockPath(idB)] = "---\nid: " + idB + "\ncategory: c\ntitle: T\n"
		}, want: []string{"frontmatter_invalid"}},
		{name: "invalid_utf8", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", "x\xff\n")
		}, want: []string{"frontmatter_invalid"}},
		{name: "content_too_large", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", strings.Repeat("x", MaxBlockBytes+1))
		}, want: []string{"content_too_large"}},
		{name: "content_at_the_cap", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", strings.Repeat("x", MaxBlockBytes))
		}},
		{name: "file_too_large", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", strings.Repeat("x", MaxBlockFileBytes))
		}, want: []string{"file_too_large"}},
		{name: "content_nul", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", "a\x00b\n")
		}, want: []string{"content_nul"}},
		{name: "tag_over_the_cap", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "tags: [ok, "+strings.Repeat("t", MaxTagBytes+1)+"]\n", "x\n")
		}, want: []string{"tag_too_long"}},
		{name: "many_tags_each_below_the_cap", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "tags: ["+strings.Repeat(strings.Repeat("t", MaxTagBytes)+", ", 3)+"z]\n", "x\n")
		}},
		{name: "category_missing", bend: func(f *fixture) {
			f.files[blockPath(idB)] = "---\nid: " + idB + "\ntitle: T\n---\nx\n"
		}, want: []string{"category_missing"}},
		{name: "category_over_the_cap", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, strings.Repeat("c", MaxCategoryBytes+1), "T", "", "x\n")
		}, want: []string{"category_too_long"}},
		{name: "title_missing", bend: func(f *fixture) {
			f.files[blockPath(idB)] = "---\nid: " + idB + "\ncategory: c\n---\nx\n"
		}, want: []string{"block_title_missing"}},
		{name: "title_over_the_cap", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", strings.Repeat("t", MaxTitleBytes+1), "", "x\n")
		}, want: []string{"block_title_too_long"}},
		{name: "title_at_the_cap", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", strings.Repeat("t", MaxTitleBytes), "", "x\n")
		}},
		{name: "type_over_the_store's_length", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", "T", "type: "+strings.Repeat("k", 51)+"\n", "x\n")
		}, want: []string{"type_invalid"}},
		{name: "type_at_the_store's_length", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", "T", "type: "+strings.Repeat("k", 50)+"\n", "x\n")
		}},
		{name: "type_with_a_space", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", "T", "type: system meta\n", "x\n")
		}, want: []string{"type_invalid"}},
		{name: "type_in_upper_case", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", "T", "type: Knowledge\n", "x\n")
		}, want: []string{"type_invalid"}},
		{name: "type_starting_with_a_hyphen", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", "T", "type: \"-x\"\n", "x\n")
		}, want: []string{"type_invalid"}},
		{name: "type_with_hyphen_and_digit", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", "T", "type: system-meta2\n", "x\n")
		}},
		{name: "empty_tag", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "tags: [a, , b]\n", "x\n")
		}, want: []string{"frontmatter_invalid"}},
		{name: "block_ending_at_the_delimiter", bend: func(f *fixture) {
			f.files[blockPath(idB)] = "---\nid: " + idB + "\ncategory: c\ntitle: T\n---"
		}},
		{name: "symlink_as_block", touch: func(t *testing.T, dir string) {
			p := filepath.Join(dir, blockPath(idB))
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/dev/zero", p); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"symlink_refused"}},
		{name: "symlink_beside_the_blocks", touch: func(t *testing.T, dir string) {
			if err := os.Symlink("/etc/hostname", filepath.Join(dir, blockPath(idC))); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"symlink_refused"}},
		{name: "fifo_as_block", touch: func(t *testing.T, dir string) {
			p := filepath.Join(dir, blockPath(idB))
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := mkfifo(p); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		}, want: []string{"not_regular_file"}},
		{name: "blocks_is_a_symlink", touch: func(t *testing.T, dir string) {
			real := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.Rename(filepath.Join(dir, "blocks"), real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, filepath.Join(dir, "blocks")); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"symlink_refused"}},
		{name: "readme_is_a_symlink", touch: func(t *testing.T, dir string) {
			if err := os.Symlink("/etc/hostname", filepath.Join(dir, "README.md")); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"symlink_refused"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := twoBlocks()
			if c.bend != nil {
				c.bend(f)
			}
			dir := f.write(t)
			if c.touch != nil {
				c.touch(t, dir)
			}
			wantOnly(t, verifyDir(t, dir), c.want...)
		})
	}
}

// A file the process may not read is the environment, not the pack: an error,
// which the command turns into exit 1.
func TestVerifyUnreadableBlockIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	dir := twoBlocks().write(t)
	if err := os.Chmod(filepath.Join(dir, blockPath(idA)), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(os.DirFS(dir)); err == nil {
		t.Fatal("want an error for an unreadable block file")
	}
}

func TestVerifyManifestLines(t *testing.T) {
	cases := []struct {
		name   string
		before func(m *Manifest)
		want   []string
	}{
		{"path_traversal", func(m *Manifest) { m.Blocks[0].File = "blocks/../../etc/passwd" }, []string{"file_path_invalid", "file_not_in_manifest"}},
		{"absolute_path", func(m *Manifest) { m.Blocks[0].File = "/etc/passwd" }, []string{"file_path_invalid", "file_not_in_manifest"}},
		{"numbered_name_of_the_draft", func(m *Manifest) { m.Blocks[0].File = "blocks/0001-demo.md" }, []string{"file_path_invalid", "file_not_in_manifest"}},
		{"listed_twice", func(m *Manifest) { m.Blocks = append(m.Blocks, m.Blocks[0]) }, []string{"manifest_duplicate_file"}},
		{"hash_form", func(m *Manifest) { m.Blocks[0].SHA256 = strings.ToUpper(m.Blocks[0].SHA256) }, []string{"hash_invalid", "hash_mismatch"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := twoBlocks()
			f.before = c.before
			wantOnly(t, verifyDir(t, f.write(t)), c.want...)
		})
	}
}

func TestVerifyManifestFields(t *testing.T) {
	cases := []struct {
		name   string
		before func(m *Manifest)
		want   string // "" = consistent
	}{
		{"name_too_long", func(m *Manifest) { m.Name = strings.Repeat("a", MaxNameLen+1) }, "name_invalid"},
		{"name_at_the_limit", func(m *Manifest) { m.Name = strings.Repeat("a", MaxNameLen) }, ""},
		{"name_with_a_slash", func(m *Manifest) { m.Name = "a/b" }, "name_invalid"},
		{"version_zero", func(m *Manifest) { m.Version = 0 }, "version_invalid"},
		{"version_at_the_cap", func(m *Manifest) { m.Version = MaxVersion }, ""},
		{"version_above_the_cap", func(m *Manifest) { m.Version = MaxVersion + 1 }, "version_invalid"},
		{"pack_id_missing", func(m *Manifest) { m.PackID = "" }, "pack_id_invalid"},
		{"pack_id_in_upper_case", func(m *Manifest) { m.PackID = strings.ToUpper(packID) }, "pack_id_invalid"},
		{"source_missing", func(m *Manifest) { m.Source = "" }, "source_invalid"},
		{"source_is_a_hostname", func(m *Manifest) { m.Source = "ctx.example.org" }, "source_invalid"},
		{"ceiling_missing", func(m *Manifest) { m.Ceiling = "" }, "ceiling_invalid"},
		{"ceiling_unknown", func(m *Manifest) { m.Ceiling = "secret" }, "ceiling_invalid"},
		{"ceiling_credentials", func(m *Manifest) { m.Ceiling = "credentials" }, ""},
		{"title_missing", func(m *Manifest) { m.Title = " " }, "title_missing"},
		{"license_missing", func(m *Manifest) { m.License = "" }, "license_missing"},
		{"generator_missing", func(m *Manifest) { m.GeneratedBy = "" }, "generator_missing"},
		{"generated_at_with_offset", func(m *Manifest) { m.GeneratedAt = "2026-12-11T17:00:00+01:00" }, "generated_at_invalid"},
		{"generated_at_no_such_time", func(m *Manifest) { m.GeneratedAt = "2026-02-30T99:99:99Z" }, "generated_at_invalid"},
		{"generated_at_leap_day", func(m *Manifest) { m.GeneratedAt = "2028-02-29T23:59:59Z" }, ""},
		{"no_blocks", func(m *Manifest) { m.Blocks = nil }, "blocks_empty"},
		{"title_with_line_separator", func(m *Manifest) { m.Title = "a\u2028b" }, "manifest_text_invalid"},
		{"description_with_paragraph_separator", func(m *Manifest) { m.Description = "a\u2029b" }, "manifest_text_invalid"},
		{"description_with_line_feed", func(m *Manifest) { m.Description = "a\nb" }, "manifest_text_invalid"},
		{"license_with_escape", func(m *Manifest) { m.License = "MIT\x1b[31m" }, "manifest_text_invalid"},
		{"generator_with_bidi", func(m *Manifest) { m.GeneratedBy = "ctx \u202e" }, "manifest_text_invalid"},
		{"title_with_replacement_character", func(m *Manifest) { m.Title = "a\ufffdb" }, "manifest_text_invalid"},
		{"text_beyond_ascii", func(m *Manifest) { m.Title, m.Description = "Wissen für DocuWare", "日本語 🙂 <b> & \"so\" \\" }, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := twoBlocks()
			f.before = c.before
			rep := verifyDir(t, f.write(t))
			got := codes(rep)
			if c.want == "" {
				wantOnly(t, rep)
				return
			}
			if len(got) == 0 || got[len(got)-1] != c.want {
				// pack.json sorts after blocks/…, so its finding is the last.
				t.Fatalf("findings = %v, want %s", rep.Findings, c.want)
			}
		})
	}
}

// manifest_sha256 covers every field of the manifest but itself and the
// signature: a change to any of them after the hash was written shows.
func TestVerifyManifestHashCoversEveryField(t *testing.T) {
	cases := map[string]func(m *Manifest){
		"pack_id":      func(m *Manifest) { m.PackID = "5f0c1f0e-1111-5222-8333-444444444445" },
		"source":       func(m *Manifest) { m.Source = packID },
		"name":         func(m *Manifest) { m.Name = "other-pack" },
		"version":      func(m *Manifest) { m.Version = 2 },
		"title":        func(m *Manifest) { m.Title = "Other" },
		"description":  func(m *Manifest) { m.Description = "x" },
		"license":      func(m *Manifest) { m.License = "MIT" },
		"ceiling":      func(m *Manifest) { m.Ceiling = "personal" },
		"generated_by": func(m *Manifest) { m.GeneratedBy = "someone" },
		"generated_at": func(m *Manifest) { m.GeneratedAt = "2026-12-12T16:00:00Z" },
		"block order":  func(m *Manifest) { m.Blocks[0], m.Blocks[1] = m.Blocks[1], m.Blocks[0] },
	}
	for name, after := range cases {
		t.Run(name, func(t *testing.T) {
			f := twoBlocks()
			f.after = after
			wantOnly(t, verifyDir(t, f.write(t)), "manifest_hash_mismatch")
		})
	}
	t.Run("signature is outside the hash", func(t *testing.T) {
		f := twoBlocks()
		f.after = func(m *Manifest) { m.Signature = json.RawMessage(`{"alg":"ed25519","sig":"AAAA"}`) }
		rep := verifyDir(t, f.write(t))
		wantOnly(t, rep)
		if !rep.SignatureUnchecked {
			t.Fatal("a signature the verifier cannot check must be reported as unchecked")
		}
	})
}

// The canonical form is a contract with every other implementation of the
// format, so its bytes are pinned literally.
func TestCanonicalManifestBytes(t *testing.T) {
	man := Manifest{
		Format: FormatV1, PackID: packID, Source: sourceID, Name: "p", Version: 3,
		Title: "A <b> & c", License: "MIT", Ceiling: "internal", GeneratedBy: "ctx", GeneratedAt: "2026-12-11T16:00:00Z",
		ManifestSHA256: "ignored", Signature: json.RawMessage(`"ignored"`),
		Blocks: []ManifestEntry{{File: blockPath(idA), SHA256: strings.Repeat("0", 64)}},
	}
	got, err := CanonicalManifest(man)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"format":"ctx-pack/1","pack_id":"` + packID + `","source":"` + sourceID + `","name":"p","version":3,` +
		`"title":"A <b> & c","description":"","license":"MIT","ceiling":"internal","generated_by":"ctx",` +
		`"generated_at":"2026-12-11T16:00:00Z","links_sha256":"","blocks":[{"file":"blocks/` + idA + `.md","sha256":"` + strings.Repeat("0", 64) + `"}]}`
	if string(got) != want {
		t.Fatalf("canonical form:\n got %s\nwant %s", got, want)
	}
	// Text beyond ASCII, a quote and a backslash: the bytes and their hash as
	// Python's json.dumps(m, ensure_ascii=False, separators=(",", ":")) gives
	// them for the same fields in the same order.
	man = Manifest{
		Format: FormatV1, PackID: packID, Source: sourceID, Name: "docuware", Version: 7,
		Title: "Wissen für DocuWare", Description: `Zitat: "so" \ Pfad, 日本語, 🙂, <b> & é`,
		License: "CC-BY-4.0", Ceiling: "personal", GeneratedBy: "ctx 5.103.18", GeneratedAt: "2026-12-21T09:00:00Z",
		Blocks: []ManifestEntry{{File: blockPath(idA), SHA256: strings.Repeat("0", 64)}},
	}
	got, err = CanonicalManifest(man)
	if err != nil {
		t.Fatal(err)
	}
	want = `{"format":"ctx-pack/1","pack_id":"` + packID + `","source":"` + sourceID + `","name":"docuware","version":7,` +
		`"title":"Wissen für DocuWare","description":"Zitat: \"so\" \\ Pfad, 日本語, 🙂, <b> & é","license":"CC-BY-4.0",` +
		`"ceiling":"personal","generated_by":"ctx 5.103.18","generated_at":"2026-12-21T09:00:00Z","links_sha256":"",` +
		`"blocks":[{"file":"blocks/` + idA + `.md","sha256":"` + strings.Repeat("0", 64) + `"}]}`
	if string(got) != want {
		t.Fatalf("canonical form beyond ASCII:\n got %s\nwant %s", got, want)
	}
	if hash, hashErr := ManifestHash(man); hashErr != nil || hash != canonicalVectorHash {
		t.Fatalf("manifest hash of the vector = %s (%v), want %s", hash, hashErr, canonicalVectorHash)
	}
	man.Blocks = nil
	got, err = CanonicalManifest(man)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(got), `"blocks":[]}`) {
		t.Fatalf("an empty block list is [], got %s", got)
	}
}

// pack.json is read by more than one program. Every way two readers could
// take different values from the same bytes ends in exactly one finding, and
// the blocks are not judged.
func TestVerifyManifestIsReadOneWay(t *testing.T) {
	replace := func(old, new string) func([]byte) []byte {
		return func(raw []byte) []byte {
			if !strings.Contains(string(raw), old) {
				panic("fixture does not hold " + old)
			}
			return []byte(strings.Replace(string(raw), old, new, 1))
		}
	}
	cases := []struct {
		name string
		raw  func([]byte) []byte
		want string
	}{
		{"key_in_another_case", replace(`"name":`, `"Name":`), "manifest_invalid"},
		{"entry_key_in_another_case", replace(`"file":`, `"File":`), "manifest_invalid"},
		{"second_name_in_another_case", replace(`"name":`, `"NAME": "other", "name":`), "manifest_invalid"},
		{"duplicate_key", replace(`"version": 1`, `"version": 1, "version": 2`), "manifest_invalid"},
		{"duplicate_entry_key", replace(`"file":`, `"file": "x", "file":`), "manifest_invalid"},
		{"unknown_key", replace(`"name":`, `"owner": "x", "name":`), "manifest_invalid"},
		{"trailing_document", func(raw []byte) []byte { return append(raw, []byte(`{"name":"other"}`)...) }, "manifest_invalid"},
		{"empty_object", func([]byte) []byte { return []byte(`{}`) }, "format_unsupported"},
		{"not_json", func([]byte) []byte { return []byte(`name: x`) }, "manifest_invalid"},
		{"version_as_text", replace(`"version": 1`, `"version": "1"`), "manifest_invalid"},
		{"later_format", replace(`"ctx-pack/1"`, `"ctx-pack/2"`), "format_unsupported"},
		// Both would decode to U+FFFD without a word from encoding/json.
		{"raw_byte_that_is_not_utf8", replace(`"Test pack"`, "\"Test\xffpack\""), "manifest_invalid"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := twoBlocks()
			f.raw = c.raw
			wantOnly(t, verifyDir(t, f.write(t)), c.want)
		})
	}
}

// An escaped lone surrogate decodes to U+FFFD without a word from
// encoding/json; the title is then not what the file says, and is refused.
func TestVerifyManifestLoneSurrogateEscape(t *testing.T) {
	f := twoBlocks()
	f.raw = func(raw []byte) []byte {
		return []byte(strings.Replace(string(raw), `"Test pack"`, `"Test \ud800 pack"`, 1))
	}
	wantOnly(t, verifyDir(t, f.write(t)), "manifest_hash_mismatch", "manifest_text_invalid")
}

// pack.json is judged by its directory entry before it is opened, and read up
// to its cap: a FIFO would block the reader, a link to /dev/zero or a sparse
// file would fill the memory.
func TestVerifyManifestThatIsNoBoundedRegularFile(t *testing.T) {
	replace := func(t *testing.T, dir string, make func(p string) error) {
		t.Helper()
		p := filepath.Join(dir, "pack.json")
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := make(p); err != nil {
			t.Skipf("cannot build the fixture: %v", err)
		}
	}
	t.Run("fifo", func(t *testing.T) {
		dir := twoBlocks().write(t)
		replace(t, dir, mkfifo)
		wantOnly(t, verifyDir(t, dir), "not_regular_file")
	})
	t.Run("symlink_to_dev_zero", func(t *testing.T) {
		dir := twoBlocks().write(t)
		replace(t, dir, func(p string) error { return os.Symlink("/dev/zero", p) })
		wantOnly(t, verifyDir(t, dir), "symlink_refused")
	})
	t.Run("sparse_file", func(t *testing.T) {
		dir := twoBlocks().write(t)
		replace(t, dir, func(p string) error {
			f, err := os.Create(p)
			if err != nil {
				return err
			}
			if err := f.Truncate(1 << 40); err != nil {
				_ = f.Close()
				return err
			}
			return f.Close()
		})
		wantOnly(t, verifyDir(t, dir), "manifest_too_large")
	})
	t.Run("missing", func(t *testing.T) {
		dir := twoBlocks().write(t)
		if err := os.Remove(filepath.Join(dir, "pack.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := Verify(os.DirFS(dir)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("want a not-exist error for a missing pack.json, got %v", err)
		}
	})
}

func TestVerifySensitivity(t *testing.T) {
	cases := []struct {
		name, ceiling, level string
		want                 []string
	}{
		{"absent", "internal", "", nil},
		{"below_the_ceiling", "internal", "public", nil},
		{"at_the_ceiling", "internal", "internal", nil},
		{"above_the_ceiling", "internal", "personal", []string{"sensitivity_above_ceiling"}},
		{"credentials_under_personal", "personal", "credentials", []string{"sensitivity_above_ceiling"}},
		{"credentials_under_credentials", "credentials", "credentials", nil},
		{"unknown_level", "credentials", "secret", []string{"sensitivity_invalid"}},
		{"upper_case", "credentials", "Public", []string{"sensitivity_invalid"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			extra := ""
			if c.level != "" {
				extra = "sensitivity: " + c.level + "\n"
			}
			f := oneBlock(block(idA, "reference", "T", extra, "x\n"))
			f.before = func(m *Manifest) { m.Ceiling = c.ceiling }
			wantOnly(t, verifyDir(t, f.write(t)), c.want...)
		})
	}
}

func TestVerifyRejectsHeaderControlAndBidi(t *testing.T) {
	cases := map[string]string{
		"title_nul":        "---\nid: " + idA + "\ncategory: reference\ntitle: \"t\\u0000x\"\n---\nx\n",
		"title_esc":        "---\nid: " + idA + "\ncategory: reference\ntitle: \"t\\u001bx\"\n---\nx\n",
		"category_nul":     "---\nid: " + idA + "\ncategory: \"c\\x00at\"\ntitle: T\n---\nx\n",
		"tag_nul":          "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [\"g\\x00\"]\n---\nx\n",
		"type_esc":         "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntype: \"k\\u001b\"\n---\nx\n",
		"sensitivity_esc":  "---\nid: " + idA + "\ncategory: reference\ntitle: T\nsensitivity: \"public\\u001b\"\n---\nx\n",
		"title_c1_csi":     "---\nid: " + idA + "\ncategory: reference\ntitle: \"t\\u009bx\"\n---\nx\n",
		"title_bidi":       "---\nid: " + idA + "\ncategory: reference\ntitle: \"t\\u202ex\"\n---\nx\n",
		"title_bidi_plain": "---\nid: " + idA + "\ncategory: reference\ntitle: t\u2066x\n---\nx\n",
		"title_tab":        "---\nid: " + idA + "\ncategory: reference\ntitle: \"a\\tb\"\n---\nx\n",
		// Only spaces are layout: a control at the end of an unquoted value is
		// not trimmed away before it is judged.
		"title_ends_in_tab": "---\nid: " + idA + "\ncategory: reference\ntitle: T\t\n---\nx\n",
		"title_ends_in_nel": "---\nid: " + idA + "\ncategory: reference\ntitle: T\u0085\n---\nx\n",
		"tag_ends_in_tab":   "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [a\t, b]\n---\nx\n",
		"title_not_utf8":    "---\nid: " + idA + "\ncategory: reference\ntitle: \"\\xff\"\n---\nx\n",
		"tag_not_utf8":      "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [\"\\xff\"]\n---\nx\n",
		"title_bad_escape":  "---\nid: " + idA + "\ncategory: reference\ntitle: \"\\q\"\n---\nx\n",
		"tag_bad_escape":    "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [\"\\q\"]\n---\nx\n",
		"tag_anchor":        "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [&a item]\n---\nx\n",
		"tag_alias":         "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [ok, *a]\n---\nx\n",
		"tag_yaml_type":     "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [!!str item]\n---\nx\n",
	}
	for name, file := range cases {
		t.Run(name, func(t *testing.T) {
			wantOnly(t, verifyDir(t, oneBlock(file).write(t)), "frontmatter_invalid")
		})
	}
	t.Run("id_nul_is_one_finding", func(t *testing.T) {
		file := "---\nid: \"" + idA + "\\x00\"\ncategory: reference\ntitle: T\n---\nx\n"
		wantOnly(t, verifyDir(t, oneBlock(file).write(t)), "frontmatter_invalid")
	})
	t.Run("content_keeps_its_characters", func(t *testing.T) {
		file := block(idA, "reference", "T", "", "tab\there\rcr \u202e bidi\n")
		wantOnly(t, verifyDir(t, oneBlock(file).write(t)))
	})
}

func TestVerifyQuotedTags(t *testing.T) {
	file := block(idA, "reference", "T", `tags: ["a, b", "say \"hi\"", plain, "&quoted", !bang]`+"\n", "x\n")
	wantOnly(t, verifyDir(t, oneBlock(file).write(t)))
	fm, _, err := ParseFrontmatter([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a, b", `say "hi"`, "plain", "&quoted", "!bang"}; fmt.Sprint(fm.Tags) != fmt.Sprint(want) {
		t.Fatalf("tags = %q, want %q", fm.Tags, want)
	}
}

func TestVerifyMaxBlocksBoundary(t *testing.T) {
	build := func(n int) *fixture {
		f := &fixture{files: map[string]string{}}
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("0198c0de-0000-7000-8000-%012x", i)
			f.order = append(f.order, id)
			f.files[blockPath(id)] = block(id, "reference", fmt.Sprintf("T %d", i), "", "x\n")
		}
		return f
	}
	wantOnly(t, verifyDir(t, build(MaxBlocks).write(t)))
	wantOnly(t, verifyDir(t, build(MaxBlocks+1).write(t)), "blocks_too_many")
}

func link(source, target, rest string) string {
	return `{"source":"` + source + `","target":"` + target + `","relationship":"topical"` + rest + "}\n"
}

func TestVerifyLinks(t *testing.T) {
	with := func(links string) *fixture {
		f := twoBlocks()
		f.links = &links
		return f
	}
	t.Run("valid", func(t *testing.T) {
		// One link inside the pack, one whose target and one whose source is
		// not in the pack: both travel.
		rep := verifyDir(t, with(link(idA, idB, `,"confidence":0.8`)+link(idB, idOther, "")+link(idOther, idA, `,"confidence":1`)).write(t))
		wantOnly(t, rep)
		if rep.Links != 3 {
			t.Fatalf("links = %d, want 3", rep.Links)
		}
	})
	t.Run("empty_file", func(t *testing.T) {
		wantOnly(t, verifyDir(t, with("").write(t)))
	})
	t.Run("file_without_hash", func(t *testing.T) {
		f := with(link(idA, idB, ""))
		f.before = func(m *Manifest) { m.LinksSHA256 = "" }
		wantOnly(t, verifyDir(t, f.write(t)), "links_hash_missing")
	})
	t.Run("hash_without_file", func(t *testing.T) {
		f := twoBlocks()
		f.before = func(m *Manifest) { m.LinksSHA256 = sha("gone") }
		wantOnly(t, verifyDir(t, f.write(t)), "links_file_missing")
	})
	t.Run("changed_after_export", func(t *testing.T) {
		dir := with(link(idA, idB, "")).write(t)
		writeFile(t, dir, "links.jsonl", link(idB, idA, ""))
		wantOnly(t, verifyDir(t, dir), "links_hash_mismatch")
	})
	t.Run("hash_swapped_in_the_manifest", func(t *testing.T) {
		f := with(link(idA, idB, ""))
		f.after = func(m *Manifest) { m.LinksSHA256 = sha("") }
		wantOnly(t, verifyDir(t, f.write(t)), "links_hash_mismatch", "manifest_hash_mismatch")
	})
	t.Run("symlink", func(t *testing.T) {
		dir := twoBlocks().write(t)
		if err := os.Symlink("/dev/zero", filepath.Join(dir, "links.jsonl")); err != nil {
			t.Fatal(err)
		}
		wantOnly(t, verifyDir(t, dir), "symlink_refused")
	})
	t.Run("too_large", func(t *testing.T) {
		wantOnly(t, verifyDir(t, with(strings.Repeat(" ", MaxLinksBytes+1)).write(t)), "links_too_large")
	})

	lines := map[string]string{
		"neither_end_in_the_pack": link(idOther, idC, ""),
		"same_block":              link(idA, idA, ""),
		"source_no_uuid":          link("a", idB, ""),
		"target_in_upper_case":    link(idA, strings.ToUpper(idB), ""),
		"relationship_missing":    `{"source":"` + idA + `","target":"` + idB + `"}` + "\n",
		"relationship_grammar":    `{"source":"` + idA + `","target":"` + idB + `","relationship":"Topical"}` + "\n",
		"confidence_above_one":    link(idA, idB, `,"confidence":1.5`),
		"confidence_negative":     link(idA, idB, `,"confidence":-0.1`),
		"confidence_as_text":      link(idA, idB, `,"confidence":"high"`),
		"unknown_key":             link(idA, idB, `,"scope":"private"`),
		"key_in_another_case":     `{"Source":"` + idA + `","target":"` + idB + `","relationship":"topical"}` + "\n",
		"duplicate_key":           link(idA, idB, `,"target":"`+idC+`"`),
		"two_objects_on_a_line":   strings.TrimSuffix(link(idA, idB, ""), "\n") + strings.TrimSuffix(link(idB, idA, ""), "\n") + "\n",
		"not_json":                "source,target\n",
		"empty_line":              link(idA, idB, "") + "\n",
		"crlf":                    strings.TrimSuffix(link(idA, idB, ""), "\n") + "\r\n",
		"no_final_line_feed":      strings.TrimSuffix(link(idA, idB, ""), "\n"),
		"same_pair_twice":         link(idA, idB, "") + link(idA, idB, `,"confidence":0.1`),
		"invalid_utf8":            "\xff\n",
	}
	for name, body := range lines {
		t.Run(name, func(t *testing.T) {
			wantOnly(t, verifyDir(t, with(body).write(t)), "link_invalid")
		})
	}
	t.Run("the_reverse_pair_is_another_link", func(t *testing.T) {
		wantOnly(t, verifyDir(t, with(link(idA, idB, "")+link(idB, idA, "")).write(t)))
	})
	// A file of line feeds alone is within the size cap and millions of lines:
	// it is read without a slice or a map slot per line.
	t.Run("line_feeds_only", func(t *testing.T) {
		const n = 4 << 20
		dir := with(strings.Repeat("\n", n)).write(t)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		rep := verifyDir(t, dir)
		runtime.ReadMemStats(&after)
		if len(rep.Findings) != maxLinkFindings+1 {
			t.Fatalf("%d findings, want %d and one line for the rest", len(rep.Findings), maxLinkFindings)
		}
		want := fmt.Sprintf("%d more lines", n-maxLinkFindings)
		if last := rep.Findings[len(rep.Findings)-1].Detail; !strings.HasPrefix(last, want) {
			t.Fatalf("last finding = %q, want %q", last, want)
		}
		// The file is read once (4 MiB) and held once more as text.
		if grew := after.TotalAlloc - before.TotalAlloc; grew > 32<<20 {
			t.Fatalf("verifying %d empty lines allocated %d MiB", n, grew>>20)
		}
	})
	t.Run("many_faults_are_capped", func(t *testing.T) {
		rep := verifyDir(t, with(strings.Repeat("x\n", maxLinkFindings+25)).write(t))
		if len(rep.Findings) != maxLinkFindings+1 {
			t.Fatalf("%d findings, want %d and one line for the rest", len(rep.Findings), maxLinkFindings)
		}
		if last := rep.Findings[len(rep.Findings)-1].Detail; !strings.HasPrefix(last, "25 more lines") {
			t.Fatalf("last finding = %q", last)
		}
	})
}
