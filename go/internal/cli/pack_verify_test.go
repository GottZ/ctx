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

// writeFixturePack writes a minimal consistent pack and returns its directory.
func writeFixturePack(t *testing.T, mutate func(dir string)) string {
	t.Helper()
	return writeFixturePackAt(t, t.TempDir(), mutate)
}

// writeFixturePackAt writes the same minimal pack into dir — the envelope
// walker needs the fixture under a RELATIVE name in its working directory, so
// `pack import` reaches begin instead of failing on a missing directory.
func writeFixturePackAt(t *testing.T, dir string, mutate func(dir string)) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "blocks"), 0o755); err != nil {
		t.Fatal(err)
	}
	block := []byte("---\nid: demo\ncategory: reference\ntitle: Demo\n---\nInhalt.\n")
	if err := os.WriteFile(filepath.Join(dir, "blocks/0001-demo.md"), block, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(block)
	blocks := []packfmt.ManifestEntry{{File: "blocks/0001-demo.md", SHA256: hex.EncodeToString(sum[:])}}
	h, err := packfmt.ManifestHash(blocks)
	if err != nil {
		t.Fatal(err)
	}
	man := packfmt.Manifest{
		Format:         packfmt.FormatV1,
		Name:           "demo-pack",
		Version:        1,
		Title:          "Demo",
		License:        "proprietary",
		GeneratedBy:    "ctx test",
		GeneratedAt:    "2026-12-11T16:00:00Z",
		ManifestSHA256: h,
		Blocks:         blocks,
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(dir)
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

func TestPackVerifyCommandOK(t *testing.T) {
	dir := writeFixturePack(t, nil)
	out, _, err := runPackVerify(t, dir)
	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if !strings.Contains(out, "1 blocks, 0 findings") {
		t.Fatalf("unexpected stdout: %q", out)
	}
}

func TestPackVerifyCommandFindings(t *testing.T) {
	dir := writeFixturePack(t, func(d string) {
		// Break the block after the manifest was written.
		p := filepath.Join(d, "blocks/0001-demo.md")
		data, _ := os.ReadFile(p)
		_ = os.WriteFile(p, append(data, []byte("Nachtrag.\n")...), 0o644)
	})
	_, errOut, err := runPackVerify(t, dir)
	var ece *ExitCodeError
	if !errors.As(err, &ece) || ece.Code != 2 {
		t.Fatalf("want ExitCodeError 2, got %v", err)
	}
	if !strings.Contains(errOut, "hash_mismatch") {
		t.Fatalf("stderr should name the finding, got %q", errOut)
	}
}

func TestPackVerifyCommandMissingDir(t *testing.T) {
	_, _, err := runPackVerify(t, filepath.Join(t.TempDir(), "nope"))
	var ece *ExitCodeError
	if !errors.As(err, &ece) || ece.Code != 1 {
		t.Fatalf("want ExitCodeError 1, got %v", err)
	}
}
