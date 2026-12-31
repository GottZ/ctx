package packfmt

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	writeIDA = "0193a000-0000-7000-8000-00000000000a"
	writeIDB = "0193a000-0000-7000-8000-00000000000b"
	writeIDC = "0193a000-0000-7000-8000-00000000000c"
)

func writeManifest() Manifest {
	return Manifest{PackID: packID, Source: sourceID, Name: "written", Version: 3, Title: "Written", License: "MIT",
		Ceiling: "credentials", GeneratedBy: "ctx", CtxVersion: "v5.104.0", GeneratedAt: "2026-12-11T16:00:00Z"}
}

// A block the writer renders reads back as the block it was given, for every
// text a store holds in a category, a title and a tag.
func TestBlockFileReadsBack(t *testing.T) {
	for _, c := range storeTexts {
		t.Run(c.name, func(t *testing.T) {
			fm := Frontmatter{
				ID: writeIDA, Category: c.text, Title: c.text, Tags: []string{c.text, "x"}, Type: "knowledge",
				Sensitivity: "internal", CreatedAt: "2026-12-11T16:00:00.25Z", UpdatedAt: "2026-12-11T16:00:01Z",
				Parent: writeIDB, Metadata: json.RawMessage("{\"a\": \"\u007f\u202e\u0085x\", \"n\": 1.50}"),
			}
			content := []byte("---\nnot a header\n\ttext " + c.text)
			data := BlockFile(fm, content)
			got, gotContent, err := ParseFrontmatter(data)
			if err != nil {
				t.Fatalf("%q: %v", data, err)
			}
			if findings := validateFrontmatter(got, gotContent); len(findings) > 0 {
				t.Fatalf("%q: %v", data, findings)
			}
			if got.Category != fm.Category || got.Title != fm.Title || !slices.Equal(got.Tags, fm.Tags) || got.Parent != fm.Parent ||
				got.CreatedAt != fm.CreatedAt || got.UpdatedAt != fm.UpdatedAt || got.Type != fm.Type || got.Sensitivity != fm.Sensitivity ||
				!bytes.Equal(gotContent, content) {
				t.Fatalf("read back %+v %q, written %+v", got, gotContent, fm)
			}
			// The escapes name the characters the column held, and the number
			// keeps its text.
			if string(got.Metadata) != `{"a": "\u007f\u202e\u0085x", "n": 1.50}` {
				t.Errorf("metadata line %s", got.Metadata)
			}
			var back map[string]any
			if err := json.Unmarshal(got.Metadata, &back); err != nil || back["a"] != "\u007f\u202e\u0085x" {
				t.Errorf("metadata reads back as %v (%v)", back, err)
			}
		})
	}
	// The lines a block does not have are not written.
	bare := string(BlockFile(Frontmatter{ID: writeIDA}, nil))
	if bare != "---\nid: "+writeIDA+"\ncategory: \"\"\ntitle: \"\"\n---\n" {
		t.Errorf("a block with nothing but an id: %q", bare)
	}
}

func TestLinkLine(t *testing.T) {
	confidence, pinned, rationale, version, at := 0.7, true, "a <b> & c\u2028\u202e\u007f", 2, "2026-12-11T16:00:00Z"
	link := Link{Kind: KindDream, Source: writeIDA, Target: writeIDB, Relationship: "topical", Confidence: &confidence,
		Pinned: &pinned, Rationale: &rationale, DreamVersion: &version, Metadata: json.RawMessage(`{"k":"\u007f"}`), CreatedAt: &at}
	line, err := LinkLine(link)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(line, []byte("}\n")) || bytes.Count(line, []byte("\n")) != 1 {
		t.Fatalf("line %q", line)
	}
	got, detail := parseLink(bytes.TrimSuffix(line, []byte("\n")))
	if detail != "" {
		t.Fatalf("%q: %s", line, detail)
	}
	if *got.Rationale != rationale || *got.Confidence != 0.7 || !strings.Contains(string(line), `\u202e\u007f`) || !strings.Contains(string(line), "<b> &") {
		t.Errorf("line %q reads back as %+v", line, got)
	}
	if LinkFault(link) != "" {
		t.Errorf("a link the format has a line for: %s", LinkFault(link))
	}
	origin := "manual"
	for name, bad := range map[string]Link{
		"a class that is no name": {Kind: KindStructural, Relationship: "Not A Class"},
		"a dream name as a class": {Kind: KindStructural, Relationship: "topical"},
		"an origin on a dream":    {Kind: KindDream, Relationship: "topical", Origin: &origin},
		"a relationship unknown":  {Kind: KindDream, Relationship: "references"},
	} {
		if LinkFault(bad) == "" {
			t.Errorf("%s: no fault", name)
		}
	}
}

func TestTravellingMetadata(t *testing.T) {
	for _, c := range []struct{ name, raw, want string }{
		{"nothing local keeps its bytes", `{"b": 1.50,  "a": "x"}`, `{"b": 1.50,  "a": "x"}`},
		{"local keys go", `{"guard_verdict":"keep","n":1.50,"is_meta":true,"provenance":{},"sensitivity_audit":1,"sensitivity_detector":2,"t":"<&>"}`, `{"n":1.50,"t":"<&>"}`},
		{"a nested local name stays", `{"a":{"is_meta":true},"guard_x":1}`, `{"a":{"is_meta":true}}`},
		{"only local keys", `{"is_meta":true}`, `{}`},
	} {
		got, err := TravellingMetadata([]byte(c.raw))
		if err != nil || string(got) != c.want {
			t.Errorf("%s: %s (%v), want %s", c.name, got, err, c.want)
		}
		if detail := metadataFault(got); detail != "" {
			t.Errorf("%s: the verifier refuses %s: %s", c.name, got, detail)
		}
	}
	for _, raw := range []string{`[1]`, `null`, `"x"`, `{`} {
		if _, err := TravellingMetadata([]byte(raw)); err == nil {
			t.Errorf("%s: no error", raw)
		}
	}
}

func TestStampAndNames(t *testing.T) {
	at := time.Date(2026, 12, 11, 17, 0, 0, 250_000_000, time.FixedZone("x", 3600))
	if got, ok := Stamp(at); !ok || got != "2026-12-11T16:00:00.25Z" || !isStamp(got) {
		t.Errorf("stamp %q %v", got, ok)
	}
	if got, ok := Stamp(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); !ok || got != "2026-01-01T00:00:00Z" {
		t.Errorf("stamp %q %v", got, ok)
	}
	for _, year := range []int{0, 10000, -5} {
		if got, ok := Stamp(time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)); ok {
			t.Errorf("year %d has the spelling %q", year, got)
		}
	}
	if !ValidName("infra-runbooks") || ValidName("Infra") || ValidName("-a") || ValidName(strings.Repeat("a", MaxNameLen+1)) {
		t.Error("ValidName")
	}
	if !OneLine("Runbooks für alle") || OneLine("a\nb") || OneLine("a\u202eb") || OneLine("a\u2028b") {
		t.Error("OneLine")
	}
}

// The writer leaves a directory the verifier calls consistent, at the target
// and nowhere else, and nothing at all when it is not finished.
func TestWriter(t *testing.T) {
	parent := t.TempDir()
	out := filepath.Join(parent, "pack")
	w, err := NewWriter(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{writeIDB, writeIDA} {
		if err := w.AddBlock(Frontmatter{ID: id, Category: "c", Title: "t " + id, Sensitivity: "credentials"}, []byte("text\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.AddBlock(Frontmatter{ID: writeIDA, Category: "c", Title: "again"}, nil); err == nil {
		t.Error("a second block of one id was taken")
	}
	if err := w.AddBlock(Frontmatter{ID: "../x", Category: "c", Title: "t"}, nil); err == nil {
		t.Error("an id that is no UUID was taken")
	}
	origin := "manual"
	for _, l := range []Link{
		{Kind: KindDream, Source: writeIDA, Target: writeIDB, Relationship: "topical"},
		{Kind: KindStructural, Source: writeIDB, Target: writeIDC, Relationship: "references", Origin: &origin},
	} {
		if err := w.AddLink(l); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("the target exists before Finish: %v", err)
	}
	rep, err := w.Finish(writeManifest())
	if err != nil {
		t.Fatalf("finish: %v (%v)", err, rep.Findings)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if rep.Blocks != 2 || rep.Links != 2 || rep.Name != "written" || rep.Version != 3 {
		t.Errorf("report %+v", rep)
	}
	wantOnly(t, verifyDir(t, out))
	// The order of the blocks is the order they were added in.
	raw, err := os.ReadFile(filepath.Join(out, "pack.json"))
	if err != nil {
		t.Fatal(err)
	}
	if b, a := bytes.Index(raw, []byte(writeIDB)), bytes.Index(raw, []byte(writeIDA)); b < 0 || a < b || !bytes.HasPrefix(raw, []byte("{\n  \"format\"")) {
		t.Errorf("pack.json: %s", raw)
	}
	entries, _ := os.ReadDir(parent)
	if len(entries) != 1 {
		t.Errorf("beside the pack: %v", entries)
	}
	// No mode is wider than 0644 and 0755; how much narrower is the umask's
	// (TestWriterKeepsTheUmask).
	for _, name := range []string{"pack.json", "links.jsonl", "blocks/" + writeIDA + ".md"} {
		if info, err := os.Stat(filepath.Join(out, name)); err != nil || info.Mode().Perm()&^0o644 != 0 {
			t.Errorf("%s: %v %v", name, info, err)
		}
	}
	for _, name := range []string{"", "blocks"} {
		if info, err := os.Stat(filepath.Join(out, name)); err != nil || info.Mode().Perm()&^0o755 != 0 {
			t.Errorf("the directory %q: %v %v", name, info, err)
		}
	}

	if _, err := NewWriter(out); err == nil {
		t.Error("a writer over an existing directory")
	}
	if _, err := NewWriter(filepath.Join(parent, "missing", "pack")); err == nil {
		t.Error("a writer below a parent that does not exist")
	}
}

func TestWriterLeavesNothingUnfinished(t *testing.T) {
	for name, finish := range map[string]func(*Writer) error{
		"closed without a finish": func(*Writer) error { return nil },
		"a manifest the verifier refuses": func(w *Writer) error {
			man := writeManifest()
			man.Title = "two\nlines"
			_, err := w.Finish(man)
			if err == nil {
				t.Error("finished with a title of two lines")
			}
			return nil
		},
		"a block above the ceiling": func(w *Writer) error {
			man := writeManifest()
			man.Ceiling = "public"
			if _, err := w.Finish(man); err == nil || !strings.Contains(err.Error(), "finding") {
				t.Errorf("finish: %v", err)
			}
			return nil
		},
	} {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			parent := t.TempDir()
			w, err := NewWriter(filepath.Join(parent, "pack"))
			if err != nil {
				t.Fatal(err)
			}
			if err := w.AddBlock(Frontmatter{ID: writeIDA, Category: "c", Title: "t", Sensitivity: "internal"}, []byte("x")); err != nil {
				t.Fatal(err)
			}
			if err := w.AddLink(Link{Kind: KindDream, Source: writeIDA, Target: writeIDB, Relationship: "topical"}); err != nil {
				t.Fatal(err)
			}
			if err := finish(w); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if entries, _ := os.ReadDir(parent); len(entries) != 0 {
				t.Errorf("left behind: %v", entries)
			}
		})
	}
	// A pack has a block.
	w, err := NewWriter(filepath.Join(t.TempDir(), "pack"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(writeManifest()); err == nil {
		t.Error("finished without a block")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}
