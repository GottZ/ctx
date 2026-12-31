package packexport

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/packfmt"
)

const (
	idA = "0193a000-0000-7000-8000-00000000000a"
	idB = "0193a000-0000-7000-8000-00000000000b"
)

var testHead = Head{PackID: "5f0c1f0e-1111-5222-8333-444444444444", Source: "6a0c1f0e-1111-5222-8333-555555555555",
	Ceiling: "internal", CtxVersion: "v5.104.0", GeneratedAt: "2026-12-11T16:00:00Z", Scope: "main"}

func answer(t *testing.T, lines ...Line) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	for _, line := range lines {
		if err := Encode(&b, line); err != nil {
			t.Fatal(err)
		}
	}
	return &b
}

func block(id, title, content string) Line {
	return Line{Kind: KindBlock, Block: &Block{ID: id, Category: "c", Title: title, Sensitivity: "internal",
		CreatedAt: "2026-12-11T16:00:00Z", Metadata: []byte(`{"a":1}`), Content: content, Bytes: len(content)}}
}

func whole(t *testing.T) *bytes.Buffer {
	return answer(t,
		Line{Kind: KindHead, Head: &testHead},
		block(idA, "one <&> \u2028", "text one\n"),
		Line{Kind: KindRefused, Refused: &Refusal{ID: "x", Title: "leaky", Code: CodeDetectorHit, Detail: "aws-key"}},
		block(idB, "two", "text two"),
		Line{Kind: KindLink, Link: &packfmt.Link{Kind: packfmt.KindDream, Source: idA, Target: idB, Relationship: "topical"}},
		Line{Kind: KindEnd, End: &End{Blocks: 2, Links: 1, LeftOut: map[string]int{CodeDetectorHit: 1, CodeAboveCeiling: 4}}},
	)
}

func pack(t *testing.T) Pack {
	return Pack{Out: filepath.Join(t.TempDir(), "pack"), Name: "runbooks", Version: 2, Title: "Runbooks", License: "MIT"}
}

func TestReceiveWritesThePack(t *testing.T) {
	p := pack(t)
	var seen, refused []string
	p.OnBlock = func(b Block) { seen = append(seen, b.Title) }
	p.OnRefused = func(r Refusal) { refused = append(refused, r.Code) }
	res, err := Receive(whole(t), p)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Written || !res.Report.OK() || res.Report.Blocks != 2 || res.Report.Links != 1 || res.Report.Name != "runbooks" || res.Report.Version != 2 {
		t.Errorf("result %+v", res)
	}
	if res.Refused != 1 || res.Bytes != int64(len("text one\n")+len("text two")) || res.Head != testHead || res.End.LeftOut[CodeAboveCeiling] != 4 {
		t.Errorf("result %+v", res)
	}
	if len(seen) != 2 || len(refused) != 1 || refused[0] != CodeDetectorHit {
		t.Errorf("seen %v, refused %v", seen, refused)
	}
	root, err := os.OpenRoot(p.Out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	rep, err := packfmt.Verify(root.FS(), packfmt.Limits{})
	if err != nil || !rep.OK() {
		t.Fatalf("verify: %v %+v", err, rep)
	}
	data, err := os.ReadFile(filepath.Join(p.Out, "blocks", idA+".md"))
	if err != nil {
		t.Fatal(err)
	}
	fm, content, err := packfmt.ParseFrontmatter(data)
	if err != nil || fm.Title != "one <&> \u2028" || string(content) != "text one\n" || string(fm.Metadata) != `{"a":1}` {
		t.Errorf("block %+v %q (%v)", fm, content, err)
	}
	manifest, _ := os.ReadFile(filepath.Join(p.Out, "pack.json"))
	for _, want := range []string{testHead.PackID, testHead.Source, `"ceiling": "internal"`, `"ctx_version": "v5.104.0"`, `"generated_by": "ctx"`, `"license": "MIT"`} {
		if !bytes.Contains(manifest, []byte(want)) {
			t.Errorf("pack.json lacks %s: %s", want, manifest)
		}
	}
}

func TestReceiveDryRunWritesNothing(t *testing.T) {
	parent := t.TempDir()
	res, err := Receive(whole(t), Pack{DryRun: true, Out: filepath.Join(parent, "pack")})
	if err != nil || res.Written || res.End.Blocks != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Errorf("a dry run wrote %v", entries)
	}
}

// An answer that is not whole is no pack, and nothing of it stays.
func TestReceiveRefusesAnAnswerThatIsNotWhole(t *testing.T) {
	head, end := Line{Kind: KindHead, Head: &testHead}, func(blocks, links int) Line {
		return Line{Kind: KindEnd, End: &End{Blocks: blocks, Links: links}}
	}
	cut := whole(t).String()
	cut = cut[:strings.LastIndex(strings.TrimSuffix(cut, "\n"), "\n")+1]
	cases := map[string]struct {
		in   *bytes.Buffer
		want string
	}{
		"no end line":            {bytes.NewBufferString(cut), "before its end line"},
		"cut inside a line":      {bytes.NewBufferString(cut[:len(cut)-20]), "not a line of an export"},
		"an error line":          {answer(t, head, block(idA, "one", "x"), Line{Kind: KindError, Error: "gone"}), "the server ended the export: gone"},
		"fewer blocks than said": {answer(t, head, block(idA, "one", "x"), end(2, 0)), "counts 2 and 0"},
		"more links than said":   {answer(t, head, block(idA, "one", "x"), Line{Kind: KindLink, Link: &packfmt.Link{Kind: packfmt.KindDream, Source: idA, Target: idB, Relationship: "topical"}}, end(1, 0)), "counts 1 and 0"},
		"a line after the end":   {answer(t, head, block(idA, "one", "x"), end(1, 0), block(idB, "two", "x")), "after its end line"},
		"no head":                {answer(t, block(idA, "one", "x"), end(1, 0)), "before its head line"},
		"a kind of a later day":  {answer(t, head, Line{Kind: "blob"}, end(0, 0)), "does not read"},
		"a block twice":          {answer(t, head, block(idA, "one", "x"), block(idA, "one", "x"), end(2, 0)), "twice"},
		"an empty answer":        {&bytes.Buffer{}, "before its end line"},
		"a pack the verifier refuses": {answer(t, head,
			Line{Kind: KindBlock, Block: &Block{ID: idA, Category: "c", Title: "t", Sensitivity: "credentials", Content: "x", Bytes: 1}}, end(1, 0)), "finding"},
	}
	for name, c := range cases {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			parent := t.TempDir()
			res, err := Receive(c.in, Pack{Out: filepath.Join(parent, "pack"), Name: "runbooks", Version: 1, Title: "t", License: "l"})
			if err == nil || !strings.Contains(err.Error(), c.want) || res.Written {
				t.Fatalf("err %v (written %v), want one with %q", err, res.Written, c.want)
			}
			if entries, _ := os.ReadDir(parent); len(entries) != 0 {
				t.Errorf("left behind: %v", entries)
			}
		})
	}
}

func TestReceiveWithoutABlock(t *testing.T) {
	parent := t.TempDir()
	in := answer(t, Line{Kind: KindHead, Head: &testHead}, Line{Kind: KindEnd, End: &End{LeftOut: map[string]int{CodeAboveCeiling: 3}}})
	res, err := Receive(in, Pack{Out: filepath.Join(parent, "pack"), Name: "runbooks", Version: 1, Title: "t", License: "l"})
	if !errors.Is(err, ErrNoBlocks) || res.End.LeftOut[CodeAboveCeiling] != 3 || res.Head != testHead {
		t.Fatalf("%+v %v", res, err)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}

func TestReceiveRefusesAnExistingTarget(t *testing.T) {
	out := t.TempDir()
	if _, err := Receive(whole(t), Pack{Out: out, Name: "runbooks", Version: 1, Title: "t", License: "l"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err %v", err)
	}
}

// TestReceiveStoppedBeforeItsPlace: a receiver told to stop after the answer
// ended, while the pack is verified, leaves neither the pack nor its tree. The
// verifier asks before each file, so a stop does not wait for it to finish.
func TestReceiveStoppedBeforeItsPlace(t *testing.T) {
	stop := errors.New("interrupted")
	for name, from := range map[string]int{"at once": 1, "at the second file": 2} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			asked := 0
			_, err := Receive(whole(t), Pack{Out: filepath.Join(parent, "pack"), Name: "runbooks", Version: 1, Title: "t", License: "l",
				Alive: func() error {
					if asked++; asked < from {
						return nil
					}
					return stop
				}})
			if !errors.Is(err, stop) {
				t.Fatalf("err %v after %d questions, want the stop", err, asked)
			}
			// Asked at the file where it stops and once after the verifier,
			// and at no file between.
			if asked != from+1 {
				t.Errorf("asked %d times for a stop at question %d: the verifier went on", asked, from)
			}
			if entries, _ := os.ReadDir(parent); len(entries) != 0 {
				t.Errorf("left behind: %v", entries)
			}
		})
	}
}
