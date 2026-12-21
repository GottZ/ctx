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
	seen := map[string]bool{}
	for i, line := range strings.Split(header, "\n") {
		if trimSpaces(line) == "" {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			return fm, fmt.Errorf("line %d: indented line — nesting is not part of ctx-pack/1", i+1)
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return fm, fmt.Errorf("line %d: %q is not a \"key: value\" line", i+1, line)
		}
		if key != strings.TrimSpace(key) || !keyRe.MatchString(key) {
			return fm, fmt.Errorf("line %d: %q is not a plain lowercase key — no spaces before the colon, no other characters", i+1, key)
		}
		// Only spaces are layout. A tab or another control at either end of a
		// value stays in it and is refused as what it is.
		value = trimSpaces(value)
		if seen[key] {
			return fm, fmt.Errorf("line %d: duplicate key %q", i+1, key)
		}
		seen[key] = true
		var field *string
		switch key {
		case "id":
			field = &fm.ID
		case "category":
			field = &fm.Category
		case "title":
			field = &fm.Title
		case "type":
			field = &fm.Type
		case "sensitivity":
			field = &fm.Sensitivity
		case "created_at":
			field = &fm.CreatedAt
		case "updated_at":
			field = &fm.UpdatedAt
		case "parent":
			field = &fm.Parent
		case "metadata":
			// One JSON object on the line, taken as written and judged by
			// validateFrontmatter: it is data, not a header scalar.
			if value != "" {
				fm.Metadata = json.RawMessage(value)
			}
		case "tags":
			tags, err := parseTags(value)
			if err != nil {
				return fm, fmt.Errorf("line %d: %w", i+1, err)
			}
			fm.Tags = tags
		default:
			return fm, fmt.Errorf("line %d: unknown key %q — ctx-pack/1 has id, category, title, tags, type, sensitivity, created_at, updated_at, parent, metadata", i+1, key)
		}
		if field != nil {
			text, err := scalar(value)
			if err != nil {
				return fm, fmt.Errorf("line %d: %w", i+1, err)
			}
			*field = text
		}
	}
	return fm, nil
}

// parseTags accepts "[a, b]" or "[]"; entries may be double-quoted, and a comma
// inside quotes belongs to the tag rather than splitting it.
func parseTags(v string) ([]string, error) {
	if v == "[]" || v == "" {
		return nil, nil
	}
	if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") {
		return nil, fmt.Errorf("tags %q: want a bracketed list like [a, b]", v)
	}
	inner := trimSpaces(v[1 : len(v)-1])
	if inner == "" {
		return nil, nil
	}
	var out []string
	var cur strings.Builder
	inQuote, escaped := false, false
	flush := func() error {
		part := trimSpaces(cur.String())
		cur.Reset()
		if part == "" {
			return fmt.Errorf("tags %q: empty entry", v)
		}
		tag, err := scalar(part)
		if err != nil {
			return fmt.Errorf("tags: %w", err)
		}
		if tag == "" {
			return fmt.Errorf("tags %q: empty entry", v)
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
		return nil, fmt.Errorf("tags %q: unterminated quote", v)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

// trimSpaces removes the spaces around a value. Only U+0020 is layout in a
// header: strings.TrimSpace would also drop a tab or U+0085 at the end of a
// value, and with it the character the header rules refuse.
func trimSpaces(s string) string { return strings.Trim(s, " ") }

// scalar reads one header value or one tag. A value that begins with a double
// quote is, as a whole, a Go string literal and must decode to valid UTF-8
// ("abc without its end, or "Hello" world, is refused: a reader that takes the
// quote as text and one that takes it as a delimiter would disagree); anything
// else is taken as written. A leading & or * in an UNQUOTED value is YAML anchor or alias
// syntax, "!!" a type tag: refusing them is what makes "this is not a YAML
// parser" true rather than a claim. A quoted value is an explicit string and
// may start with anything; a plain "!" is legitimate.
func scalar(value string) (string, error) {
	if !strings.HasPrefix(value, "\"") {
		if value != "" && (value[0] == '&' || value[0] == '*' || strings.HasPrefix(value, "!!")) {
			return "", fmt.Errorf("value %q starts with YAML anchor/alias/tag syntax — ctx-pack/1 has none", value)
		}
		return value, nil
	}
	text, err := strconv.Unquote(value)
	if err != nil {
		return "", fmt.Errorf("quoted value %s is not a string literal: %w", value, err)
	}
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("quoted value %s decodes to bytes that are not UTF-8", value)
	}
	return text, nil
}

// validateFrontmatter applies the schema and the store's own caps.
func validateFrontmatter(fm Frontmatter, content []byte) []Finding {
	var out []Finding
	// Header fields are single-line text: a NUL or any other control character
	// (C0, DEL, C1 U+0080–U+009F) or a bidi override/isolate
	// (U+202A–U+202E, U+2066–U+2069) — including one smuggled in through a
	// frontmatter escape like "\u0000" — passes the JSON wire untouched and
	// then makes Postgres reject the row (NUL is illegal in text) or hides
	// text direction in a reader; refuse it here with one stable code.
	idBad := false
	for _, f := range []struct{ field, value string }{
		{"id", fm.ID},
		{"category", fm.Category},
		{"title", fm.Title},
		{"type", fm.Type},
		{"sensitivity", fm.Sensitivity},
		{"created_at", fm.CreatedAt},
		{"updated_at", fm.UpdatedAt},
		{"parent", fm.Parent},
		{"metadata", string(fm.Metadata)},
	} {
		if r, bad := firstHeaderControl(f.value); bad {
			if f.field == "id" {
				idBad = true
			}
			out = append(out, Finding{Code: "frontmatter_invalid",
				Detail: fmt.Sprintf("%s carries a forbidden control or bidi character U+%04X", f.field, r)})
		}
	}
	for i, tag := range fm.Tags {
		if r, bad := firstHeaderControl(tag); bad {
			out = append(out, Finding{Code: "frontmatter_invalid",
				Detail: fmt.Sprintf("tag %d carries a forbidden control or bidi character U+%04X", i, r)})
		}
	}
	if !idBad && !uuidRe.MatchString(fm.ID) {
		out = append(out, Finding{Code: "id_invalid",
			Detail: fmt.Sprintf("%q: want a lowercase UUID (8-4-4-4-12 hex digits)", fm.ID)})
	}
	if fm.Sensitivity != "" && levelRank(fm.Sensitivity) < 0 && !headerHasForbidden(fm.Sensitivity) {
		out = append(out, Finding{Code: "sensitivity_invalid",
			Detail: fmt.Sprintf("%q: want one of %s", fm.Sensitivity, strings.Join(levels, ", "))})
	}
	if fm.Category == "" {
		out = append(out, Finding{Code: "category_missing", Detail: "category is empty"})
	} else if len(fm.Category) > MaxCategoryBytes {
		out = append(out, Finding{Code: "category_too_long",
			Detail: fmt.Sprintf("%d bytes, limit %d", len(fm.Category), MaxCategoryBytes)})
	}
	if fm.Title == "" {
		out = append(out, Finding{Code: "block_title_missing", Detail: "title is empty"})
	} else if len(fm.Title) > MaxTitleBytes {
		out = append(out, Finding{Code: "block_title_too_long",
			Detail: fmt.Sprintf("%d bytes, limit %d", len(fm.Title), MaxTitleBytes)})
	}
	for i, tag := range fm.Tags {
		if len(tag) > MaxTagBytes {
			out = append(out, Finding{Code: "tag_too_long",
				Detail: fmt.Sprintf("tag %d is %d bytes, limit %d per tag", i, len(tag), MaxTagBytes)})
		}
	}
	if fm.Type != "" && !typeRe.MatchString(fm.Type) && !headerHasForbidden(fm.Type) {
		out = append(out, Finding{Code: "type_invalid",
			Detail: fmt.Sprintf("%q: want a type name as the store registers them, lowercase [a-z0-9-], at most 50 characters, starting with a letter or digit", fm.Type)})
	}
	out = append(out, validateCarried(fm)...)
	if len(content) > MaxBlockBytes {
		out = append(out, Finding{Code: "content_too_large",
			Detail: fmt.Sprintf("%d bytes, limit %d (the store's own content cap)", len(content), MaxBlockBytes)})
	}
	if strings.ContainsRune(string(content), 0) {
		out = append(out, Finding{Code: "content_nul", Detail: "content carries a NUL byte"})
	}
	return out
}

// validateCarried judges what a block carries beside its text so that it is
// the same block after an import: its times, its parent and its metadata.
func validateCarried(fm Frontmatter) []Finding {
	var out []Finding
	created, createdOK := stamp(fm.CreatedAt)
	updated, updatedOK := stamp(fm.UpdatedAt)
	if fm.CreatedAt != "" && !createdOK && !headerHasForbidden(fm.CreatedAt) {
		out = append(out, Finding{Code: "created_at_invalid", Detail: stampDetail(fm.CreatedAt)})
	}
	if fm.UpdatedAt != "" && !updatedOK && !headerHasForbidden(fm.UpdatedAt) {
		out = append(out, Finding{Code: "updated_at_invalid", Detail: stampDetail(fm.UpdatedAt)})
	}
	if createdOK && updatedOK && updated.Before(created) {
		out = append(out, Finding{Code: "updated_before_created",
			Detail: fmt.Sprintf("updated_at %s is before created_at %s", fm.UpdatedAt, fm.CreatedAt)})
	}
	if fm.Parent != "" && !headerHasForbidden(fm.Parent) {
		switch {
		case !uuidRe.MatchString(fm.Parent):
			out = append(out, Finding{Code: "parent_invalid",
				Detail: fmt.Sprintf("%q: want a lowercase UUID (8-4-4-4-12 hex digits)", fm.Parent)})
		case fm.Parent == fm.ID:
			out = append(out, Finding{Code: "parent_invalid", Detail: "a block is not its own parent"})
		}
	}
	if fm.Metadata != nil && !headerHasForbidden(string(fm.Metadata)) {
		if detail := metadataFault(fm.Metadata, true); detail != "" {
			out = append(out, Finding{Code: "metadata_invalid", Detail: detail})
		}
	}
	return out
}

// stamp reads a block time. ok is false for "" and for anything but the one
// spelling of stampRe naming a time that exists.
func stamp(value string) (time.Time, bool) {
	if !stampRe.MatchString(value) {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	return t, err == nil
}

func stampDetail(value string) string {
	return fmt.Sprintf("%q: want RFC 3339 in UTC, to the second or with a fraction of up to six digits that does not end in 0 (2026-12-11T16:00:00.25Z)", value)
}

// firstHeaderControl returns the first forbidden header character: a C0
// control or DEL, a C1 control (U+0080–U+009F), or a bidi override/isolate
// (U+202A–U+202E, U+2066–U+2069). Content is not judged here: tabs, newlines
// and any other Unicode text are legitimate block Markdown.
func firstHeaderControl(s string) (rune, bool) {
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			return r, true
		case r >= 0x80 && r <= 0x9f:
			return r, true
		case r >= 0x202a && r <= 0x202e:
			return r, true
		case r >= 0x2066 && r <= 0x2069:
			return r, true
		}
	}
	return 0, false
}

// headerHasForbidden reports whether s carries a forbidden header character.
func headerHasForbidden(s string) bool {
	_, bad := firstHeaderControl(s)
	return bad
}
