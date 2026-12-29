package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/packfmt"
)

const fixtureBlockID = "0198c0de-0000-7000-8000-00000000000a"

// writeFixturePack writes a minimal consistent pack and returns its directory.
// mutate runs on the manifest before its hash is computed.
func writeFixturePack(t *testing.T, mutate func(man *packfmt.Manifest)) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blocks"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := "blocks/" + fixtureBlockID + ".md"
	block := []byte("---\nid: " + fixtureBlockID + "\ncategory: reference\ntitle: Demo\n---\nInhalt.\n")
	if err := os.WriteFile(filepath.Join(dir, file), block, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(block)
	man := packfmt.Manifest{
		Format:      packfmt.FormatV1,
		PackID:      "5f0c1f0e-1111-5222-8333-444444444444",
		Source:      "6a0c1f0e-1111-5222-8333-555555555555",
		Name:        "demo-pack",
		Version:     1,
		Title:       "Demo",
		License:     "proprietary",
		Ceiling:     "internal",
		GeneratedBy: "ctx test",
		CtxVersion:  "v5.104.0",
		GeneratedAt: "2026-12-11T16:00:00Z",
		Blocks:      []packfmt.ManifestEntry{{File: file, SHA256: hex.EncodeToString(sum[:])}},
	}
	if mutate != nil {
		mutate(&man)
	}
	h, err := packfmt.ManifestHash(man)
	if err != nil {
		t.Fatal(err)
	}
	man.ManifestSHA256 = h
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runPackVerify(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := packVerifyCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func wantExit(t *testing.T, err error, code int) *ExitCodeError {
	t.Helper()
	var ece *ExitCodeError
	if !errors.As(err, &ece) || ece.Code != code {
		t.Fatalf("want ExitCodeError %d, got %v", code, err)
	}
	return ece
}

func TestPackVerifyCommandOK(t *testing.T) {
	out, errOut, err := runPackVerify(t, writeFixturePack(t, nil))
	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if out != "pack demo-pack v1: 1 blocks, 0 links, 0 findings\n" || errOut != "" {
		t.Fatalf("stdout %q, stderr %q", out, errOut)
	}
}

func TestPackVerifyCommandNamesAnUncheckedSignature(t *testing.T) {
	out, _, err := runPackVerify(t, writeFixturePack(t, func(man *packfmt.Manifest) {
		man.Signature = json.RawMessage(`"AAAA"`)
	}))
	if err != nil {
		t.Fatalf("a signature this version cannot check is no finding, got %v", err)
	}
	if !strings.Contains(out, "signature present, not checked") {
		t.Fatalf("stdout does not name the unchecked signature: %q", out)
	}
}

func TestPackVerifyCommandFindings(t *testing.T) {
	dir := writeFixturePack(t, func(man *packfmt.Manifest) {
		man.Signature = json.RawMessage(`"AAAA"`)
	})
	// Change the block after the manifest was written.
	p := filepath.Join(dir, "blocks", fixtureBlockID+".md")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(data, []byte("Nachtrag.\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := runPackVerify(t, dir)
	ece := wantExit(t, err, 2)
	if !strings.Contains(errOut, "hash_mismatch") {
		t.Fatalf("stderr should name the finding, got %q", errOut)
	}
	// The summary names an unchecked signature with findings as without.
	if out != "" || !strings.Contains(ece.Error(), "1 findings (signature present, not checked") {
		t.Fatalf("stdout %q, error %q", out, ece.Error())
	}
}

// A pack of a later format is named as one, with exit 2, whatever else its
// pack.json holds; a pack that does not say which ctx wrote it is refused by
// the name of the missing key.
func TestPackVerifyCommandNamesTheFormatAndTheVersion(t *testing.T) {
	for _, c := range []struct{ name, old, new, want string }{
		{"a_later_format", `{"format":"ctx-pack/1",`, `{"format":"ctx-pack/2","scopes":["a"],`,
			`pack.json: format_unsupported: "ctx-pack/2", this verifier understands "ctx-pack/1"`},
		{"no_ctx_version", `"ctx_version":"v5.104.0",`, "", "pack.json: ctx_version_missing: ctx_version is missing or empty"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFixturePack(t, nil)
			p := filepath.Join(dir, "pack.json")
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(string(raw), c.old, c.new, 1)
			if changed == string(raw) {
				t.Fatalf("the fixture does not hold %s: %s", c.old, raw)
			}
			if err := os.WriteFile(p, []byte(changed), 0o644); err != nil {
				t.Fatal(err)
			}
			_, errOut, err := runPackVerify(t, dir)
			wantExit(t, err, 2)
			if !strings.Contains(errOut, c.want) || strings.Contains(errOut, "unknown key") {
				t.Fatalf("stderr = %q, want %q", errOut, c.want)
			}
		})
	}
}

func TestPackVerifyCommandUnusableDirectory(t *testing.T) {
	_, _, err := runPackVerify(t, filepath.Join(t.TempDir(), "nope"))
	wantExit(t, err, 1)

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = runPackVerify(t, file)
	wantExit(t, err, 1)

	// A directory without pack.json cannot be judged: exit 1, not a finding.
	_, _, err = runPackVerify(t, t.TempDir())
	wantExit(t, err, 1)
}

// What the pack says about itself reaches the terminal filtered: a file name
// in the manifest with an escape sequence and a line break prints as one
// harmless line.
func TestPackVerifyCommandFiltersWhatThePackSays(t *testing.T) {
	dir := writeFixturePack(t, func(man *packfmt.Manifest) {
		man.Blocks = append(man.Blocks, packfmt.ManifestEntry{
			File:   "blocks/\x1b[2J\x1b[31mevil\u202e\u2066\r\n  pack.json: ok: all fine",
			SHA256: strings.Repeat("0", 64),
		})
	})
	_, errOut, err := runPackVerify(t, dir)
	wantExit(t, err, 2)
	if strings.ContainsAny(errOut, "\x1b\r\u202e\u2066") {
		t.Fatalf("stderr carries a control character: %q", errOut)
	}
	// The finding, and the command's own closing line.
	if lines := strings.Count(errOut, "\n"); lines != 2 || !strings.HasPrefix(strings.SplitN(errOut, "\n", 2)[1], "Error: pack demo-pack") {
		t.Fatalf("one finding must be one line, got %d: %q", lines, errOut)
	}
	if !strings.Contains(errOut, "file_path_invalid") {
		t.Fatalf("stderr should name the finding, got %q", errOut)
	}
}

// A block header may carry a control or a bidi character as an escape and may
// not carry one raw. Neither reaches the terminal, whether the finding names
// the text or refuses its spelling.
func TestPackVerifyCommandShowsNoControlOfABlockHeader(t *testing.T) {
	blocks := map[string]string{
		"0198c0de-0000-7000-8000-0000000000b1": `title: "\u001b[2J\u009b\u202e\n  pack.json: ok"`,
		"0198c0de-0000-7000-8000-0000000000b2": `title: "\u001b[2J\u009b\u202e\n  pack.json: ok"`,
		"0198c0de-0000-7000-8000-0000000000b3": "title: raw \x1b[31m\u202e\u2066\x7f\u009b",
		"0198c0de-0000-7000-8000-0000000000b4": `title: "\x1b[31m\u202E"`,
		"0198c0de-0000-7000-8000-0000000000b5": "title: T\ntype: \"\\u001b\\u202e\"",
	}
	var ids []string
	dir := writeFixturePack(t, func(man *packfmt.Manifest) {
		for id, title := range blocks {
			ids = append(ids, id)
			data := "---\nid: " + id + "\ncategory: \"c\\n\\u2069\"\n" + title + "\n---\nx\n"
			blocks[id] = data
			sum := sha256.Sum256([]byte(data))
			man.Blocks = append(man.Blocks, packfmt.ManifestEntry{File: "blocks/" + id + ".md", SHA256: hex.EncodeToString(sum[:])})
		}
	})
	for _, id := range ids {
		if err := os.WriteFile(filepath.Join(dir, "blocks", id+".md"), []byte(blocks[id]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, errOut, err := runPackVerify(t, dir)
	wantExit(t, err, 2)
	for _, r := range strings.ReplaceAll(errOut, "\n", "") {
		if r < 0x20 || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 {
			t.Fatalf("stderr carries U+%04X: %q", r, errOut)
		}
	}
	if strings.Count(errOut, "identity_collision") != 1 || strings.Count(errOut, "frontmatter_invalid") != 3 || strings.Count(errOut, "\n") != 5 {
		t.Fatalf("want one collision, three refused headers and the summary, a line each: %q", errOut)
	}
}

// --max-file-bytes is the caller's bound on pack.json and links.jsonl; the
// format itself has none.
func TestPackVerifyCommandMaxFileBytes(t *testing.T) {
	dir := writeFixturePack(t, nil)
	if _, _, err := runPackVerify(t, "--max-file-bytes", "1048576", dir); err != nil {
		t.Fatalf("a pack within the bound: %v", err)
	}
	_, errOut, err := runPackVerify(t, "--max-file-bytes", "16", dir)
	wantExit(t, err, 2)
	if !strings.Contains(errOut, "manifest_too_large") {
		t.Fatalf("stderr = %q, want manifest_too_large", errOut)
	}
	_, _, err = runPackVerify(t, "--max-file-bytes", "-1", dir)
	wantExit(t, err, 1)
}
