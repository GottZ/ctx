package packfmt

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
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
	canonicalVectorHash = "1475f57ebd22ac4e305b26d4615cbc53c5de5125510b9a1d0a39b38a5bf0701c"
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
		CtxVersion:  "v5.104.0",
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
	return verifyDirWithin(t, dir, Limits{})
}

func verifyDirWithin(t *testing.T, dir string, lim Limits) Report {
	t.Helper()
	type result struct {
		rep Report
		err error
	}
	done := make(chan result, 1)
	go func() {
		rep, err := Verify(os.DirFS(dir), lim)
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
		// No cap on the content: the store holds blocks larger than a client
		// write takes, and a backup carries them.
		{name: "content_of_any_size", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", strings.Repeat("x", 2<<20))
		}},
		{name: "nul_in_the_header", bend: func(f *fixture) {
			f.files[blockPath(idB)] = "---\nid: " + idB + "\ncategory: c\x00\ntitle: T\n---\nx\n"
		}, want: []string{"content_nul"}},
		{name: "content_nul", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", "a\x00b\n")
		}, want: []string{"content_nul"}},
		// No cap on a category, a title or a tag either: the store's columns and
		// indexes hold more than a client write takes (500 bytes of title, 100
		// of category, 2000 of a tag), and a block of a store is a block of a
		// pack.
		{name: "tags_beyond_a_client_write", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "tags: ["+strings.Repeat(strings.Repeat("t", 2001)+", ", 3)+"z]\n", "x\n")
		}},
		{name: "category_missing", bend: func(f *fixture) {
			f.files[blockPath(idB)] = "---\nid: " + idB + "\ntitle: T\n---\nx\n"
		}, want: []string{"category_missing"}},
		{name: "category_of_100_characters_in_200_bytes", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, strings.Repeat("ä", 100), "T", "", "x\n")
		}},
		{name: "title_missing", bend: func(f *fixture) {
			f.files[blockPath(idB)] = "---\nid: " + idB + "\ncategory: c\n---\nx\n"
		}, want: []string{"block_title_missing"}},
		{name: "title_of_2001_bytes", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", strings.Repeat("t", 2001), "", "x\n")
		}},
		{name: "title_of_any_size", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", strings.Repeat("t", 1<<20), "", "x\n")
		}},
		{name: "long_title_with_a_line_break", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", `"`+strings.Repeat("t", 2001)+`\n"`, "", "x\n")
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
			f.files[blockPath(idB)] = block(idB, "c", "T", "type: -x\n", "x\n")
		}, want: []string{"type_invalid"}},
		{name: "type_with_hyphen_and_digit", bend: func(f *fixture) {
			f.files[blockPath(idB)] = block(idB, "c", "T", "type: system-meta2\n", "x\n")
		}},
		{name: "nothing_between_two_commas", bend: func(f *fixture) {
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

// The id alone tells the blocks of a pack apart. A store holds one category and
// title in two scopes, and beside archived blocks, so any number of blocks may
// share the pair, whatever its length.
func TestVerifyBlocksMayShareCategoryAndTitle(t *testing.T) {
	sharing := func(title string, ids ...string) *fixture {
		f := &fixture{order: ids, files: map[string]string{}}
		for _, id := range ids {
			f.files[blockPath(id)] = block(id, "reference", title, "", "Text of "+id+".\n")
		}
		return f
	}
	for name, f := range map[string]*fixture{
		"two":            sharing("T", idA, idB),
		"three":          sharing("T", idA, idB, idC),
		"one_long_title": sharing(strings.Repeat("t", 64<<10), idA, idB),
	} {
		t.Run(name, func(t *testing.T) {
			rep := verifyDir(t, f.write(t))
			wantOnly(t, rep)
			if rep.Blocks != len(f.order) {
				t.Fatalf("blocks = %d, want %d", rep.Blocks, len(f.order))
			}
		})
	}
	// Each names the other by its id in its text and in a link, the second has
	// the first as its parent, and each is an end of its own for a link that
	// leaves the pack.
	t.Run("and_refer_to_each_other", func(t *testing.T) {
		textA, textB := "See block "+idB+".\n", "See block "+idA+".\n"
		links := link(idA, idB, "") + link(idB, idA, "") + structural(idA, idOther, "references", "") + structural(idB, idOther, "references", "")
		f := sharing("T", idA, idB)
		f.files[blockPath(idA)] = block(idA, "reference", "T", "", textA)
		f.files[blockPath(idB)] = block(idB, "reference", "T", "parent: "+idA+"\n", textB)
		f.links = &links
		dir := f.write(t)
		rep := verifyDir(t, dir)
		wantOnly(t, rep)
		if rep.Blocks != 2 || rep.Links != 4 {
			t.Fatalf("%d blocks and %d links, want 2 and 4", rep.Blocks, rep.Links)
		}
		for _, want := range []struct{ id, parent, text string }{{idA, "", textA}, {idB, idA, textB}} {
			data, err := os.ReadFile(filepath.Join(dir, blockPath(want.id)))
			if err != nil {
				t.Fatal(err)
			}
			fm, content, err := ParseFrontmatter(data)
			if err != nil || fm.ID != want.id || fm.Parent != want.parent || fm.Category != "reference" || fm.Title != "T" || string(content) != want.text {
				t.Fatalf("block %s came back as %+v %q (%v)", want.id, fm, content, err)
			}
		}
	})
	t.Run("but_no_id", func(t *testing.T) {
		f := sharing("T", idA, idB)
		f.files[blockPath(idB)] = f.files[blockPath(idA)]
		wantOnly(t, verifyDir(t, f.write(t)), "id_mismatch")
	})
}

// liveHeapAt notes the memory in use at the moment a file is opened.
type liveHeapAt struct {
	fs.FS
	name string
	live uint64
}

func (f *liveHeapAt) Open(name string) (fs.File, error) {
	if name == f.name {
		f.live = liveHeap()
	}
	return f.FS.Open(name)
}

func liveHeap() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// Of a block that was judged, neither its title nor the header it was cut from
// stays in memory: a pack of long titles takes one block at a time.
func TestVerifyKeepsNoHeaderOfAJudgedBlock(t *testing.T) {
	const blocks, title = 32, 256 << 10
	id := func(i int) string { return fmt.Sprintf("0198c0de-0000-7000-8000-%012x", i) }
	write := func() string {
		f := &fixture{files: map[string]string{}}
		for i := range blocks {
			f.order = append(f.order, id(i))
			f.files[blockPath(id(i))] = block(id(i), "c", strings.Repeat("t", title)+id(i), "", "x\n")
		}
		return f.write(t)
	}
	dir := write()
	fsys := &liveHeapAt{FS: os.DirFS(dir), name: blockPath(id(blocks - 1))}
	before := liveHeap()
	rep, err := Verify(fsys, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	wantOnly(t, rep)
	if held := int64(fsys.live) - int64(before); held > blocks*title/4 {
		t.Fatalf("before the last of %d blocks %d KiB are held, their titles are %d KiB", blocks, held>>10, blocks*title>>10)
	}
}

// Raw DEL (U+007F) is refused like the C0 and C1 controls, in the manifest's
// text and in a block header.
func TestVerifyRefusesDEL(t *testing.T) {
	f := twoBlocks()
	f.before = func(m *Manifest) { m.Title = "a\x7fb" }
	wantOnly(t, verifyDir(t, f.write(t)), "manifest_text_invalid")
	wantOnly(t, verifyDir(t, oneBlock(block(idA, "reference", "T\x7f", "", "x\n")).write(t)), "frontmatter_invalid")
	wantOnly(t, verifyDir(t, oneBlock(block(idA, "reference", "T", "tags: [a\x7f]\n", "x\n")).write(t)), "frontmatter_invalid")
}

// The header carries what makes a block the same block after export and
// import: its times, its parent and its metadata.
func TestVerifyBlockTimesParentAndMetadata(t *testing.T) {
	with := func(extra string) *fixture {
		return oneBlock(block(idA, "reference", "T", extra, "x\n"))
	}
	valid := []string{
		"created_at: 2026-01-02T03:04:05Z\nupdated_at: 2026-01-02T03:04:05.000001Z\n",
		"created_at: 2026-01-02T03:04:05.123456Z\nupdated_at: 2026-01-02T03:04:05.123456Z\n",
		"updated_at: 2026-01-02T03:04:05.5Z\n",
		"parent: " + idB + "\n",
		"parent: " + idOther + "\n", // like a link's other end, not in the pack
		"metadata: {}\n",
		// A write that began before the block was created and ended after it.
		"created_at: 2026-01-02T03:04:05.000002Z\nupdated_at: 2026-01-02T03:04:05.000001Z\n",
		// A literal U+FFFD is text the store holds; a pair is a character; an
		// escaped backslash before "ud800" is six characters of text.
		"metadata: {\"a\":\"\ufffd\",\"b\":\"\\ufffd \\ud83e\\udded \\\\ud800\"}\n",
		"created_at: 0001-01-01T00:00:00Z\nupdated_at: 9999-12-31T23:59:59.999999Z\n",
		`metadata: {"a":0e999999,"b":-0.0E-9,"c":1e131071,"d":1e-16383,"e":12.5e+00000003,"f":123456789012345678901234567890}` + "\n",
		`metadata: {"source":"docuware","file":"a: b.pdf","part":3,"project_id":"p","document_date":"2026-01-02","extraction_limits":{"pages":[1,2],"ok":true,"n":null},"source_separation":1.5e3,"text":"\u202e \\ \" ü"}` + "\n",
		`metadata: {"a":{"k":1},"b":{"k":2},"guard":1,"nested":{"guard_status":"x","provenance":1}}` + "\n",
	}
	for i, extra := range valid {
		t.Run(fmt.Sprintf("valid_%d", i), func(t *testing.T) {
			wantOnly(t, verifyDir(t, with(extra).write(t)))
		})
	}
	cases := []struct{ name, extra, want string }{
		{"created_with_offset", "created_at: 2026-01-02T03:04:05+01:00\n", "created_at_invalid"},
		{"created_trailing_zero", "created_at: 2026-01-02T03:04:05.50Z\n", "created_at_invalid"},
		{"created_zero_fraction", "created_at: 2026-01-02T03:04:05.0Z\n", "created_at_invalid"},
		{"created_seven_digits", "created_at: 2026-01-02T03:04:05.1234567Z\n", "created_at_invalid"},
		{"created_year_zero", "created_at: 0000-01-01T00:00:00Z\n", "created_at_invalid"},
		{"metadata_number_too_large", `metadata: {"a":1e999999}` + "\n", "metadata_invalid"},
		{"metadata_number_too_small", `metadata: {"a":[1e-20000]}` + "\n", "metadata_invalid"},
		{"metadata_number_long_exponent", `metadata: {"a":1E+00000000000000000001000000}` + "\n", "metadata_invalid"},
		{"created_no_such_day", "created_at: 2026-02-30T03:04:05Z\n", "created_at_invalid"},
		{"created_lower_case", "created_at: 2026-01-02t03:04:05z\n", "created_at_invalid"},
		{"updated_date_only", "updated_at: 2026-01-02\n", "updated_at_invalid"},
		{"parent_no_uuid", "parent: root\n", "parent_invalid"},
		{"parent_upper_case", "parent: " + strings.ToUpper(idB) + "\n", "parent_invalid"},
		{"parent_is_the_block", "parent: " + idA + "\n", "parent_invalid"},
		{"metadata_without_a_value", "metadata:\n", "frontmatter_invalid"},
		{"metadata_array", "metadata: [1]\n", "metadata_invalid"},
		{"metadata_text", "metadata: source=docuware\n", "metadata_invalid"},
		{"metadata_cut", `metadata: {"a":1` + "\n", "metadata_invalid"},
		{"metadata_two_objects", "metadata: {} {}\n", "metadata_invalid"},
		{"metadata_key_twice", `metadata: {"a":1,"a":2}` + "\n", "metadata_invalid"},
		{"metadata_key_twice_nested", `metadata: {"a":[{"b":1,"b":2}]}` + "\n", "metadata_invalid"},
		{"metadata_nul", `metadata: {"a":"\u0000"}` + "\n", "metadata_invalid"},
		{"metadata_nul_in_key", `metadata: {"a\u0000":1}` + "\n", "metadata_invalid"},
		{"metadata_lone_surrogate", `metadata: {"a":"\udc00"}` + "\n", "metadata_invalid"},
		{"metadata_lone_high", `metadata: {"a":"\uD83D"}` + "\n", "metadata_invalid"},
		{"metadata_high_then_bmp", `metadata: {"a":"\ud83d\u0041"}` + "\n", "metadata_invalid"},
		{"metadata_two_highs", `metadata: {"\ud83d\ud83d\udded":1}` + "\n", "metadata_invalid"},
		{"metadata_guard_key", `metadata: {"guard_checked_at":"2026-01-02"}` + "\n", "metadata_invalid"},
		{"metadata_guard_key_escaped", `metadata: {"gu\u0061rd_status":"clean"}` + "\n", "metadata_invalid"},
		{"metadata_is_meta", `metadata: {"is_meta":true}` + "\n", "metadata_invalid"},
		{"metadata_audit", `metadata: {"sensitivity_audit":[]}` + "\n", "metadata_invalid"},
		{"metadata_provenance", `metadata: {"provenance":{"arm":"digest"}}` + "\n", "metadata_invalid"},
		{"metadata_raw_tab", "metadata: {\"a\":\t1}\n", "frontmatter_invalid"},
		{"metadata_raw_bidi", "metadata: {\"a\":\"\u202e\"}\n", "frontmatter_invalid"},
		{"metadata_twice", "metadata: {}\nmetadata: {}\n", "frontmatter_invalid"},
		{"key_in_upper_case", "Created_at: 2026-01-02T03:04:05Z\n", "frontmatter_invalid"},
		{"key_with_double_underscore", "created__at: 2026-01-02T03:04:05Z\n", "frontmatter_invalid"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wantOnly(t, verifyDir(t, with(c.extra).write(t)), c.want)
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
	if _, err := Verify(os.DirFS(dir), Limits{}); err == nil {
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
		{"ctx_version_empty", func(m *Manifest) { m.CtxVersion = "" }, "ctx_version_missing"},
		{"ctx_version_blank", func(m *Manifest) { m.CtxVersion = " " }, "ctx_version_missing"},
		{"ctx_version_of_a_build_without_a_tag", func(m *Manifest) { m.CtxVersion = "dev" }, ""},
		{"ctx_version_with_escape", func(m *Manifest) { m.CtxVersion = "v5\x1b" }, "manifest_text_invalid"},
		{"ctx_version_of_two_lines", func(m *Manifest) { m.CtxVersion = "v5.104.0\nv5.105.0" }, "manifest_text_invalid"},
		// The format caps no text field of the manifest; the caller's bound does.
		{"ctx_version_of_any_length", func(m *Manifest) { m.CtxVersion = strings.Repeat("v", 64<<10) }, ""},
		{"generated_at_with_offset", func(m *Manifest) { m.GeneratedAt = "2026-12-11T17:00:00+01:00" }, "generated_at_invalid"},
		{"generated_at_no_such_time", func(m *Manifest) { m.GeneratedAt = "2026-02-30T99:99:99Z" }, "generated_at_invalid"},
		{"generated_at_year_zero", func(m *Manifest) { m.GeneratedAt = "0000-01-01T00:00:00Z" }, "generated_at_invalid"},
		{"generated_at_year_one", func(m *Manifest) { m.GeneratedAt = "0001-01-01T00:00:00Z" }, ""},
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
		"ctx_version":  func(m *Manifest) { m.CtxVersion = "v5.104.1" },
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
		Title: "A <b> & c", License: "MIT", Ceiling: "internal", GeneratedBy: "ctx", CtxVersion: "v5.104.0", GeneratedAt: "2026-12-11T16:00:00Z",
		ManifestSHA256: "ignored", Signature: json.RawMessage(`"ignored"`),
		Blocks: []ManifestEntry{{File: blockPath(idA), SHA256: strings.Repeat("0", 64)}},
	}
	got, err := CanonicalManifest(man)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"format":"ctx-pack/1","pack_id":"` + packID + `","source":"` + sourceID + `","name":"p","version":3,` +
		`"title":"A <b> & c","description":"","license":"MIT","ceiling":"internal","generated_by":"ctx","ctx_version":"v5.104.0",` +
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
		License: "CC-BY-4.0", Ceiling: "personal", GeneratedBy: "ctx", CtxVersion: "v5.104.0", GeneratedAt: "2026-12-21T09:00:00Z",
		Blocks: []ManifestEntry{{File: blockPath(idA), SHA256: strings.Repeat("0", 64)}},
	}
	got, err = CanonicalManifest(man)
	if err != nil {
		t.Fatal(err)
	}
	want = `{"format":"ctx-pack/1","pack_id":"` + packID + `","source":"` + sourceID + `","name":"docuware","version":7,` +
		`"title":"Wissen für DocuWare","description":"Zitat: \"so\" \\ Pfad, 日本語, 🙂, <b> & é","license":"CC-BY-4.0",` +
		`"ceiling":"personal","generated_by":"ctx","ctx_version":"v5.104.0","generated_at":"2026-12-21T09:00:00Z","links_sha256":"",` +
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
		{"later_format_with_a_new_key", replace(`"ctx-pack/1",`, `"ctx-pack/2", "scopes": [],`), "format_unsupported"},
		{"later_format_with_other_blocks", replace(`"ctx-pack/1",`, `"ctx-pack/2", "blocks": {},`), "format_unsupported"},
		{"later_format_then_this_one", replace(`"ctx-pack/1",`, `"ctx-pack/2", "format": "ctx-pack/1",`), "format_unsupported"},
		{"this_format_then_a_later_one", replace(`"ctx-pack/1",`, `"ctx-pack/1", "format": "ctx-pack/2",`), "manifest_invalid"},
		{"format_is_not_the_first_key", replace(`"format": "ctx-pack/1",`, `"title": "x", "format": "ctx-pack/1",`), "manifest_invalid"},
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

// A pack written before ctx_version was part of the format has no such key, and
// its hash is that of the form without it. It is refused, and the finding says
// what is missing.
func TestVerifyRefusesAManifestWithoutCtxVersion(t *testing.T) {
	f := twoBlocks()
	f.before = func(m *Manifest) { m.CtxVersion = "" }
	f.after = func(m *Manifest) {
		canonical, err := CanonicalManifest(*m)
		if err != nil {
			t.Fatal(err)
		}
		m.ManifestSHA256 = sha(strings.Replace(string(canonical), `"ctx_version":"",`, "", 1))
	}
	f.raw = func(raw []byte) []byte {
		without := strings.Replace(string(raw), "  \"ctx_version\": \"\",\n", "", 1)
		if without == string(raw) || strings.Contains(without, "ctx_version") {
			t.Fatalf("the fixture still names ctx_version: %s", without)
		}
		return []byte(without)
	}
	rep := verifyDir(t, f.write(t))
	wantOnly(t, rep, "ctx_version_missing", "manifest_hash_mismatch")
	if detail := rep.Findings[0].Detail; !strings.HasPrefix(detail, "ctx_version is missing") {
		t.Fatalf("detail = %q", detail)
	}
}

// ctx_version says who wrote the pack and touches nothing the pack holds: under
// two versions the manifest has two hashes, and every block id, the parent, the
// reference by id in a text and the link are the same bytes.
func TestCtxVersionLeavesIDsAndReferencesAsTheyAre(t *testing.T) {
	text := "See block " + idB + " and block " + idOther + ".\n"
	links := link(idA, idB, "") + structural(idB, idOther, "part-of", "")
	hashes := map[string]bool{}
	for _, version := range []string{"v5.104.0", "v6.0.0"} {
		f := twoBlocks()
		f.files[blockPath(idA)] = block(idA, "reference", "T", "parent: "+idOther+"\n", text)
		f.links = &links
		f.before = func(m *Manifest) { m.CtxVersion = version }
		dir := f.write(t)
		rep := verifyDir(t, dir)
		wantOnly(t, rep)
		if rep.PackID != packID || rep.Links != 2 {
			t.Fatalf("%s: report %+v", version, rep)
		}
		read := func(name string) []byte {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		man, detail := decodeManifest(bytes.NewReader(read("pack.json")))
		if detail != "" || man.CtxVersion != version || man.PackID != packID || man.Source != sourceID || len(man.Blocks) != 2 {
			t.Fatalf("%s: detail %q, manifest %+v", version, detail, man)
		}
		hashes[man.ManifestSHA256] = true
		for i, id := range f.order {
			fm, content, err := ParseFrontmatter(read(man.Blocks[i].File))
			if err != nil || man.Blocks[i].File != blockPath(id) || fm.ID != id {
				t.Fatalf("%s: block %d is %s with id %q (%v), want %s", version, i, man.Blocks[i].File, fm.ID, err, id)
			}
			if id == idA && (fm.Parent != idOther || string(content) != text) {
				t.Fatalf("%s: parent %q, content %q", version, fm.Parent, content)
			}
		}
		if got := string(read("links.jsonl")); got != links {
			t.Fatalf("%s: links %q, want %q", version, got, links)
		}
	}
	if len(hashes) != 2 {
		t.Fatal("manifest_sha256 does not depend on ctx_version")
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
		// Read as a stream, the first zero byte ends it: the size the file
		// claims is never read, with a bound or without one.
		wantOnly(t, verifyDir(t, dir), "manifest_invalid")
		wantOnly(t, verifyDirWithin(t, dir, Limits{FileBytes: 1 << 20}), "manifest_invalid")
	})
	t.Run("past_the_callers_bound", func(t *testing.T) {
		dir := twoBlocks().write(t)
		info, err := os.Stat(filepath.Join(dir, "pack.json"))
		if err != nil {
			t.Fatal(err)
		}
		wantOnly(t, verifyDirWithin(t, dir, Limits{FileBytes: info.Size()}))
		wantOnly(t, verifyDirWithin(t, dir, Limits{FileBytes: info.Size() - 1}), "manifest_too_large")
	})
	t.Run("missing", func(t *testing.T) {
		dir := twoBlocks().write(t)
		if err := os.Remove(filepath.Join(dir, "pack.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := Verify(os.DirFS(dir), Limits{}); !errors.Is(err, fs.ErrNotExist) {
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
		"category_nul":     "---\nid: " + idA + "\ncategory: \"c\\x00at\"\ntitle: T\n---\nx\n",
		"tag_nul":          "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [\"g\\x00\"]\n---\nx\n",
		"title_esc_plain":  "---\nid: " + idA + "\ncategory: reference\ntitle: t\x1bx\n---\nx\n",
		"title_c1_plain":   "---\nid: " + idA + "\ncategory: reference\ntitle: t\u009bx\n---\nx\n",
		"title_tab_plain":  "---\nid: " + idA + "\ncategory: reference\ntitle: a\tb\n---\nx\n",
		"title_tab_quoted": "---\nid: " + idA + "\ncategory: reference\ntitle: \"a\tb\"\n---\nx\n",
		"title_del_plain":  "---\nid: " + idA + "\ncategory: reference\ntitle: a\x7fb\n---\nx\n",
		"category_bidi":    "---\nid: " + idA + "\ncategory: c\u202e\ntitle: T\n---\nx\n",
		"tag_bidi_quoted":  "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntags: [\"a\u202e\"]\n---\nx\n",
		"type_esc":         "---\nid: " + idA + "\ncategory: reference\ntitle: T\ntype: \"k\\u001b\"\n---\nx\n",
		"sensitivity_esc":  "---\nid: " + idA + "\ncategory: reference\ntitle: T\nsensitivity: \"public\\u001b\"\n---\nx\n",
		"title_bidi_plain": "---\nid: " + idA + "\ncategory: reference\ntitle: t\u2066x\n---\nx\n",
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
	file := block(idA, "reference", "T", `tags: ["a, b", "say \"hi\"", plain, "&quoted", !bang, "", "back\\slash"]`+"\n", "x\n")
	wantOnly(t, verifyDir(t, oneBlock(file).write(t)))
	fm, _, err := ParseFrontmatter([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a, b", `say "hi"`, "plain", "&quoted", "!bang", "", `back\slash`}; !slices.Equal(fm.Tags, want) {
		t.Fatalf("tags = %q, want %q", fm.Tags, want)
	}
}

// The format has no cap on the number of blocks: those of a whole instance,
// however many, fit in one pack.
func TestVerifyHasNoBlockCountCap(t *testing.T) {
	f := &fixture{files: map[string]string{}}
	const n = 1500
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("0198c0de-0000-7000-8000-%012x", i)
		f.order = append(f.order, id)
		f.files[blockPath(id)] = block(id, "reference", fmt.Sprintf("T %d", i), "", "x\n")
	}
	rep := verifyDir(t, f.write(t))
	wantOnly(t, rep)
	if rep.Blocks != n {
		t.Fatalf("blocks = %d, want %d", rep.Blocks, n)
	}
}

// pack.json is read as a stream. Whatever the reads cut — a character in two,
// a token, an entry — the manifest decodes the same, and a wrong byte is found
// wherever it stands.
func TestManifestStreamIsReadOneByteAtATime(t *testing.T) {
	man := Manifest{Format: FormatV1, Title: "Größe 漢字 🧭", Blocks: []ManifestEntry{{File: blockPath(idA), SHA256: sha("a")}}}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	src := &source{r: iotest.OneByteReader(bytes.NewReader(raw))}
	got, detail := decodeManifest(src)
	if detail != "" || src.notUTF8 || got.Title != man.Title || len(got.Blocks) != 1 || got.Blocks[0] != man.Blocks[0] {
		t.Fatalf("detail %q, notUTF8 %v, manifest %+v", detail, src.notUTF8, got)
	}
	for name, bad := range map[string][]byte{
		"wrong_byte":        bytes.Replace(raw, []byte("漢"), []byte("\xe6\xbc\xff"), 1),
		"cut_at_the_end":    raw[:bytes.Index(raw, []byte("漢"))+2],
		"continuation_only": bytes.Replace(raw, []byte("漢"), []byte("\xa2"), 1),
	} {
		src := &source{r: iotest.OneByteReader(bytes.NewReader(bad))}
		if _, detail := decodeManifest(src); detail == "" || !src.notUTF8 {
			t.Errorf("%s: detail %q, notUTF8 %v, want a refused read", name, detail, src.notUTF8)
		}
	}
}

func link(source, target, rest string) string {
	return `{"kind":"dream","source":"` + source + `","target":"` + target + `","relationship":"topical"` + rest + "}\n"
}

func structural(source, target, class, rest string) string {
	return `{"kind":"structural","source":"` + source + `","target":"` + target + `","relationship":"` + class + `"` + rest + "}\n"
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
		// Longer than pack.json, which the same bound holds for.
		body := link(idA, idB, `,"metadata":{"pad":"`+strings.Repeat("x", 4096)+`"}`) + link(idB, idA, "")
		dir := with(body).write(t)
		wantOnly(t, verifyDirWithin(t, dir, Limits{FileBytes: int64(len(body))}))
		wantOnly(t, verifyDirWithin(t, dir, Limits{FileBytes: int64(len(body)) - 1}), "links_too_large")
	})

	lines := map[string]string{
		"neither_end_in_the_pack": link(idOther, idC, ""),
		"same_block":              link(idA, idA, ""),
		"source_no_uuid":          link("a", idB, ""),
		"target_in_upper_case":    link(idA, strings.ToUpper(idB), ""),
		"relationship_missing":    `{"kind":"dream","source":"` + idA + `","target":"` + idB + `"}` + "\n",
		"relationship_grammar":    `{"kind":"dream","source":"` + idA + `","target":"` + idB + `","relationship":"Topical"}` + "\n",
		"confidence_above_one":    link(idA, idB, `,"confidence":1.5`),
		"confidence_negative":     link(idA, idB, `,"confidence":-0.1`),
		"confidence_as_text":      link(idA, idB, `,"confidence":"high"`),
		"unknown_key":             link(idA, idB, `,"scope":"private"`),
		"key_in_another_case":     `{"kind":"dream","Source":"` + idA + `","target":"` + idB + `","relationship":"topical"}` + "\n",
		"duplicate_key":           link(idA, idB, `,"target":"`+idC+`"`),
		"two_objects_on_a_line":   strings.TrimSuffix(link(idA, idB, ""), "\n") + strings.TrimSuffix(link(idB, idA, ""), "\n") + "\n",
		"not_json":                "source,target\n",
		"empty_line":              link(idA, idB, "") + "\n",
		"crlf":                    strings.TrimSuffix(link(idA, idB, ""), "\n") + "\r\n",
		"no_final_line_feed":      strings.TrimSuffix(link(idA, idB, ""), "\n"),
		"same_pair_twice":         link(idA, idB, "") + link(idA, idB, `,"confidence":0.1`),
		"invalid_utf8":            "\xff\n",
		"kind_missing":            `{"source":"` + idA + `","target":"` + idB + `","relationship":"topical"}` + "\n",
		"kind_unknown":            `{"kind":"graph","source":"` + idA + `","target":"` + idB + `","relationship":"topical"}` + "\n",
		"blank_before_the_object": " " + link(idA, idB, ""),
		"blank_after_the_object":  strings.TrimSuffix(link(idA, idB, ""), "\n") + " \n",
		"tab_in_the_line":         strings.Replace(link(idA, idB, ""), ",", ",\t", 1),
		"del_in_the_line":         link(idA, idB, `,"metadata":{"a":"`+"\x7f"+`"}`),
		"endless_line_of_zeros":   strings.Repeat("\x00", 300<<10) + "\n",
		"endless_line_no_json":    "{" + strings.Repeat("\x00", 300<<10) + "\n",
		"metadata_no_object":      link(idA, idB, `,"metadata":[1]`),
		"metadata_null":           link(idA, idB, `,"metadata":null`) + link(idA, idB, ""),
		"metadata_key_twice":      link(idA, idB, `,"metadata":{"a":{"b":1,"b":2}}`),
		"metadata_nul":            link(idA, idB, `,"metadata":{"a":"x\u0000"}`),
		"metadata_lone_surrogate": link(idA, idB, `,"metadata":{"a":"\ud800"}`),
		"rationale_lone_low":      link(idA, idB, `,"rationale":"a\udc00"`),
		"rationale_high_then_bmp": link(idA, idB, `,"rationale":"\ud83d\u0041"`),
		"raw_c1_in_metadata":      structural(idA, idB, "references", `,"metadata":{"note":"a`+"\u0085"+`"}`),
		"raw_bidi_in_metadata":    link(idA, idB, `,"metadata":{"note":"a`+"\u202e"+`"}`),
		"raw_bidi_in_rationale":   link(idA, idB, `,"rationale":"a`+"\u2066"+`"`),
		"dream_other_name":        `{"kind":"dream","source":"` + idA + `","target":"` + idB + `","relationship":"comment_of"}` + "\n",
		"structural_class":        structural(idA, idB, "Duplicate_Of", ""),
		"structural_dream_name":   structural(idA, idB, "supersedes", ""),
		"structural_confidence":   structural(idA, idB, "references", `,"confidence":0.5`),
		"structural_pinned":       structural(idA, idB, "references", `,"pinned":true`),
		"structural_rationale":    structural(idA, idB, "references", `,"rationale":"x"`),
		"structural_raw":          structural(idA, idB, "references", `,"raw_confidence":0.5`),
		"structural_version":      structural(idA, idB, "references", `,"dream_version":1`),
		"structural_origin_form":  structural(idA, idB, "references", `,"origin":"By Hand"`),
		"dream_origin":            link(idA, idB, `,"origin":"system"`),
		"raw_confidence_above":    link(idA, idB, `,"raw_confidence":1.01`),
		"pinned_as_text":          link(idA, idB, `,"pinned":"yes"`),
		"pinned_null":             link(idA, idB, `,"pinned":null`),
		"rationale_nul":           link(idA, idB, `,"rationale":"a\u0000"`),
		"rationale_as_number":     link(idA, idB, `,"rationale":1`),
		"version_negative":        link(idA, idB, `,"dream_version":-1`),
		"version_past_smallint":   link(idA, idB, `,"dream_version":32768`),
		"version_fraction":        link(idA, idB, `,"dream_version":1.5`),
		"created_at_offset":       link(idA, idB, `,"created_at":"2026-01-02T03:04:05+01:00"`),
		"created_at_year_zero":    link(idA, idB, `,"created_at":"0000-01-01T00:00:00Z"`),
		"metadata_guard_key":      link(idA, idB, `,"metadata":{"guard_verdict":{"a":1}}`),
		"metadata_provenance":     structural(idA, idB, "references", `,"metadata":{"provenance":1}`),
		"metadata_is_meta":        link(idA, idB, `,"metadata":{"is_meta":true}`),
		"metadata_number":         link(idA, idB, `,"metadata":{"a":1e999999}`),
		"structural_class_twice":  structural(idA, idB, "references", "") + structural(idA, idB, "references", ""),
	}
	for name, body := range lines {
		t.Run(name, func(t *testing.T) {
			wantOnly(t, verifyDir(t, with(body).write(t)), "link_invalid")
		})
	}
	t.Run("kinds_and_classes", func(t *testing.T) {
		// A pair may carry a dream link and structural links of several
		// classes: the keys of the two tables.
		// Every column of the two tables has a key.
		body := link(idA, idB, `,"confidence":0.5,"raw_confidence":0.75,"pinned":true,"rationale":"Zeile 1\nZeile 2 \ufffd `+"\ufffd"+` \ud83e\udded \\ud800 \u202e","dream_version":3,"created_at":"2026-01-02T03:04:05.000001Z","metadata":{"model":"m","runs":[1,2],"note":{"a":null,"a2":"ü `+"\ufffd"+`","guard_status":"nested"}}`) +
			structural(idA, idB, "references", `,"origin":"system","created_at":"2026-01-02T03:04:05Z","metadata":{"issue":12}`) + structural(idA, idB, "duplicate-of", `,"origin":"forge-sync"`) +
			structural(idB, idA, "references", "") + structural(idOther, idA, "references", "")
		rep := verifyDir(t, with(body).write(t))
		wantOnly(t, rep)
		if rep.Links != 5 {
			t.Fatalf("links = %d, want 5", rep.Links)
		}
	})
	t.Run("a_long_line_is_read_whole", func(t *testing.T) {
		// Longer than the reader's buffer: metadata has no cap of its own.
		wantOnly(t, verifyDir(t, with(link(idA, idB, `,"metadata":{"text":"`+strings.Repeat("ä", 100<<10)+`"}`)+link(idB, idA, "")).write(t)))
	})
	// A NUL or another raw control byte ends the read: one finding, and a
	// sparse file costs one read whatever size it claims.
	t.Run("the_read_ends_at_a_control_byte", func(t *testing.T) {
		for name, body := range map[string]string{
			"zeros":  link(idA, idB, "") + strings.Repeat("\x00\n", 1000),
			"crlf":   strings.Repeat(strings.TrimSuffix(link(idA, idB, ""), "\n")+"\r\n", 1000),
			"tab":    "\t\n" + strings.Repeat("x\n", 1000),
			"in_fat": "{" + strings.Repeat("a", 200<<10) + "\x01" + strings.Repeat("\nx", 1000) + "\n",
		} {
			rep := verifyDir(t, with(body).write(t))
			if len(rep.Findings) != 1 || rep.Findings[0].Code != "link_invalid" || !strings.Contains(rep.Findings[0].Detail, "not read further") {
				t.Errorf("%s: findings = %v, want the one that ends the read", name, rep.Findings)
			}
		}
	})
	t.Run("every_dream_relationship", func(t *testing.T) {
		body := ""
		for i, name := range []string{"topical", "factual", "causal", "recurrent", "supersedes"} {
			other := fmt.Sprintf("0198c0de-0000-7000-8000-0000000001%02x", i)
			body += strings.Replace(link(idA, other, ""), "topical", name, 1)
		}
		rep := verifyDir(t, with(body).write(t))
		wantOnly(t, rep)
		if rep.Links != 5 {
			t.Fatalf("links = %d, want 5", rep.Links)
		}
	})
	// Past the cap of listed faults the report still says that the read
	// ended, and how many lines it did not list.
	t.Run("the_read_ends_after_the_cap", func(t *testing.T) {
		rep := verifyDir(t, with(strings.Repeat("\n", maxLinkFindings+7)+"\x00\n"+strings.Repeat("\n", 100)).write(t))
		if len(rep.Findings) != maxLinkFindings+2 {
			t.Fatalf("%d findings, want %d, the end of the read and the rest", len(rep.Findings), maxLinkFindings)
		}
		var ended, rest bool
		for _, f := range rep.Findings {
			ended = ended || strings.Contains(f.Detail, fmt.Sprintf("line %d: ", maxLinkFindings+8)) && strings.Contains(f.Detail, "not read further")
			rest = rest || strings.HasPrefix(f.Detail, "7 more lines")
		}
		if !ended || !rest {
			t.Fatalf("ended %v, rest %v in %v", ended, rest, rep.Findings)
		}
	})
	// A link to a block that is over the bound is not reported as leading
	// nowhere: the block is in the pack and was not read.
	t.Run("a_link_to_a_block_over_the_bound", func(t *testing.T) {
		f := with(link(idA, idB, ""))
		f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", strings.Repeat("x", 64<<10))
		rep := verifyDirWithin(t, f.write(t), Limits{FileBytes: 8 << 10})
		wantOnly(t, rep, "file_too_large")
	})
	t.Run("sparse_file", func(t *testing.T) {
		f := with("")
		f.before = func(m *Manifest) { m.LinksSHA256 = sha("claimed") }
		dir := f.write(t)
		file, err := os.Create(filepath.Join(dir, "links.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(1 << 40); err != nil {
			_ = file.Close()
			t.Skipf("cannot build the fixture: %v", err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		wantOnly(t, verifyDir(t, dir), "link_invalid")
	})
	t.Run("the_reverse_pair_is_another_link", func(t *testing.T) {
		wantOnly(t, verifyDir(t, with(link(idA, idB, "")+link(idB, idA, "")).write(t)))
	})
	// A file of line feeds alone has as many lines as bytes. It is read as a
	// stream, without a slice or a map slot per line, so what the check of the
	// file allocates does not grow with the number of lines, and the time it
	// computes grows with that number and not with its square. Two sizes are
	// compared with each other, not with a clock or a fixed amount. Half a byte
	// per line is less than any slot, and less than the file itself.
	//
	// The time is compared twice, because a loop over the lines before a line can
	// be expensive or cheap. The near comparison, 8 times the lines, comes first:
	// an expensive loop still ends there, and the test is red before the far one
	// starts. For r times the lines the computing time grows r times, and r*r
	// times with such a loop; the bound is the geometric mean, so the test asks
	// which of the two the growth is nearer to. Each size is measured twice and
	// the smaller time counts: an interruption adds time to one measurement, a
	// loop to every one.
	//
	// The far comparison, 256 times the lines, finds what is still small beside
	// the reading of a line at the near sizes: a cheap loop, or one that begins
	// behind them. There the computing time grows about 70 to 280 times without a
	// loop and thousands of times with one; the bound is 8 times 256. The race
	// detector makes the reading of a line dearer, so with it a cheap loop can
	// still pass.
	t.Run("line_feeds_only", func(t *testing.T) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		measured := func(n int) (allocated uint64, cpu int64, counted bool) {
			t.Helper()
			lines := strings.Repeat("\n", n)
			dir := t.TempDir()
			writeFile(t, dir, linksFile, lines)
			fsys, man := os.DirFS(dir), Manifest{LinksSHA256: sha(lines)}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start, _ := threadCPU(t)
			// The links alone: the rest of a pack is the same for both sizes,
			// and verifyDir's guard is for an entry that blocks.
			_, findings, err := validateLinks(fsys, man, packLayout{links: true}, nil, Limits{})
			end, counted := threadCPU(t)
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatal(err)
			}
			if len(findings) != maxLinkFindings+1 {
				t.Fatalf("%d findings, want %d and one line for the rest", len(findings), maxLinkFindings)
			}
			want := fmt.Sprintf("%d more lines", n-maxLinkFindings)
			if last := findings[len(findings)-1].Detail; !strings.HasPrefix(last, want) {
				t.Fatalf("last finding = %q, want %q", last, want)
			}
			return after.TotalAlloc - before.TotalAlloc, end - start, counted
		}
		{
			const few, many = 1 << 12, 1 << 15
			const r = float64(many / few)
			_, short, _ := measured(few)
			_, long, counted := measured(many)
			_, shortAgain, _ := measured(few)
			_, longAgain, _ := measured(many)
			short, long = min(short, shortAgain), min(long, longAgain)
			if counted && float64(long) > r*math.Sqrt(r)*float64(short) {
				t.Fatalf("%d lines took %d ns of computing time and %d lines %d, %d times as much for %d times the lines: a line costs more the later it stands",
					few, short, many, long, long/max(short, 1), many/few)
			}
		}
		const few, many = 1 << 10, 1 << 18
		base, short, _ := measured(few)
		grown, long, counted := measured(many)
		if limit := base + (many-few)/2; grown > limit {
			t.Fatalf("%d lines allocated %d bytes and %d lines %d, want at most %d: something is kept per line", few, base, many, grown, limit)
		}
		if counted && long > 8*(many/few)*short {
			t.Fatalf("%d lines took %d ns of computing time and %d lines %d, %d times as much for %d times the lines: a line costs more the later it stands",
				few, short, many, long, long/max(short, 1), many/few)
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

// A block file falls under the caller's bound like pack.json and links.jsonl,
// and without one a sparse block file still ends at its first chunk.
func TestVerifyBlockFileBoundAndSparseFile(t *testing.T) {
	f := twoBlocks()
	f.files[blockPath(idB)] = block(idB, "infrastructure", "Vaultwarden-Backup", "", strings.Repeat("x", 64<<10))
	dir := f.write(t)
	size := int64(len(f.files[blockPath(idB)]))
	wantOnly(t, verifyDirWithin(t, dir, Limits{FileBytes: size}))
	wantOnly(t, verifyDirWithin(t, dir, Limits{FileBytes: size - 1}), "file_too_large")

	dir = twoBlocks().write(t)
	file, err := os.Create(filepath.Join(dir, blockPath(idB)))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(1 << 40); err != nil {
		_ = file.Close()
		t.Skipf("cannot build the fixture: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	wantOnly(t, verifyDir(t, dir), "content_nul")
}

// askRecorder notes the largest read it was asked for.
type askRecorder struct {
	r       io.Reader
	largest int
}

func (a *askRecorder) Read(p []byte) (int, error) {
	a.largest = max(a.largest, len(p))
	return a.r.Read(p)
}

// With a bound the source never asks the file for more than the budget and
// the one byte that shows the file is longer.
func TestSourceAsksForNoMoreThanItsBudget(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1<<20)
	for _, limit := range []int64{16, 4096, 1 << 20, math.MaxInt64 - 1, math.MaxInt64} {
		rec := &askRecorder{r: bytes.NewReader(data)}
		src := &source{r: rec, limit: limit}
		n, _ := io.Copy(io.Discard, src)
		wantLarge := limit < int64(len(data))
		if src.tooLarge != wantLarge || n > limit || int64(rec.largest)-1 > limit {
			t.Errorf("limit %d: passed on %d bytes, largest read %d, tooLarge %v", limit, n, rec.largest, src.tooLarge)
		}
	}
}

// The largest bound a caller can name is a bound like any other: no sum with
// it overflows, for pack.json, links.jsonl or a block file.
func TestVerifyWithTheLargestBound(t *testing.T) {
	f := twoBlocks()
	links := link(idA, idB, "")
	f.links = &links
	dir := f.write(t)
	for _, limit := range []int64{math.MaxInt64 - 1, math.MaxInt64} {
		wantOnly(t, verifyDirWithin(t, dir, Limits{FileBytes: limit}))
	}
}
