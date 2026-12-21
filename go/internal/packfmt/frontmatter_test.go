package packfmt

import (
	"strings"
	"testing"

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
	for _, line := range []string{`title: a "quoted" word`, `title: "a \"b\" c"`, `tags: ["c, d", e]`} {
		in := "---\nid: a\ncategory: c\n" + line + "\n---\nx\n"
		if _, _, err := ParseFrontmatter([]byte(in)); err != nil {
			t.Errorf("%q should parse, got %v", line, err)
		}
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
