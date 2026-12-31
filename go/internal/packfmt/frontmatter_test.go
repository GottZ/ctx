package packfmt

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/derived"
)

func TestParseFrontmatter(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantID  string
		wantErr bool
	}{
		{"plain", "---\nid: a\ncategory: c\ntitle: T\n---\ncontent\n", "a", false},
		{"empty content", "---\nid: a\ncategory: c\ntitle: T\n---\n", "a", false},
		{"quoted where it has to be", "---\nid: a\ncategory: \" c\"\ntitle: \"\"\n---\nx\n", "a", false},
		{"quoted id", "---\nid: \"a\"\ncategory: c\ntitle: T\n---\nx\n", "", true},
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

// A value or a tag that begins with a double quote is one string literal from
// its first byte to its last, or it is refused.
func TestParseFrontmatterQuoteOpensALiteral(t *testing.T) {
	for _, line := range []string{
		`title: "abc`, `title: "Hello" world`, `title: "`, `title: "a"b"`,
		`tags: ["Hello" world]`, `tags: ["abc]`, `tags: [a, "b" c]`,
	} {
		in := "---\nid: a\ncategory: c\n" + line + "\n---\nx\n"
		if fm, _, err := ParseFrontmatter([]byte(in)); err == nil {
			t.Errorf("%q should be refused, got %+v", line, fm)
		}
	}
	for _, line := range []string{`title: a "quoted" word`, `title: "\"b\" c"`, `tags: ["c, d", e]`} {
		in := "---\nid: a\ncategory: c\n" + line + "\n---\nx\n"
		if _, _, err := ParseFrontmatter([]byte(in)); err != nil {
			t.Errorf("%q should parse, got %v", line, err)
		}
	}
}

// storeTexts are texts a store holds as a category, a title or a tag, each with
// its one spelling as a title and as a tag of a block header.
var storeTexts = []struct{ name, text, title, tag string }{
	{"plain", "Proxmox-Host neu starten", `Proxmox-Host neu starten`, `Proxmox-Host neu starten`},
	{"empty", "", `""`, `""`},
	{"blank", " ", `" "`, `" "`},
	{"space_at_the_end", "a ", `"a "`, `"a "`},
	{"line_break", "a\nb", `"a\nb"`, `"a\nb"`},
	{"tab", "a\tb", `"a\tb"`, `"a\tb"`},
	{"tab_alone", "\t", `"\t"`, `"\t"`},
	{"crlf", "a\r\nb", `"a\u000d\nb"`, `"a\u000d\nb"`},
	{"escape_sequence", "\x1b[2J", `"\u001b[2J"`, `"\u001b[2J"`},
	{"del", "a\x7f", `"a\u007f"`, `"a\u007f"`},
	{"next_line", "a\u0085", `"a\u0085"`, `"a\u0085"`},
	{"bidi", "a\u202eb\u2069", `"a\u202eb\u2069"`, `"a\u202eb\u2069"`},
	{"two_lines_that_close_a_header", "a\n---\nb", `"a\n---\nb"`, `"a\n---\nb"`},
	{"quote_inside", `say "hi"`, `say "hi"`, `"say \"hi\""`},
	{"quote_first", `"hi" he said`, `"\"hi\" he said"`, `"\"hi\" he said"`},
	{"backslash", `C:\new`, `C:\new`, `"C:\\new"`},
	{"backslash_and_line_break", "C:\\new\n", `"C:\\new\n"`, `"C:\\new\n"`},
	{"comma", "a, b", `a, b`, `"a, b"`},
	{"brackets", "[a]", `[a]`, `[a]`},
	{"colon", "a: b", `a: b`, `a: b`},
	{"anchor", "&a", `"&a"`, `"&a"`},
	{"alias", "*a", `"*a"`, `"*a"`},
	{"type_tag", "!!str", `"!!str"`, `"!!str"`},
	{"one_bang", "!a", `!a`, `!a`},
	{"beyond_ascii", "Größe 漢字 🧭 \u00a0\u2028\ufffd\ufeff", "Größe 漢字 🧭 \u00a0\u2028\ufffd\ufeff", "Größe 漢字 🧭 \u00a0\u2028\ufffd\ufeff"},
}

// Every text a store holds has one spelling in a header, reads back as itself
// and makes a consistent pack, as a category, a title and a tag.
func TestHeaderCarriesEveryTextOfAStore(t *testing.T) {
	for _, c := range storeTexts {
		t.Run(c.name, func(t *testing.T) {
			if title, tag := headerText(c.text, false), headerText(c.text, true); title != c.title || tag != c.tag {
				t.Fatalf("spelled %s and as a tag %s, want %s and %s", title, tag, c.title, c.tag)
			}
			file := block(idA, c.title, c.title, "tags: ["+c.tag+", x, "+c.tag+"]\n", "x\n")
			wantOnly(t, verifyDir(t, oneBlock(file).write(t)))
			fm, _, err := ParseFrontmatter([]byte(file))
			if err != nil {
				t.Fatal(err)
			}
			if fm.Category != c.text || fm.Title != c.text || !slices.Equal(fm.Tags, []string{c.text, "x", c.text}) {
				t.Fatalf("category %q, title %q, tags %q, want %q", fm.Category, fm.Title, fm.Tags, c.text)
			}
		})
	}
}

// Every character there is but NUL comes back from its spelling, the spelling
// shows none that a header refuses, and a quoted one is a JSON string too.
func TestHeaderTextOfEveryCharacter(t *testing.T) {
	for first := rune(1); first <= utf8.MaxRune; first += 256 {
		var b strings.Builder
		for r := first; r < first+256 && r <= utf8.MaxRune; r++ {
			if utf8.ValidRune(r) {
				b.WriteRune(r)
			}
		}
		text := b.String()
		for _, inList := range []bool{false, true} {
			spelled := headerText(text, inList)
			if r, bad := firstHeaderControl(spelled); bad {
				t.Fatalf("from U+%04X: U+%04X stands raw in the spelling", first, r)
			}
			if got, err := scalar(spelled, inList); err != nil || got != text {
				t.Fatalf("from U+%04X: %q (%v), want %q", first, got, err, text)
			}
			if strings.HasPrefix(spelled, `"`) {
				var got string
				if err := json.Unmarshal([]byte(spelled), &got); err != nil || got != text {
					t.Fatalf("from U+%04X: as JSON %q (%v)", first, got, err)
				}
			}
		}
	}
}

// A second spelling of a text is refused, and so is a key that says nothing:
// two packs of one block would have different bytes.
func TestHeaderRefusesASecondSpelling(t *testing.T) {
	refused := map[string]string{
		"quoted_without_need":     `title: "Hello"`,
		"letter_as_an_escape":     `title: "\u0041\n"`,
		"line_break_in_hex":       `title: "a\x0ab"`,
		"line_break_in_four":      `title: "a\u000ab"`,
		"line_break_in_octal":     `title: "a\012b"`,
		"carriage_return":         `title: "a\rb"`,
		"bell":                    `title: "a\ab"`,
		"escape_in_hex":           `title: "\x1b[2J"`,
		"bidi_in_upper_case":      `title: "a\u202Eb"`,
		"bidi_in_eight_digits":    `title: "a\U0000202eb"`,
		"umlaut_as_an_escape":     `title: "\u00e4\n"`,
		"category_without_need":   `category: "c"`,
		"tag_without_need":        `tags: ["a"]`,
		"second_tag_without_need": `tags: ["a, b", "c"]`,
		"tag_in_hex":              `tags: ["\x0a"]`,
		"tag_with_a_raw_quote":    `tags: [say "hi"]`,
		"tag_with_a_raw_slash":    `tags: [a\b]`,
		"title_nul":               `title: "\u0000"`,
		"title_nul_in_hex":        `title: "a\x00"`,
		"category_nul":            `category: "\u0000"`,
		"tag_nul":                 `tags: ["\u0000"]`,
		"title_without_a_value":   `title:`,
		"tags_without_a_value":    `tags:`,
		"empty_list":              `tags: []`,
		"blank_list":              `tags: [ ]`,
		"one_bracket":             `tags: [`,
		"tag_missing_at_the_end":  `tags: [a, ]`,
		"type_without_a_value":    `type:`,
		"type_empty":              `type: ""`,
		"type_quoted":             `type: "knowledge"`,
		"type_line_break":         `type: "k\n"`,
		"level_quoted":            `sensitivity: "public"`,
		"time_quoted":             `created_at: "2026-01-02T03:04:05Z"`,
		"parent_quoted":           `parent: "` + idB + `"`,
	}
	for name, line := range refused {
		t.Run(name, func(t *testing.T) {
			header := map[string]string{"id": "id: " + idA, "category": "category: c", "title": "title: T"}
			key, _, _ := strings.Cut(line, ":")
			header[key] = line
			file := "---\n"
			for _, l := range header {
				file += l + "\n"
			}
			wantOnly(t, verifyDir(t, oneBlock(file+"---\nx\n").write(t)), "frontmatter_invalid")
		})
	}
}

// A header value of any length that is wrong is named by its beginning.
func TestHeaderFindingsAreShort(t *testing.T) {
	long := strings.Repeat("x", 1<<20)
	for _, line := range []string{
		`title: "` + long, `title: "` + long + `"`, `title: "` + long + `\xff"`, `title: "` + long + `\x00"`, "title: &" + long,
		long, "X" + long + ": a", long + ": a", "tags: " + long, "tags: [" + long + ",,a]", `tags: [` + long + `"]`, `tags: ["` + long + `"]`,
		"type: " + long, "sensitivity: " + long, "parent: " + long, "created_at: " + long, "updated_at: " + long,
		`metadata: {"` + long + `":1,"` + long + `":2}`, `metadata: {"guard_` + long + `":1}`, `metadata: {"a":1e` + strings.Repeat("9", 1<<20) + `}`,
	} {
		extra, title := line+"\n", "T"
		if rest, isTitle := strings.CutPrefix(line, "title: "); isTitle {
			extra, title = "", rest
		}
		rep := verifyDir(t, oneBlock(block(idA, "c", title, extra, "x\n")).write(t))
		if len(rep.Findings) != 1 || len(rep.Findings[0].Detail) > 600 {
			t.Errorf("%.30s…: %d findings, the first of %d bytes: %.200v", line, len(rep.Findings), len(fmt.Sprint(rep.Findings)), rep.Findings)
		}
	}
	id := oneBlock("---\nid: " + long + "\ncategory: c\ntitle: T\n---\nx\n")
	if rep := verifyDir(t, id.write(t)); len(rep.Findings) != 1 || len(rep.Findings[0].Detail) > 600 {
		t.Errorf("a long id: %.200v", rep.Findings)
	}
}

func TestLocalMetadataKey(t *testing.T) {
	for _, key := range []string{"guard_status", "guard_checked_at", "guard_", "guard_anything_new", "is_meta", "sensitivity_audit", "sensitivity_detector", "provenance"} {
		if !LocalMetadataKey(key) {
			t.Errorf("%q stays on its instance", key)
		}
	}
	for _, key := range []string{"source", "file", "part", "project_id", "document_date", "extraction_limits", "source_separation", "guard", "Guard_status", "is_metadata"} {
		if LocalMetadataKey(key) {
			t.Errorf("%q travels", key)
		}
	}
}

// Every key the store's writers reserve for the server stays on its instance.
func TestLocalMetadataKeyCoversTheReservedKeys(t *testing.T) {
	for _, key := range append([]string{derived.MetadataKey}, derived.ReservedMetadataKeys...) {
		if !LocalMetadataKey(key) {
			t.Errorf("%q is reserved for the server and would travel in a pack", key)
		}
	}
}

// The vectors are answers of PostgreSQL 18 to select '{"a":<n>}'::jsonb.
func TestNumericFits(t *testing.T) {
	fits := []string{
		"0", "-1", "12.5e+00000003", "1e131071", "9e131071", "1.5e131071", "123e131069",
		"0.1e131072", "0.001e131074", "1e-16383", "1.0e-16382", "0e-16383", "0e999999", "0.00e999999",
		"1" + strings.Repeat("0", 131071), "0." + strings.Repeat("0", 16382) + "1",
	}
	for _, n := range fits {
		if !numericFits(n) {
			t.Errorf("%.30s fits", n)
		}
	}
	refused := []string{
		"1e131072", "1e131073", "1e999999", "123e131070", "0.1e131073", "0.001e131075",
		"1e-16384", "1.0e-16383", "10e-16384", "0e-16384", "0.0e-16383", "-0.0E-99999",
		"1E+00000000000000000001000000",
		"1" + strings.Repeat("0", 131072), "0." + strings.Repeat("0", 16383) + "1",
	}
	for _, n := range refused {
		if numericFits(n) {
			t.Errorf("%.30s is refused", n)
		}
	}
}
