package packfmt

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
)

// blockFile renders a block file in the strict ctx-pack/1 frontmatter.
func blockFile(id, category, title, tags, typ, content string) []byte {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("id: " + id + "\n")
	b.WriteString("category: " + category + "\n")
	b.WriteString("title: " + title + "\n")
	if tags != "" {
		b.WriteString("tags: [" + tags + "]\n")
	}
	if typ != "" {
		b.WriteString("type: " + typ + "\n")
	}
	b.WriteString("---\n")
	b.WriteString(content)
	return []byte(b.String())
}

// buildPack writes a consistent pack and returns its directory. tweak runs on
// the manifest before the root hash is computed, tweakAfter once it is.
func buildPack(t *testing.T, blocks map[string][]byte, tweak func(*Manifest), tweakAfter func(*Manifest)) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blocks"), 0o755); err != nil {
		t.Fatal(err)
	}
	man := &Manifest{
		Format:      FormatV1,
		Name:        "test-pack",
		Version:     1,
		Title:       "Test pack",
		License:     "proprietary",
		GeneratedBy: "ctx 5.95.5",
		GeneratedAt: "2026-12-11T16:00:00Z",
	}
	files := make([]string, 0, len(blocks))
	for f := range blocks {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), blocks[f], 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(blocks[f])
		man.Blocks = append(man.Blocks, ManifestEntry{File: f, SHA256: hex.EncodeToString(sum[:])})
	}
	if tweak != nil {
		tweak(man)
	}
	h, err := ManifestHash(man.Blocks)
	if err != nil {
		t.Fatal(err)
	}
	man.ManifestSHA256 = h
	if tweakAfter != nil {
		tweakAfter(man)
	}
	raw, err := jsonMarshal(man)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func verifyDir(t *testing.T, dir string) Report {
	t.Helper()
	rep, err := Verify(os.DirFS(dir))
	if err != nil {
		t.Fatalf("Verify returned error: %v", err)
	}
	return rep
}

func hasCode(rep Report, code string) bool {
	for _, f := range rep.Findings {
		if f.Code == code {
			return true
		}
	}
	return false
}

func twoBlocks() map[string][]byte {
	return map[string][]byte{
		"blocks/0001-restart-pve.md": blockFile("restart-pve", "infrastructure", "Proxmox-Host neu starten", "proxmox, reboot", "knowledge", "Ein Host-Neustart.\n"),
		"blocks/0002-vault.md":       blockFile("vault", "infrastructure", "Vaultwarden-Backup", "vaultwarden", "", "Backup läuft nächtlich.\n"),
	}
}

func TestVerifyValid(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	rep := verifyDir(t, dir)
	if !rep.OK() {
		t.Fatalf("want 0 findings, got %d: %v", len(rep.Findings), rep.Findings)
	}
	if rep.Blocks != 2 || rep.Name != "test-pack" || rep.Version != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestVerifyHashMismatch(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	// Change the file after the manifest was written.
	p := filepath.Join(dir, "blocks/0001-restart-pve.md")
	data, _ := os.ReadFile(p)
	if err := os.WriteFile(p, append(data, []byte("Nachtrag.\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep := verifyDir(t, dir); !hasCode(rep, "hash_mismatch") {
		t.Fatalf("want hash_mismatch, got %v", rep.Findings)
	}
}

func TestVerifyFileNotInManifest(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	if err := os.WriteFile(filepath.Join(dir, "blocks/0003-extra.md"),
		blockFile("extra", "infrastructure", "Nicht im Manifest", "", "", "x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep := verifyDir(t, dir); !hasCode(rep, "file_not_in_manifest") {
		t.Fatalf("want file_not_in_manifest, got %v", rep.Findings)
	}
}

func TestVerifyFileMissing(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	if err := os.Remove(filepath.Join(dir, "blocks/0002-vault.md")); err != nil {
		t.Fatal(err)
	}
	if rep := verifyDir(t, dir); !hasCode(rep, "file_missing") {
		t.Fatalf("want file_missing, got %v", rep.Findings)
	}
}

func TestVerifyIdentityCollision(t *testing.T) {
	blocks := map[string][]byte{
		"blocks/0001-a.md": blockFile("a", "infrastructure", "Gleicher Titel", "", "", "eins\n"),
		"blocks/0002-b.md": blockFile("b", "infrastructure", "Gleicher Titel", "", "", "zwei\n"),
	}
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !hasCode(rep, "identity_collision") {
		t.Fatalf("want identity_collision, got %v", rep.Findings)
	}
}

func TestVerifyReservedName(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	if err := os.WriteFile(filepath.Join(dir, "pack.sig"), []byte("sig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep := verifyDir(t, dir); !hasCode(rep, "reserved_name") {
		t.Fatalf("want reserved_name, got %v", rep.Findings)
	}
}

func TestVerifyNameTooLong(t *testing.T) {
	dir := buildPack(t, twoBlocks(), func(m *Manifest) { m.Name = "ein-sehr-langer-pack-name" }, nil)
	if rep := verifyDir(t, dir); !hasCode(rep, "name_invalid") {
		t.Fatalf("want name_invalid, got %v", rep.Findings)
	}
}

func TestVerifyUnknownFrontmatterKey(t *testing.T) {
	blocks := twoBlocks()
	blocks["blocks/0001-restart-pve.md"] = []byte("---\nid: restart-pve\ncategory: infrastructure\ntitle: T\nauthor: GottZ\n---\nx\n")
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !hasCode(rep, "frontmatter_invalid") {
		t.Fatalf("want frontmatter_invalid, got %v", rep.Findings)
	}
}

func TestVerifyContentTooLarge(t *testing.T) {
	blocks := twoBlocks()
	blocks["blocks/0001-restart-pve.md"] = blockFile("restart-pve", "infrastructure", "Gross", "", "", strings.Repeat("x", MaxBlockBytes+1))
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !hasCode(rep, "content_too_large") {
		t.Fatalf("want content_too_large, got %v", rep.Findings)
	}
}

func TestVerifyPathTraversal(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, func(m *Manifest) { m.Blocks[0].File = "../evil.md" })
	if rep := verifyDir(t, dir); !hasCode(rep, "file_path_invalid") {
		t.Fatalf("want file_path_invalid, got %v", rep.Findings)
	}
}

func TestVerifyManifestHashMismatch(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, func(m *Manifest) { m.ManifestSHA256 = strings.Repeat("0", 64) })
	if rep := verifyDir(t, dir); !hasCode(rep, "manifest_hash_mismatch") {
		t.Fatalf("want manifest_hash_mismatch, got %v", rep.Findings)
	}
}

func TestVerifyIDMismatch(t *testing.T) {
	blocks := twoBlocks()
	blocks["blocks/0001-restart-pve.md"] = blockFile("anderer-name", "infrastructure", "T", "", "", "x\n")
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !hasCode(rep, "id_mismatch") {
		t.Fatalf("want id_mismatch, got %v", rep.Findings)
	}
}

func TestVerifyDuplicateID(t *testing.T) {
	blocks := map[string][]byte{
		"blocks/0001-a.md": blockFile("same", "infrastructure", "T1", "", "", "eins\n"),
		"blocks/0002-b.md": blockFile("same", "infrastructure", "T2", "", "", "zwei\n"),
	}
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !hasCode(rep, "duplicate_id") {
		t.Fatalf("want duplicate_id, got %v", rep.Findings)
	}
}

func TestVerifyFrontmatterUnclosed(t *testing.T) {
	blocks := twoBlocks()
	blocks["blocks/0001-restart-pve.md"] = []byte("---\nid: restart-pve\ncategory: infrastructure\ntitle: T\n")
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !hasCode(rep, "frontmatter_invalid") {
		t.Fatalf("want frontmatter_invalid, got %v", rep.Findings)
	}
}

func TestVerifyMissingPackJSON(t *testing.T) {
	dir := t.TempDir()
	if _, err := Verify(os.DirFS(dir)); err == nil {
		t.Fatal("want an error for a directory without pack.json")
	}
}

func TestParseFrontmatter(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantID  string
		wantErr bool
	}{
		{"plain", "---\nid: a\ncategory: c\ntitle: T\n---\ncontent\n", "a", false},
		{"empty content", "---\nid: a\ncategory: c\ntitle: T\n---\n", "a", false},
		{"quoted", "---\nid: \"a\"\ncategory: \"c\"\ntitle: \"T\"\n---\nx\n", "a", false},
		{"indented", "---\nid: a\n  nested: x\n---\nx\n", "", true},
		{"no separator", "id: a\n---\nx\n", "", true},
		{"duplicate key", "---\nid: a\nid: b\ncategory: c\ntitle: T\n---\nx\n", "", true},
		{"bad tags", "---\nid: a\ncategory: c\ntitle: T\ntags: a, b\n---\nx\n", "", true},
		{"anchor", "---\nid: a\ncategory: c\ntitle: &a T\n---\nx\n", "", true},
		{"alias", "---\nid: a\ncategory: c\ntitle: *a\n---\nx\n", "", true},
		{"yaml tag", "---\nid: a\ncategory: c\ntitle: !!str T\n---\nx\n", "", true},
		{"key with space", "---\nid : a\ncategory: c\ntitle: T\n---\nx\n", "", true},
		{"crlf", "---\r\nid: a\r\ncategory: c\r\ntitle: T\r\n---\r\nx\r\n", "", true},
		{"ends at delimiter", "---\nid: a\ncategory: c\ntitle: T\n---", "a", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm, content, err := ParseFrontmatter([]byte(tc.in))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got fm=%+v content=%q", fm, content)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if fm.ID != tc.wantID {
				t.Fatalf("id = %q, want %q", fm.ID, tc.wantID)
			}
		})
	}
}

func TestManifestHashStable(t *testing.T) {
	blocks := []ManifestEntry{{File: "blocks/0001-a.md", SHA256: strings.Repeat("a", 64)}}
	h1, err := ManifestHash(blocks)
	if err != nil {
		t.Fatal(err)
	}
	h2, _ := ManifestHash([]ManifestEntry{{File: "blocks/0001-a.md", SHA256: strings.Repeat("a", 64)}})
	if h1 != h2 {
		t.Fatalf("hash is not stable: %s vs %s", h1, h2)
	}
	if len(h1) != 64 {
		t.Fatalf("want 64 hex chars, got %d", len(h1))
	}
}

func TestReservedNameAndIsValidName(t *testing.T) {
	for _, n := range []string{"pack.sig", "links.jsonl", "blobs", "blobs/"} {
		if !ReservedName(n) {
			t.Errorf("%q should be reserved", n)
		}
	}
	if ReservedName("blocks") {
		t.Error("blocks must not be reserved")
	}
	if !IsValidName("infra-runbooks") {
		t.Error("infra-runbooks should be valid")
	}
	if IsValidName("Ein-Sehr-Langer-Packname") || IsValidName("trailing-") || IsValidName("-leading") {
		t.Error("invalid names accepted")
	}
}

// Regression tests: one test per promise, each asserting the exact count.

// countCode zählt Befunde eines Codes und liefert den ersten dazu.
func countCode(rep Report, code string) int {
	n := 0
	for _, f := range rep.Findings {
		if f.Code == code {
			n++
		}
	}
	return n
}

// TestVerifyBlockEndingAtDelimiter is the regression for the panic found on a
// delimiter: a file that ends exactly at the closing "---" has empty content and
// must verify, not kill the process.
func TestVerifyBlockEndingAtDelimiter(t *testing.T) {
	blocks := map[string][]byte{
		"blocks/0001-alpha.md": []byte("---\nid: alpha\ncategory: reference\ntitle: Leer\n---"),
	}
	dir := buildPack(t, blocks, nil, nil)
	rep := verifyDir(t, dir)
	if !rep.OK() {
		t.Fatalf("a block ending at the delimiter is legal, got %v", rep.Findings)
	}
}

func TestVerifySymlinkRefused(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("fremd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "blocks/0002-vault.md")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, target); err != nil {
		t.Skipf("symlinks unsupported here: %v", err)
	}
	rep := verifyDir(t, dir)
	if n := countCode(rep, "symlink_refused"); n != 1 {
		t.Fatalf("want exactly 1 symlink_refused, got %d: %v", n, rep.Findings)
	}
}

func TestVerifyReadmeAllowed(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Pack\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep := verifyDir(t, dir); !rep.OK() {
		t.Fatalf("README.md is part of the format, got %v", rep.Findings)
	}
}

func TestVerifyBlockOrder(t *testing.T) {
	dir := buildPack(t, twoBlocks(), func(m *Manifest) {
		m.Blocks[0], m.Blocks[1] = m.Blocks[1], m.Blocks[0]
	}, nil)
	rep := verifyDir(t, dir)
	if n := countCode(rep, "block_order_invalid"); n != 2 {
		t.Fatalf("want 2 block_order_invalid (both positions wrong), got %d: %v", n, rep.Findings)
	}
}

func TestVerifyQuotedCommaTag(t *testing.T) {
	blocks := map[string][]byte{
		"blocks/0001-a.md": []byte("---\nid: a\ncategory: reference\ntitle: T\ntags: [\"a, b\", c]\n---\nx\n"),
	}
	dir := buildPack(t, blocks, nil, nil)
	rep := verifyDir(t, dir)
	if !rep.OK() {
		t.Fatalf("a quoted comma is part of the tag, got %v", rep.Findings)
	}
	data, err := os.ReadFile(filepath.Join(dir, "blocks/0001-a.md"))
	if err != nil {
		t.Fatal(err)
	}
	fm, _, err := ParseFrontmatter(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(fm.Tags) != 2 || fm.Tags[0] != "a, b" || fm.Tags[1] != "c" {
		t.Fatalf("tags parsed as %q", fm.Tags)
	}
}

func TestVerifyManifestEmptyObjectIsOneFinding(t *testing.T) {
	// "{}" decodes fine but carries no format, so the blocks cannot be judged
	// under v1 rules: exactly one finding, not a cascade over never-read fields.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := verifyDir(t, dir)
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "format_unsupported" {
		t.Fatalf("want exactly format_unsupported, got %v", rep.Findings)
	}
}

func TestVerifyTrailingJSON(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	p := filepath.Join(dir, "pack.json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(data, []byte("\n{\"name\":\"evil\",\"version\":99}")...), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := verifyDir(t, dir)
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "manifest_invalid" {
		t.Fatalf("trailing JSON must be refused, got %v", rep.Findings)
	}
}

func TestVerifyTagPerTagCap(t *testing.T) {
	big := strings.Repeat("x", MaxTagBytes)
	blocks := map[string][]byte{
		"blocks/0001-a.md": []byte("---\nid: a\ncategory: reference\ntitle: T\ntags: [" + big + ", " + big + ", " + big + "]\n---\nx\n"),
	}
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !rep.OK() {
		t.Fatalf("three store-legal tags must pass, got %v", rep.Findings)
	}
	blocks["blocks/0001-a.md"] = []byte("---\nid: a\ncategory: reference\ntitle: T\ntags: [" + big + "x]\n---\nx\n")
	rep := verifyDir(t, buildPack(t, blocks, nil, nil))
	if n := countCode(rep, "tag_too_long"); n != 1 {
		t.Fatalf("want 1 tag_too_long, got %d: %v", n, rep.Findings)
	}
}

func TestVerifyUnreadableBlockIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	dir := buildPack(t, twoBlocks(), nil, nil)
	p := filepath.Join(dir, "blocks/0002-vault.md")
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
	if _, err := Verify(os.DirFS(dir)); err == nil {
		t.Fatal("a permission error is an environment error (exit 1), not a finding")
	}
}

func TestVerifyPathTraversalIsExactlyOneFinding(t *testing.T) {
	// A pack whose only manifest line points outside the pack, with nothing on
	// disk: the hash is computed over that array, so the path is the only fault.
	dir := buildPack(t, map[string][]byte{}, func(m *Manifest) {
		m.Blocks = []ManifestEntry{{File: "../evil.md", SHA256: strings.Repeat("a", 64)}}
	}, nil)
	rep := verifyDir(t, dir)
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "file_path_invalid" {
		t.Fatalf("want exactly file_path_invalid, got %v", rep.Findings)
	}
}

// Round 2 (2026-12-11): the regressions and edges the second reviewer found.

func TestVerifyNotRegularFileRefused(t *testing.T) {
	// A directory where a block file should be: same branch that keeps a FIFO
	// from blocking ReadFile forever.
	dir := buildPack(t, twoBlocks(), nil, nil)
	p := filepath.Join(dir, "blocks/0002-vault.md")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o755); err != nil {
		t.Fatal(err)
	}
	rep := verifyDir(t, dir)
	if n := countCode(rep, "not_regular_file"); n != 1 {
		t.Fatalf("want exactly 1 not_regular_file, got %d: %v", n, rep.Findings)
	}
}

func TestVerifyEmptyTagRefused(t *testing.T) {
	blocks := map[string][]byte{
		"blocks/0001-a.md": []byte("---\nid: a\ncategory: reference\ntitle: T\ntags: [\"\"]\n---\nx\n"),
	}
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !hasCode(rep, "frontmatter_invalid") {
		t.Fatalf("an empty tag is a malformed header, got %v", rep.Findings)
	}
}

func TestVerifyEscapedQuoteInTag(t *testing.T) {
	blocks := map[string][]byte{
		"blocks/0001-a.md": []byte("---\nid: a\ncategory: reference\ntitle: T\ntags: [\"a\\\"b\"]\n---\nx\n"),
	}
	dir := buildPack(t, blocks, nil, nil)
	if rep := verifyDir(t, dir); !rep.OK() {
		t.Fatalf("an escaped quote inside a tag is legal, got %v", rep.Findings)
	}
	data, err := os.ReadFile(filepath.Join(dir, "blocks/0001-a.md"))
	if err != nil {
		t.Fatal(err)
	}
	fm, _, err := ParseFrontmatter(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(fm.Tags) != 1 || fm.Tags[0] != `a"b` {
		t.Fatalf("tag parsed as %q", fm.Tags)
	}
}

func TestParseFrontmatterExclamationAndQuotedAnchor(t *testing.T) {
	// A plain "!" is a legitimate first character; a QUOTED "&a" is an explicit
	// string, not anchor syntax.
	cases := []string{
		"---\nid: a\ncategory: c\ntitle: !wichtig\n---\nx\n",
		"---\nid: a\ncategory: c\ntitle: \"&a T\"\n---\nx\n",
	}
	for _, in := range cases {
		if _, _, err := ParseFrontmatter([]byte(in)); err != nil {
			t.Fatalf("%q should parse, got %v", in, err)
		}
	}
}

func TestParseFrontmatterLoneCRInContent(t *testing.T) {
	// Only the header is line-oriented; a lone CR in the author's text is text.
	in := "---\nid: a\ncategory: c\ntitle: T\n---\nx\ry\n"
	fm, content, err := ParseFrontmatter([]byte(in))
	if err != nil {
		t.Fatalf("a lone CR in content should parse, got %v", err)
	}
	if fm.ID != "a" || string(content) != "x\ry\n" {
		t.Fatalf("unexpected parse: %+v %q", fm, content)
	}
}

func TestVerifyDuplicateJSONKey(t *testing.T) {
	dir := buildPack(t, twoBlocks(), nil, nil)
	p := filepath.Join(dir, "pack.json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	// Inject a second "version" key right after the opening brace.
	dup := append([]byte(`{"version": 7,`), data[1:]...)
	if err := os.WriteFile(p, dup, 0o644); err != nil {
		t.Fatal(err)
	}
	rep := verifyDir(t, dir)
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "manifest_invalid" {
		t.Fatalf("a duplicate JSON key is one finding, got %v", rep.Findings)
	}
}

func TestVerifyDuplicateManifestLineIsOneFinding(t *testing.T) {
	dir := buildPack(t, twoBlocks(), func(m *Manifest) {
		m.Blocks = append(m.Blocks, m.Blocks[0])
	}, nil)
	rep := verifyDir(t, dir)
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "manifest_duplicate_file" {
		t.Fatalf("a duplicated manifest line is one finding, got %v", rep.Findings)
	}
}

// TestVerifyRejectsHeaderControlChars: escapes in the frontmatter can
// smuggle NUL or other C0 control characters into header fields (title,
// category, tag, id, type) even though the JSON body has none. They are refused
// as frontmatter_invalid — Postgres would fail the INSERT with 0x00.
func TestVerifyRejectsHeaderControlChars(t *testing.T) {
	cases := []struct {
		name string
		file string
	}{
		{"title_nul", "---\nid: a\ncategory: reference\ntitle: \"t\\u0000x\"\n---\nx\n"},
		{"title_esc", "---\nid: a\ncategory: reference\ntitle: \"t\\u001bx\"\n---\nx\n"},
		{"category_nul", "---\nid: a\ncategory: \"c\\x00at\"\ntitle: T\n---\nx\n"},
		{"tag_nul", "---\nid: a\ncategory: reference\ntitle: T\ntags: [\"g\\x00\"]\n---\nx\n"},
		{"id_nul", "---\nid: \"a\\x00b\"\ncategory: reference\ntitle: T\n---\nx\n"},
		{"type_esc", "---\nid: a\ncategory: reference\ntitle: T\ntype: \"k\\u001b\"\n---\nx\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			blocks := map[string][]byte{"blocks/0001-a.md": []byte(c.file)}
			rep := verifyDir(t, buildPack(t, blocks, nil, nil))
			if !hasCode(rep, "frontmatter_invalid") {
				t.Fatalf("%s: want frontmatter_invalid, got %v", c.name, rep.Findings)
			}
			if hasCode(rep, "content_nul") {
				t.Fatalf("%s: a header control character must not be reported as content_nul: %v", c.name, rep.Findings)
			}
		})
	}
	// A tab/newline in the CONTENT is legitimate and must stay valid.
	blocks := map[string][]byte{"blocks/0001-a.md": []byte("---\nid: a\ncategory: reference\ntitle: T\n---\ntab\there\n")}
	if rep := verifyDir(t, buildPack(t, blocks, nil, nil)); !rep.OK() {
		t.Fatalf("control characters in content are legal, got %v", rep.Findings)
	}
}

// TestVerifyWindowAcceptsLaterWindow pins that a window subset is not
// re-judged against window-relative NNNN positions: the manifest pass at begin
// already enforced NNNN = manifest position, and window 2 of a 100-block pack
// starts at blocks/0101-b001.md.
func TestVerifyWindowAcceptsLaterWindow(t *testing.T) {
	data := blockFile("b001", "reference", "Block 001", "", "", "body\n")
	sum := sha256.Sum256(data)
	fsys := fstest.MapFS{"blocks/0101-b001.md": &fstest.MapFile{Data: data}}
	rep, err := VerifyWindow(fsys, []ManifestEntry{{File: "blocks/0101-b001.md", SHA256: hex.EncodeToString(sum[:])}})
	if err != nil {
		t.Fatalf("VerifyWindow: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("window starting at 0101 must verify: %v", rep.Findings)
	}
}

// TestVerifyRejectsHeaderC1AndBidi: C1 controls (U+0080–U+009F) and
// bidi overrides (U+202A–U+202E, U+2066–U+2069) are refused in every header
// field as exactly ONE frontmatter_invalid finding per field. Content stays
// untouched (tabs, newlines, C1 and bidi in block text are legal).
func TestVerifyRejectsHeaderC1AndBidi(t *testing.T) {
	cases := []struct {
		name string
		file string
	}{
		{"title_c1", "---\nid: a\ncategory: reference\ntitle: \"t\\u009bx\"\n---\nx\n"},
		{"title_bidi", "---\nid: a\ncategory: reference\ntitle: \"t\\u202ex\"\n---\nx\n"},
		{"category_c1", "---\nid: a\ncategory: \"c\\u009bat\"\ntitle: T\n---\nx\n"},
		{"category_bidi", "---\nid: a\ncategory: \"c\\u202eat\"\ntitle: T\n---\nx\n"},
		{"tag_c1", "---\nid: a\ncategory: reference\ntitle: T\ntags: [\"g\\u009b\"]\n---\nx\n"},
		{"tag_bidi", "---\nid: a\ncategory: reference\ntitle: T\ntags: [\"g\\u202e\"]\n---\nx\n"},
		{"id_c1", "---\nid: \"a\\u009bb\"\ncategory: reference\ntitle: T\n---\nx\n"},
		{"id_bidi", "---\nid: \"a\\u202eb\"\ncategory: reference\ntitle: T\n---\nx\n"},
		{"type_c1", "---\nid: a\ncategory: reference\ntitle: T\ntype: \"k\\u009b\"\n---\nx\n"},
		{"type_bidi", "---\nid: a\ncategory: reference\ntitle: T\ntype: \"k\\u202e\"\n---\nx\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			blocks := map[string][]byte{"blocks/0001-a.md": []byte(c.file)}
			rep := verifyDir(t, buildPack(t, blocks, nil, nil))
			if len(rep.Findings) != 1 {
				t.Fatalf("%s: want exactly 1 finding, got %d: %v", c.name, len(rep.Findings), rep.Findings)
			}
			if rep.Findings[0].Code != "frontmatter_invalid" {
				t.Fatalf("%s: finding code = %q, want frontmatter_invalid", c.name, rep.Findings[0].Code)
			}
		})
	}
	// Content is not judged for C1 or bidi controls.
	contentBlocks := map[string][]byte{
		"blocks/0001-a.md": []byte("---\nid: a\ncategory: reference\ntitle: T\n---\ncontent \u009b \u202e \u2066 \n"),
	}
	if rep := verifyDir(t, buildPack(t, contentBlocks, nil, nil)); !rep.OK() {
		t.Fatalf("C1/bidi control characters in content are legal, got %v", rep.Findings)
	}
}

// TestVerifyRejectsInvalidUTF8InBlockFile: invalid UTF-8 bytes in a
// block file used to pass ctx pack verify (the header decoder silently turned
// them into U+FFFD and reported nothing), while the import later fails on the
// JSON wire (encoding/json replaces them) with a hash mismatch on a manifest
// already accepted by begin. The whole block file must be valid UTF-8, refused
// as frontmatter_invalid with one finding.
func TestVerifyRejectsInvalidUTF8InBlockFile(t *testing.T) {
	cases := []struct {
		name string
		file []byte
	}{
		{"raw_c1_in_header", []byte("---\nid: a\ncategory: reference\ntitle: t\x9bx\n---\nbody\n")},
		{"raw_continuation_in_content", []byte("---\nid: a\ncategory: reference\ntitle: T\n---\ncontent \x9b\n")},
		{"raw_delimiter_in_header", []byte("---\nid: a\ncategory: reference\ntitle: t\xffx\n---\nbody\n")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			blocks := map[string][]byte{"blocks/0001-a.md": c.file}
			rep := verifyDir(t, buildPack(t, blocks, nil, nil))
			if rep.OK() {
				t.Fatalf("%s: invalid UTF-8 passed verify", c.name)
			}
			if len(rep.Findings) != 1 || rep.Findings[0].Code != "frontmatter_invalid" {
				t.Fatalf("%s: findings = %v, want exactly one frontmatter_invalid", c.name, rep.Findings)
			}
		})
	}
}

func TestVerifyMaxBlocksBoundary(t *testing.T) {
	mk := func(n int) map[string][]byte {
		blocks := make(map[string][]byte, n)
		for i := 1; i <= n; i++ {
			id := fmt.Sprintf("b%04d", i)
			blocks[fmt.Sprintf("blocks/%04d-%s.md", i, id)] =
				[]byte("---\nid: " + id + "\ncategory: reference\ntitle: T" + id + "\n---\nx\n")
		}
		return blocks
	}
	if rep := verifyDir(t, buildPack(t, mk(MaxBlocks), nil, nil)); !rep.OK() {
		t.Fatalf("%d blocks must pass, got %v", MaxBlocks, rep.Findings)
	}
	rep := verifyDir(t, buildPack(t, mk(MaxBlocks+1), nil, nil))
	if n := countCode(rep, "blocks_too_many"); n != 1 {
		t.Fatalf("want 1 blocks_too_many, got %d", n)
	}
}
