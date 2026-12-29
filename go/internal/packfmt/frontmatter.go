package packfmt

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Frontmatter is the strict block header.
type Frontmatter struct {
	ID       string
	Category string
	Title    string
	Tags     []string
	Type     string // the author's type; NOT binding on the receiving instance
	// Sensitivity is the level the block had on the source ("" when the
	// export did not carry it). An importer stores a block at the higher of
	// this level and the operator's own.
	Sensitivity string
	// CreatedAt and UpdatedAt are the block's times on the source ("" when
	// the export did not carry them), in UTC to the microsecond the store
	// keeps.
	CreatedAt string
	UpdatedAt string
	// Parent is the id of the block's structural parent, "" for none. Like a
	// link's other end it need not be a block of the pack.
	Parent string
	// Metadata is the block's metadata as one JSON object, nil for none. It
	// holds no key that stays on its instance (LocalMetadataKey).
	Metadata json.RawMessage
	// noCategory and noTitle say that the header has no such line. An empty
	// one is a value: the store takes it on an update.
	noCategory, noTitle bool
}

// ParseFrontmatter splits a block file into its strict header and the content
// bytes. The grammar is flat: "key: value" and "key: [a, b]", nothing else.
func ParseFrontmatter(data []byte) (Frontmatter, []byte, error) {
	header, content, splitErr := splitBlock(string(data))
	if splitErr != nil {
		return Frontmatter{}, nil, splitErr
	}
	fm, parseErr := parseHeader(header)
	if parseErr != nil {
		return Frontmatter{}, nil, parseErr
	}
	return fm, []byte(content), nil
}

// splitBlock cuts a block file into header and content. The closing delimiter
// may be followed by nothing at all (a block with empty content) — slicing that
// case once panicked, and the verifier must never die on an input byte.
func splitBlock(s string) (string, string, error) {
	const open = "---\n"
	if strings.HasPrefix(s, "---\r\n") {
		return "", "", errors.New("CRLF line endings — ctx-pack/1 requires LF")
	}
	if !strings.HasPrefix(s, open) {
		return "", "", errors.New("file does not start with a --- frontmatter line")
	}
	rest := s[len(open):]
	switch {
	case strings.Contains(rest, "\n---\n"):
		end := strings.Index(rest, "\n---\n")
		return rest[:end], rest[end+len("\n---\n"):], nil
	case strings.HasSuffix(rest, "\n---"):
		return rest[:len(rest)-len("\n---")], "", nil
	case strings.Contains(rest, "\n---\r\n"):
		return "", "", errors.New("CRLF line endings — ctx-pack/1 requires LF")
	default:
		return "", "", errors.New("frontmatter is not closed by a --- line")
	}
}

// parseHeader reads the flat key/value header. A lone CR inside the CONTENT is
// the author's text; only the header is line-oriented enough for CR to be an
// error.
func parseHeader(header string) (Frontmatter, error) {
	var fm Frontmatter
	if strings.ContainsRune(header, '\r') {
		return fm, errors.New("CRLF line endings — ctx-pack/1 requires LF")
	}
	// Where the text of each key goes; tags is a list, metadata is JSON.
	fields := map[string]*string{
		"id": &fm.ID, "category": &fm.Category, "title": &fm.Title, "type": &fm.Type, "sensitivity": &fm.Sensitivity,
		"created_at": &fm.CreatedAt, "updated_at": &fm.UpdatedAt, "parent": &fm.Parent,
	}
	seen := map[string]bool{}
	for i, line := range strings.Split(header, "\n") {
		if trimSpaces(line) == "" {
			continue
		}
		// The line is what a person reads in a terminal or a diff: a control
		// (C0, DEL, C1) or a bidi override or isolate never stands in it raw.
		if r, bad := firstHeaderControl(line); bad {
			return fm, fmt.Errorf("line %d: a raw control or bidi character U+%04X — a category, a title, a tag or metadata carries it as an escape", i+1, r)
		}
		if strings.HasPrefix(line, " ") {
			return fm, fmt.Errorf("line %d: indented line — nesting is not part of ctx-pack/1", i+1)
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return fm, fmt.Errorf("line %d: %.100q is not a \"key: value\" line", i+1, line)
		}
		if key != strings.TrimSpace(key) || !keyRe.MatchString(key) {
			return fm, fmt.Errorf("line %d: %.100q is not a plain lowercase key — no spaces before the colon, no other characters", i+1, key)
		}
		value = trimSpaces(value)
		if seen[key] {
			return fm, fmt.Errorf("line %d: duplicate key %q", i+1, key)
		}
		seen[key] = true
		// A key that says nothing is left out: a second spelling of "none"
		// would make two files of one block. An empty text says something and
		// is written "".
		if value == "" {
			return fm, fmt.Errorf("line %d: %s has no value — an empty category or title is written \"\", another key is left out", i+1, key)
		}
		field := fields[key]
		switch {
		case key == "metadata":
			// One JSON object on the line, taken as written and judged by
			// validateFrontmatter: it is data, not a header scalar.
			fm.Metadata = json.RawMessage(value)
		case key == "tags":
			tags, err := parseTags(value)
			if err != nil {
				return fm, fmt.Errorf("line %d: %w", i+1, err)
			}
			fm.Tags = tags
		case field == nil:
			return fm, fmt.Errorf("line %d: unknown key %.100q — ctx-pack/1 has id, category, title, tags, type, sensitivity, created_at, updated_at, parent, metadata", i+1, key)
		case value[0] == '"' && key != "category" && key != "title":
			return fm, fmt.Errorf("line %d: %s is quoted — only a category, a title and a tag ever need it", i+1, key)
		default:
			text, err := scalar(value, false)
			if err != nil {
				return fm, fmt.Errorf("line %d: %w", i+1, err)
			}
			*field = text
		}
	}
	fm.noCategory, fm.noTitle = !seen["category"], !seen["title"]
	return fm, nil
}

// parseTags reads "[a, b]"; an entry may be double-quoted, and a comma inside
// quotes belongs to the tag rather than splitting it.
func parseTags(v string) ([]string, error) {
	if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") || len(v) < 2 {
		return nil, fmt.Errorf("tags %.100q: want a bracketed list like [a, b]", v)
	}
	inner := trimSpaces(v[1 : len(v)-1])
	if inner == "" {
		return nil, errors.New("tags holds none — the key is then left out")
	}
	var out []string
	var cur strings.Builder
	inQuote, escaped := false, false
	flush := func() error {
		part := trimSpaces(cur.String())
		cur.Reset()
		if part == "" {
			return fmt.Errorf("tags %.100q: nothing between two commas — an empty tag is written \"\"", v)
		}
		tag, err := scalar(part, true)
		if err != nil {
			return fmt.Errorf("tags: %w", err)
		}
		out = append(out, tag)
		return nil
	}
	for _, r := range inner {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case r == '\\':
			cur.WriteRune(r)
			escaped = true
		case r == '"':
			inQuote = !inQuote
			cur.WriteRune(r)
		case r == ',' && !inQuote:
			if err := flush(); err != nil {
				return nil, err
			}
		default:
			cur.WriteRune(r)
		}
	}
	if inQuote {
		return nil, fmt.Errorf("tags %.100q: unterminated quote", v)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

// trimSpaces removes the spaces around a value. Only U+0020 is layout in a
// header: strings.TrimSpace would also take a no-break space from the end of a
// title, which is part of it.
func trimSpaces(s string) string { return strings.Trim(s, " ") }

// scalar reads one header value or one tag (inList) and refuses every spelling
// but the one headerText gives its text. A value that begins with a double
// quote is, as a whole, a string literal ("abc without its end, or "Hello"
// world, is refused: a reader that takes the quote as text and one that takes
// it as a delimiter would disagree); anything else is taken as written.
func scalar(value string, inList bool) (string, error) {
	text := value
	if strings.HasPrefix(value, "\"") {
		var err error
		if text, err = strconv.Unquote(value); err != nil {
			return "", fmt.Errorf("quoted value %.100s is not a string literal: %w", value, err)
		}
		if !utf8.ValidString(text) {
			return "", fmt.Errorf("quoted value %.100s decodes to bytes that are not UTF-8", value)
		}
		if strings.ContainsRune(text, 0) {
			return "", fmt.Errorf("quoted value %.100s carries NUL, which no text of a store does", value)
		}
	}
	if want := headerText(text, inList); want != value {
		return "", fmt.Errorf("value %.100s: the one spelling of this text is %.100s", value, want)
	}
	return text, nil
}

// headerText is the one spelling of a category, a title or a tag (inList) in a
// block header, so that two packs of one block have the same bytes: the text as
// it is, or, where that would not read back as this text, between double
// quotes with \" \\ \n \t and \u followed by four lowercase hex digits for every
// other character firstHeaderControl names. Nothing else is escaped, so the
// quoted form is a string literal of Go and of JSON alike.
//
// A leading & or * is YAML anchor or alias syntax and "!!" a type tag: such a
// text is quoted, and refusing it raw is what makes "this is not a YAML parser"
// true rather than a claim. A plain "!" is legitimate.
func headerText(text string, inList bool) string {
	_, control := firstHeaderControl(text)
	raw := !control && text != "" && text == trimSpaces(text) &&
		!strings.ContainsRune("\"&*", rune(text[0])) && !strings.HasPrefix(text, "!!") &&
		(!inList || !strings.ContainsAny(text, "\"\\,"))
	if raw {
		return text
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range text {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case isHeaderControl(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// validateFrontmatter applies the schema. A category, a title and a tag are
// what a store holds, and a store holds any text: with a line break or a tab,
// empty, and beyond the caps a write meets, which are rules of its write path.
// Such a block has to be a valid part of a pack. What an import cannot write it
// says before it writes.
func validateFrontmatter(fm Frontmatter, content []byte) []Finding {
	var out []Finding
	if !uuidRe.MatchString(fm.ID) {
		out = append(out, Finding{Code: "id_invalid",
			Detail: fmt.Sprintf("%.100q: want a lowercase UUID (8-4-4-4-12 hex digits)", fm.ID)})
	}
	if fm.Sensitivity != "" && levelRank(fm.Sensitivity) < 0 {
		out = append(out, Finding{Code: "sensitivity_invalid",
			Detail: fmt.Sprintf("%.100q: want one of %s", fm.Sensitivity, strings.Join(levels, ", "))})
	}
	if fm.noCategory {
		out = append(out, Finding{Code: "category_missing", Detail: "the header has no category line"})
	}
	if fm.noTitle {
		out = append(out, Finding{Code: "block_title_missing", Detail: "the header has no title line"})
	}
	if fm.Type != "" && !typeRe.MatchString(fm.Type) {
		out = append(out, Finding{Code: "type_invalid",
			Detail: fmt.Sprintf("%.100q: want a type name as the store registers them, lowercase [a-z0-9-], at most 50 characters, starting with a letter or digit", fm.Type)})
	}
	out = append(out, validateCarried(fm)...)
	if strings.ContainsRune(string(content), 0) {
		out = append(out, Finding{Code: "content_nul", Detail: "content carries a NUL byte"})
	}
	return out
}

// validateCarried judges what a block carries beside its text so that it is
// the same block after an import: its times, its parent and its metadata. The
// two times are not compared: a store stamps a write with the start of its
// transaction, and one that began before a block was created may write it
// after.
func validateCarried(fm Frontmatter) []Finding {
	var out []Finding
	if fm.CreatedAt != "" && !isStamp(fm.CreatedAt) {
		out = append(out, Finding{Code: "created_at_invalid", Detail: stampDetail(fm.CreatedAt)})
	}
	if fm.UpdatedAt != "" && !isStamp(fm.UpdatedAt) {
		out = append(out, Finding{Code: "updated_at_invalid", Detail: stampDetail(fm.UpdatedAt)})
	}
	if fm.Parent != "" {
		switch {
		case !uuidRe.MatchString(fm.Parent):
			out = append(out, Finding{Code: "parent_invalid",
				Detail: fmt.Sprintf("%.100q: want a lowercase UUID (8-4-4-4-12 hex digits)", fm.Parent)})
		case fm.Parent == fm.ID:
			out = append(out, Finding{Code: "parent_invalid", Detail: "a block is not its own parent"})
		}
	}
	if fm.Metadata != nil {
		if detail := metadataFault(fm.Metadata); detail != "" {
			out = append(out, Finding{Code: "metadata_invalid", Detail: detail})
		}
	}
	return out
}

// isStamp reports whether value is a time of a block or a link: the one
// spelling of stampRe, naming a time that exists, in the years 0001 to 9999.
func isStamp(value string) bool {
	if !stampRe.MatchString(value) {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	// Year 0000 parses and is no year PostgreSQL takes.
	return err == nil && t.Year() >= 1
}

func stampDetail(value string) string {
	return fmt.Sprintf("%.100q: want RFC 3339 in UTC, year 0001 to 9999, to the second or with a fraction of up to six digits that does not end in 0 (2026-12-11T16:00:00.25Z)", value)
}

// isHeaderControl reports a character that stands in no header line raw: a C0
// control or DEL, a C1 control (U+0080–U+009F), or a bidi override or isolate
// (U+202A–U+202E, U+2066–U+2069). Content is not judged by it: tabs, line
// breaks and any other Unicode text are legitimate block Markdown.
func isHeaderControl(r rune) bool {
	return r < 0x20 || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

// firstHeaderControl returns the first such character of s.
func firstHeaderControl(s string) (rune, bool) {
	if i := strings.IndexFunc(s, isHeaderControl); i >= 0 {
		r, _ := utf8.DecodeRuneInString(s[i:])
		return r, true
	}
	return 0, false
}
