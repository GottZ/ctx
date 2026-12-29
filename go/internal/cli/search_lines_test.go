package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/GottZ/ctx/internal/store"
)

// Issue #408: `ctx search … --lines` prints one hit per line — id, category,
// title, tab-separated — after the precedent of `ctx guard list --ids-only`.

func TestSearchLinesPrintsOneHitPerLine(t *testing.T) {
	var answer string
	srv := newRecordedServer(t, func(map[string]any) string { return answer })

	answer = `{"success":true,"count":3,"compact":true,"results":[` +
		`{"id":"0197aaaa-0000-7000-8000-000000000001","category":"learnings","title":"Prompt shape","scope":"private"},` +
		`{"id":"0197aaaa-0000-7000-8000-000000000002","category":"learnings","title":"Tab\there and\na line","scope":"private"},` +
		`{"id":"0197aaaa-0000-7000-8000-000000000003","category":"odd\tcat","title":"Third","scope":"private"}],"next_after":null}`
	stdout, stderr, err := runCLI(t, nil, "search", "learnings", "query:prompt", "--lines")
	if err != nil {
		t.Fatalf("search --lines: %v (stderr %q)", err, stderr)
	}
	want := "0197aaaa-0000-7000-8000-000000000001\tlearnings\tPrompt shape\n" +
		"0197aaaa-0000-7000-8000-000000000002\tlearnings\tTab here and a line\n" +
		"0197aaaa-0000-7000-8000-000000000003\todd cat\tThird\n"
	if stdout != want {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}

	// --lines changes the printing, not the request.
	reqs := srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	var wantBody any
	_ = jsonUnmarshalString(`{"limit":10,"compact":true,"category":"learnings","query":"prompt"}`, &wantBody)
	if g, w := canonicalJSON(t, reqs[0]), canonicalJSON(t, wantBody); g != w {
		t.Fatalf("body = %s, want %s", g, w)
	}

	// No hit, no line.
	answer = `{"success":true,"count":0,"compact":true,"results":[],"next_after":null}`
	stdout, _, err = runCLI(t, nil, "search", "query:nothing", "--lines")
	if err != nil {
		t.Fatalf("search --lines (empty): %v", err)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want nothing for no hits", stdout)
	}

	// No hit in a search that left types out (#342): stdout stays empty for the
	// script, stderr names the types; next to a hit as well.
	leftOut := `"filters":{"types_left_out":["checkpoint","system-meta"]}`
	answer = `{"success":true,"count":0,"compact":true,` + leftOut + `,"results":[],"next_after":null}`
	stdout, stderr, err = runCLI(t, nil, "search", "query:nothing", "--lines")
	if err != nil || stdout != "" || stderr != "no hit; not searched: the types checkpoint, system-meta (name one with types:<a,b>)\n" {
		t.Fatalf("stdout %q, stderr %q, %v; want the types left out on stderr", stdout, stderr, err)
	}
	answer = `{"success":true,"count":1,"compact":true,` + leftOut + `,"results":[{"id":"0197aaaa-0000-7000-8000-000000000001","category":"c","title":"T"}],"next_after":null}`
	if stdout, stderr, err = runCLI(t, nil, "search", "query:prompt", "--lines"); err != nil || stdout != "0197aaaa-0000-7000-8000-000000000001\tc\tT\n" || stderr != "not searched: the types checkpoint, system-meta (name one with types:<a,b>)\n" {
		t.Fatalf("stdout %q, stderr %q, %v; want the hit alone on stdout and the types left out on stderr", stdout, stderr, err)
	}
}

// A terminal is read by a person: one stream there hides nothing. The null
// device stands in for it, a character device like a terminal.
func TestStderrIsStdoutOnATerminal(t *testing.T) {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = null.Close() }()
	oldOut, oldErr := os.Stdout, os.Stderr
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	os.Stdout, os.Stderr = null, null
	if shared, pipe := stderrIsStdout(); shared || pipe {
		t.Errorf("one character device: shared %t, pipe %t, want neither", shared, pipe)
	}
}

// runCLIOnOneStream runs argv with stdout and stderr on one file, as `2>&1`
// leaves them.
func runCLIOnOneStream(t *testing.T, f *os.File, args ...string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	root := &cobra.Command{Use: "ctx", SilenceUsage: true, SilenceErrors: true}
	RegisterCommands(root)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
}

// What a search left out (#342) never reaches a reader that parses the answer:
// stdout keeps the server's JSON and the lines, and where stdout and stderr are
// one stream (`2>&1`) the note stays away, except from the lines in a file: an
// agent's shell hands the model both as one, and the lines say it nowhere else.
func TestSearchTypesLeftOutKeepsTheAnswerReadable(t *testing.T) {
	const (
		leftOut = `"filters":{"types_left_out":["checkpoint","system-meta"]}`
		hit     = `{"id":"0197aaaa-0000-7000-8000-000000000001","category":"c","title":"T"}`
		line    = "0197aaaa-0000-7000-8000-000000000001\tc\tT\n"
		note    = "not searched: the types checkpoint, system-meta (name one with types:<a,b>)\n"
	)
	answer := func(filters, rows string) string {
		return `{"success":true,"compact":true,` + filters + `,"results":[` + rows + `]}`
	}
	indented := func(answer string) string {
		var buf bytes.Buffer
		if err := json.Indent(&buf, []byte(answer), "", "  "); err != nil {
			t.Fatalf("indent: %v", err)
		}
		return buf.String() + "\n"
	}
	var served string
	newRecordedServer(t, func(map[string]any) string { return served })

	t.Run("json_stdout_is_the_answer_and_stderr_the_note", func(t *testing.T) {
		for rows, want := range map[string]string{hit: note, "": "no hit; " + note} {
			served = answer(leftOut, rows)
			stdout, stderr, err := runCLI(t, nil, "search", "query:prompt")
			if err != nil || stdout != indented(served) || stderr != want {
				t.Errorf("rows %q: %v, stdout %q, stderr %q; want the server's JSON and %q", rows, err, stdout, stderr, want)
			}
		}
	})
	t.Run("nothing_left_out_says_nothing", func(t *testing.T) {
		for _, args := range [][]string{{"search", "query:prompt"}, {"search", "query:prompt", "--lines"}} {
			served = answer(`"filters":{"types_left_out":null}`, hit)
			if _, stderr, err := runCLI(t, nil, args...); err != nil || stderr != "" {
				t.Errorf("%v: %v, stderr %q, want none", args, err, stderr)
			}
		}
	})
	t.Run("one_stream", func(t *testing.T) {
		for _, tc := range []struct {
			name, rows, pipe, file string
			args                   []string
		}{
			{"json", hit, indented(answer(leftOut, hit)), indented(answer(leftOut, hit)), nil},
			{"json, no hit", "", indented(answer(leftOut, "")), indented(answer(leftOut, "")), nil},
			{"lines", hit, line, line + note, []string{"--lines"}},
			{"lines, no hit", "", "no hit; " + note, "no hit; " + note, []string{"--lines"}}, // since v5.103.85
		} {
			served = answer(leftOut, tc.rows)
			args := append([]string{"search", "query:prompt"}, tc.args...)

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe: %v", err)
			}
			runCLIOnOneStream(t, w, args...) // the answer fits the pipe's buffer
			_ = w.Close()
			got, err := io.ReadAll(r)
			_ = r.Close()
			if err != nil || string(got) != tc.pipe {
				t.Errorf("%s into a pipe: %v, %q, want %q", tc.name, err, got, tc.pipe)
			}

			f, err := os.Create(t.TempDir() + "/out")
			if err != nil {
				t.Fatalf("file: %v", err)
			}
			runCLIOnOneStream(t, f, args...)
			_ = f.Close()
			if got, err := os.ReadFile(f.Name()); err != nil || string(got) != tc.file {
				t.Errorf("%s into a file: %v, %q, want %q", tc.name, err, got, tc.file)
			}
		}
	})
}

// A hit whose type marks foreign text keeps that framing: stdout keeps its
// three cells, stderr names the hit by id with the same notes `get --field`
// writes.
func TestSearchLinesKeepsTheFramingOnStderr(t *testing.T) {
	newRecordedServer(t, func(map[string]any) string {
		return `{"success":true,"count":2,"compact":true,"results":[` +
			`{"id":"0197aaaa-0000-7000-8000-000000000001","category":"c","title":"agent text","untrusted":true},` +
			`{"id":"0197aaaa-0000-7000-8000-000000000002","category":"c","title":"retyped","untrusted_origin":"checkpoint"}],"next_after":null}`
	})
	stdout, stderr, err := runCLI(t, nil, "search", "c", "--lines")
	if err != nil {
		t.Fatalf("search --lines: %v", err)
	}
	if want := "0197aaaa-0000-7000-8000-000000000001\tc\tagent text\n0197aaaa-0000-7000-8000-000000000002\tc\tretyped\n"; stdout != want {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}
	for _, want := range []string{
		"0197aaaa-0000-7000-8000-000000000001 untrusted:true",
		"0197aaaa-0000-7000-8000-000000000002 " + store.UntrustedOriginNote("checkpoint"),
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want it to carry %q", stderr, want)
		}
	}
}

// A failed search with --lines prints nothing on stdout and exits with the
// server's reason; without --lines the JSON body stays (the envelope contract).
func TestSearchLinesFailurePrintsNothing(t *testing.T) {
	newRecordedServer(t, func(map[string]any) string { return `{"success":false,"error":"malformed cluster handle"}` })
	stdout, _, err := runCLI(t, nil, "search", "cluster:x", "--lines")
	if err == nil || err.Error() != "malformed cluster handle" {
		t.Fatalf("err = %v, want the server's reason", err)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want nothing", stdout)
	}
	stdout, _, err = runCLI(t, nil, "search", "cluster:x")
	if err == nil || !strings.Contains(stdout, `"success": false`) {
		t.Fatalf("without --lines: err = %v, stdout = %q, want exit 1 and the body", err, stdout)
	}
}
