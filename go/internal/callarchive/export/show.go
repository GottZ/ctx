package export

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ShowOptions shape the listing of show.
type ShowOptions struct {
	// Content prints the decompressed contents under each row, escaped
	// (EscapeTerminal) and cut at ContentMax bytes. Without it a row shows
	// only the length and a sha256 prefix of each content.
	Content    bool
	ContentMax int // <= 0: 4096
}

// hashPrefix is how many hex digits of a sha256 the listing prints.
const hashPrefix = 16

// Show lists the window on w, newest first, one line per row: the row's
// metadata and, per content, its length and sha256 prefix. Every value that
// comes from the database passes EscapeTerminal before it reaches w.
func Show(ctx context.Context, pool *pgxpool.Pool, w io.Writer, opts Options, view ShowOptions) (sum Summary, err error) {
	if view.ContentMax <= 0 {
		view.ContentMax = 4096
	}
	wk, err := open(ctx, pool, opts, true)
	if err != nil {
		return sum, err
	}
	defer wk.close()
	sum.Filters = wk.filters
	bw := bufio.NewWriter(w)
	err = wk.run(ctx, func(r *Row) error { return showRow(bw, r, view) })
	if err == nil {
		if terr := wk.tallyTenants(ctx); terr != nil {
			err = fmt.Errorf("call archive show: tenants: %w", terr)
		}
	}
	if ferr := bw.Flush(); ferr != nil && err == nil {
		err = fmt.Errorf("call archive show: write: %w", ferr)
	}
	sum.Counts = wk.counts
	return sum, err
}

// showMeta is the part of a row's columns the listing prints.
type showMeta struct {
	Kind        string          `json:"kind"`
	Pipeline    string          `json:"pipeline"`
	Wire        *string         `json:"wire"`
	Status      *int            `json:"status"`
	CallID      *string         `json:"call_id"`
	GroupID     *string         `json:"group_id"`
	Attempt     *int            `json:"attempt"`
	Retry       bool            `json:"retry"`
	Scopes      []string        `json:"scopes"`
	BackendName *string         `json:"backend_name"`
	Model       *string         `json:"model"`
	Decode      json.RawMessage `json:"decode"`
	ErrorClass  *string         `json:"error_class"`
	DurationMS  *int            `json:"duration_ms"`
}

func showRow(w io.Writer, r *Row, view ShowOptions) error {
	var m showMeta
	if err := json.Unmarshal(r.Meta, &m); err != nil {
		return fmt.Errorf("call archive show: row %s: columns: %w", r.ID, err)
	}
	scopes := esc(strings.Join(m.Scopes, ","))
	var b strings.Builder
	b.WriteString(r.CreatedAt.UTC().Format(time.RFC3339Nano))
	field(&b, "id", esc(r.ID))
	field(&b, "kind", esc(m.Kind))
	field(&b, "pipeline", esc(m.Pipeline))
	field(&b, "wire", optStr(m.Wire))
	field(&b, "status", optInt(m.Status))
	field(&b, "error", optStr(m.ErrorClass))
	field(&b, "call", optStr(m.CallID))
	field(&b, "group", optStr(m.GroupID))
	field(&b, "attempt", optInt(m.Attempt))
	field(&b, "retry", strconv.FormatBool(m.Retry))
	field(&b, "scopes", scopes)
	field(&b, "sensitivity", optStr(r.Sensitivity))
	field(&b, "backend", optStr(m.BackendName))
	field(&b, "model", optStr(m.Model))
	field(&b, "duration_ms", optInt(m.DurationMS))
	field(&b, "decode", compactJSON(m.Decode))
	for _, c := range []struct {
		name string
		data []byte
	}{{"request", r.Request}, {"response", r.Response}, {"inputs", r.Inputs}} {
		field(&b, c.name, digest(c.data))
	}
	b.WriteByte('\n')
	if view.Content {
		for _, c := range []struct {
			name string
			data []byte
		}{{"request", r.Request}, {"response", r.Response}, {"inputs", r.Inputs}} {
			fmt.Fprintf(&b, "  scope=%s %s: %s\n", scopes, c.name, capped(c.data, view.ContentMax))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func field(b *strings.Builder, k, v string) {
	b.WriteByte(' ')
	b.WriteString(k)
	b.WriteByte('=')
	b.WriteString(v)
}

func esc(s string) string { return EscapeTerminal([]byte(s)) }

func optStr(s *string) string {
	if s == nil {
		return "-"
	}
	return esc(*s)
}

func optInt(i *int) string {
	if i == nil {
		return "-"
	}
	return strconv.Itoa(*i)
}

func compactJSON(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "-"
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return esc(string(raw))
	}
	return esc(buf.String())
}

// digest is "<n>B:sha256:<prefix>" for a content, "-" for NULL.
func digest(b []byte) string {
	h := sha256Hex(b)
	if h == nil {
		return "-"
	}
	return strconv.Itoa(len(b)) + "B:sha256:" + (*h)[:hashPrefix]
}

// capped is the content escaped and cut at max bytes of the original, on a
// rune boundary where the cut falls inside a valid rune.
func capped(b []byte, maxBytes int) string {
	if b == nil {
		return "<null>"
	}
	if len(b) <= maxBytes {
		return EscapeTerminal(b)
	}
	cut := maxBytes
	for cut > 0 && cut > maxBytes-utf8.UTFMax && !utf8.RuneStart(b[cut]) {
		cut--
	}
	if !utf8.RuneStart(b[cut]) {
		cut = maxBytes
	}
	return EscapeTerminal(b[:cut]) + fmt.Sprintf(" [cut: %d of %d bytes]", cut, len(b))
}

// EscapeTerminal renders b so that no byte of it can act on a terminal:
// every control character (C0 including newline and tab, DEL, and the C1
// range U+0080 to U+009F), every bidirectional control (U+061C, U+200E,
// U+200F, U+202A to U+202E, U+2066 to U+2069), the line and paragraph
// separators U+2028 and U+2029, and every byte that is not valid UTF-8 is
// written as \xNN per byte. The backslash is doubled, so the escape reads
// back without ambiguity. Valid UTF-8 text outside these stays as it is.
func EscapeTerminal(b []byte) string {
	var sb strings.Builder
	sb.Grow(len(b))
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		switch {
		case r == utf8.RuneError && size <= 1:
			hexByte(&sb, b[i])
			size = 1
		case r == '\\':
			sb.WriteString(`\\`)
		case unsafeRune(r):
			for _, c := range b[i : i+size] {
				hexByte(&sb, c)
			}
		default:
			sb.Write(b[i : i+size])
		}
		i += size
	}
	return sb.String()
}

func unsafeRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029'
}

func hexByte(sb *strings.Builder, c byte) {
	const digits = "0123456789abcdef"
	sb.WriteString(`\x`)
	sb.WriteByte(digits[c>>4])
	sb.WriteByte(digits[c&0x0f])
}
