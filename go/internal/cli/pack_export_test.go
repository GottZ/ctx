package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/packexport"
	"github.com/GottZ/ctx/internal/packfmt"
)

// packExportServer answers POST /api/pack/export with lines, or with status
// and an envelope, and keeps the body it was asked with.
type packExportServer struct {
	asked  map[string]any
	status int
	lines  []packexport.Line
	raw    string
}

func (s *packExportServer) client(t *testing.T) func() (*Client, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pack/export" || r.Method != http.MethodPost {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &s.asked); err != nil {
			t.Errorf("body %s: %v", body, err)
		}
		if s.status != 0 {
			w.WriteHeader(s.status)
			_, _ = w.Write([]byte(s.raw))
			return
		}
		w.Header().Set("Content-Type", packexport.ContentType)
		for _, line := range s.lines {
			_ = packexport.Encode(w, line)
		}
		_, _ = w.Write([]byte(s.raw))
	}))
	t.Cleanup(srv.Close)
	return func() (*Client, error) { return NewClient(Config{BaseURL: srv.URL, Key: "fixture-key"}), nil }
}

func runPackExport(t *testing.T, s *packExportServer, args ...string) (string, string, error) {
	t.Helper()
	cmd := packExportCmd(s.client(t))
	cmd.SilenceErrors = true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func packExportLines(refused bool) []packexport.Line {
	head := packexport.Head{PackID: "5f0c1f0e-1111-5222-8333-444444444444", Source: "6a0c1f0e-1111-5222-8333-555555555555",
		Ceiling: "public", CtxVersion: "v5.104.0", GeneratedAt: "2026-12-11T16:00:00Z", Scope: "main"}
	lines := []packexport.Line{
		{Kind: packexport.KindHead, Head: &head},
		{Kind: packexport.KindBlock, Block: &packexport.Block{ID: fixtureBlockID, Category: "reference", Title: "Demo\x1b[31m",
			Sensitivity: "public", Content: "Inhalt.\n", Bytes: 8}},
	}
	end := packexport.End{Blocks: 1, LeftOut: map[string]int{packexport.CodeAboveCeiling: 3, packexport.CodeDerived: 1}}
	if refused {
		lines = append(lines, packexport.Line{Kind: packexport.KindRefused, Refused: &packexport.Refusal{
			ID: "0198c0de-0000-7000-8000-00000000000b", Title: "leaky\ntitle", Code: packexport.CodeDetectorHit, Detail: "aws-key: an access key"}})
		end.LeftOut[packexport.CodeDetectorHit] = 1
	}
	return append(lines, packexport.Line{Kind: packexport.KindEnd, End: &end})
}

func TestPackExportCommandWritesThePack(t *testing.T) {
	s := &packExportServer{lines: packExportLines(false)}
	out := filepath.Join(t.TempDir(), "demo")
	stdout, stderr, err := runPackExport(t, s, "--name", "demo-pack", "--scope", "main", "--out", out,
		"--tags", "a,b", "--tags-all", "c", "--category", "reference", "--types", "knowledge", "--version", "4", "--license", "MIT")
	if err != nil {
		t.Fatalf("want success, got %v (stderr %q)", err, stderr)
	}
	want := "pack demo-pack v4: 1 blocks, 0 links, 8 bytes of content, ceiling public, written to " + out + "; left out: 3 above_ceiling 1 derived_block\n"
	if stdout != want || stderr != "" {
		t.Fatalf("stdout %q, stderr %q, want %q", stdout, stderr, want)
	}
	// What the flags say is what the server is asked; no level is sent that
	// the user did not name, so the settings key decides.
	asked, _ := json.Marshal(s.asked)
	if string(asked) != `{"category":"reference","dry_run":false,"include_derived":false,"include_issues":false,"links_outward":false,"name":"demo-pack","scope":"main","tags":["a","b"],"tags_all":["c"],"types":["knowledge"]}` {
		t.Errorf("asked %s", asked)
	}
	// The directory is a pack `ctx pack verify` calls consistent.
	verified, _, err := runPackVerify(t, out)
	if err != nil || verified != "pack demo-pack v4: 1 blocks, 0 links, 0 findings\n" {
		t.Fatalf("verify: %q %v", verified, err)
	}
	manifest, _ := os.ReadFile(filepath.Join(out, "pack.json"))
	if !bytes.Contains(manifest, []byte(`"title": "demo-pack"`)) || !bytes.Contains(manifest, []byte(`"license": "MIT"`)) {
		t.Errorf("pack.json: %s", manifest)
	}
}

func TestPackExportCommandFlagsOfOneExport(t *testing.T) {
	s := &packExportServer{lines: packExportLines(false)}
	_, _, err := runPackExport(t, s, "--name", "demo-pack", "--scope", "main", "--out", filepath.Join(t.TempDir(), "demo"),
		"--sensitivity", "credentials", "--include-derived", "--include-issues", "--links-outward")
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"sensitivity": "credentials", "include_derived": true, "include_issues": true, "links_outward": true} {
		if s.asked[key] != want {
			t.Errorf("asked %s = %v, want %v", key, s.asked[key], want)
		}
	}
}

// A refusal is named on stderr, filtered for the terminal, and the pack is
// written all the same: exit 2.
func TestPackExportCommandRefusal(t *testing.T) {
	s := &packExportServer{lines: packExportLines(true)}
	out := filepath.Join(t.TempDir(), "demo")
	stdout, stderr, err := runPackExport(t, s, "--name", "demo-pack", "--scope", "main", "--out", out)
	ece := wantExit(t, err, 2)
	if stdout != "" || stderr != "  0198c0de-0000-7000-8000-00000000000b: detector_hit: aws-key: an access key (leaky title)\n" {
		t.Errorf("stdout %q, stderr %q", stdout, stderr)
	}
	if !strings.Contains(ece.Msg, "1 blocks") || !strings.Contains(ece.Msg, "1 detector_hit") || !strings.Contains(ece.Msg, "written to") {
		t.Errorf("summary %q", ece.Msg)
	}
	if _, _, err := runPackVerify(t, out); err != nil {
		t.Errorf("the pack beside a refusal: %v", err)
	}
}

func TestPackExportCommandDryRun(t *testing.T) {
	s := &packExportServer{lines: packExportLines(false)}
	parent := t.TempDir()
	t.Chdir(parent)
	stdout, _, err := runPackExport(t, s, "--name", "demo-pack", "--scope", "main", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if s.asked["dry_run"] != true {
		t.Errorf("asked %v", s.asked)
	}
	// One line per block, the escape sequence of the title gone, then the
	// summary.
	want := fixtureBlockID + "  public              8  reference / Demo[31m\n" +
		"pack demo-pack v1: 1 blocks, 0 links, 8 bytes of content, ceiling public, nothing written (dry run); left out: 3 above_ceiling 1 derived_block\n"
	if stdout != want {
		t.Errorf("stdout %q, want %q", stdout, want)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Errorf("a dry run wrote %v", entries)
	}
}

func TestPackExportCommandFailures(t *testing.T) {
	whole := packExportLines(false)
	head := whole[0]
	cases := []struct {
		name   string
		server packExportServer
		want   string
	}{
		{"the server refuses", packExportServer{status: http.StatusForbidden, raw: `{"success":false,"error":"this key does not export that scope"}`}, "this key does not export that scope (HTTP 403)"},
		{"an envelope where the lines belong", packExportServer{raw: `{"success":false,"error":"gate failure"}` + "\n"}, "pack export: gate failure"},
		{"an answer that is no export", packExportServer{raw: `{"kind":"block"}` + "\n"}, "before its head line"},
		{"the answer ends early", packExportServer{lines: whole[:2]}, "before its end line"},
		{"the server ends the export", packExportServer{lines: []packexport.Line{head, {Kind: packexport.KindError, Error: "failed on the server"}}}, "failed on the server"},
		{"no block", packExportServer{lines: []packexport.Line{head, {Kind: packexport.KindEnd, End: &packexport.End{LeftOut: map[string]int{packexport.CodeAboveCeiling: 2}}}}}, "no block to write. pack demo-pack v1: 0 blocks, 0 links, 0 bytes of content, ceiling public; left out: 2 above_ceiling"},
	}
	for _, c := range cases {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			parent := t.TempDir()
			_, _, err := runPackExport(t, &c.server, "--name", "demo-pack", "--scope", "main", "--out", filepath.Join(parent, "demo"))
			if ece := wantExit(t, err, 1); !strings.Contains(ece.Msg, c.want) {
				t.Errorf("message %q, want one with %q", ece.Msg, c.want)
			}
			if entries, _ := os.ReadDir(parent); len(entries) != 0 {
				t.Errorf("left behind: %v", entries)
			}
		})
	}
}

// What a flag gets wrong is said before the server is asked.
func TestPackExportCommandUsage(t *testing.T) {
	existing := t.TempDir()
	for name, args := range map[string][]string{
		"a name that is none":     {"--name", "Demo", "--scope", "main", "--out", "x"},
		"no scope":                {"--name", "demo", "--out", "x"},
		"no out":                  {"--name", "demo", "--scope", "main"},
		"version 0":               {"--name", "demo", "--scope", "main", "--out", "x", "--version", "0"},
		"a version too high":      {"--name", "demo", "--scope", "main", "--out", "x", "--version", "2147483648"},
		"a title of two lines":    {"--name", "demo", "--scope", "main", "--out", "x", "--title", "a\nb"},
		"a description with bidi": {"--name", "demo", "--scope", "main", "--out", "x", "--description", "a\u202eb"},
		"no license":              {"--name", "demo", "--scope", "main", "--out", "x", "--license", ""},
		"a blank license":         {"--name", "demo", "--scope", "main", "--out", "x", "--license", " \t"},
		"a blank title":           {"--name", "demo", "--scope", "main", "--out", "x", "--title", " "},
	} {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			s := &packExportServer{lines: packExportLines(false)}
			_, _, err := runPackExport(t, s, args...)
			wantExit(t, err, 1)
			if s.asked != nil {
				t.Errorf("the server was asked: %v", s.asked)
			}
		})
	}
	// A directory that exists is refused before a block is written, and stays.
	s := &packExportServer{lines: packExportLines(false)}
	_, _, err := runPackExport(t, s, "--name", "demo", "--scope", "main", "--out", existing)
	if ece := wantExit(t, err, 1); !strings.Contains(ece.Msg, "already exists") {
		t.Errorf("message %q", ece.Msg)
	}
	if !packfmt.ValidName("demo") {
		t.Fatal("fixture name")
	}
}

// TestPackExportCommandInterrupted: an export that ends while its answer
// runs (an interrupt ends the command's context) leaves nothing behind, not
// the directory and not the tree it was writing beside it.
func TestPackExportCommandInterrupted(t *testing.T) {
	written := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", packexport.ContentType)
		for _, line := range packExportLines(false)[:2] { // the head and one block, no end
			_ = packexport.Encode(w, line)
		}
		w.(http.Flusher).Flush()
		close(written)
		<-r.Context().Done()
	}))
	defer srv.Close()
	parent := t.TempDir()
	out := filepath.Join(parent, "pack")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := packExportCmd(func() (*Client, error) { return NewClient(Config{BaseURL: srv.URL, Key: "fixture-key"}), nil })
	cmd.SilenceErrors = true
	var sink bytes.Buffer
	cmd.SetOut(&sink)
	cmd.SetErr(&sink)
	cmd.SetArgs([]string{"--name", "runbooks", "--scope", "main", "--out", out})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	<-written
	// The block is on its way; give the receiver a moment to write it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if entries, _ := os.ReadDir(parent); len(entries) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("an interrupted export ended without an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not end with its context")
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}

// cancelOnWrite ends a context at the first write: the refusal of an answer
// is written to it while the answer is read.
type cancelOnWrite struct{ cancel context.CancelFunc }

func (c cancelOnWrite) Write(p []byte) (int, error) {
	c.cancel()
	return len(p), nil
}

// TestPackExportReceiveEndsWithItsContext: a context that ends while the
// answer is read, which the reader of a whole answer does not notice, still
// leaves no pack: the receiver is given the context's error to ask.
func TestPackExportReceiveEndsWithItsContext(t *testing.T) {
	var answer bytes.Buffer
	for _, line := range packExportLines(true) {
		if err := packexport.Encode(&answer, line); err != nil {
			t.Fatal(err)
		}
	}
	parent := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := packExportFlags{name: "demo", out: filepath.Join(parent, "pack"), version: 1, title: "demo", license: "MIT"}
	res, err := packExportReceive(ctx, &answer, f, io.Discard, cancelOnWrite{cancel})
	if !errors.Is(err, context.Canceled) || res.Written {
		t.Fatalf("err %v, written %v: want the context's end and no pack", err, res.Written)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}
