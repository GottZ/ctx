package export

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/rows"
)

// ShowOptions shape the listing of show.
type ShowOptions struct {
	// Content prints the decompressed contents under each row, escaped
	// (EscapeTerminal) and cut at ContentMax bytes, and the value of every
	// header. Without it a row shows only the length and a sha256 prefix of
	// each content, and the name and length of each header — never a value.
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
	wk, err := open(ctx, pool, opts, "newest first", nil)
	if err != nil {
		return sum, err
	}
	defer wk.close()
	wk.view = view
	sum.Filters = wk.filters
	bw := bufio.NewWriter(w)
	err = wk.run(ctx, func(s *shown) error { return showRow(bw, s, view) })
	if err == nil {
		if terr := wk.tallyTenants(ctx); terr != nil {
			err = fmt.Errorf("call archive show: tenants: %w", terr)
		}
	}
	if ferr := bw.Flush(); ferr != nil && err == nil {
		err = fmt.Errorf("call archive show: write: %w", ferr)
	}
	sum.Counts, sum.Missing = wk.counts, wk.missing
	return sum, err
}

// shown is a row with what the listing prints of its contents, in place of
// them.
type shown struct {
	Row
	contents [3]shownContent // request, response, inputs
}

type shownContent struct {
	name, digest string
	head         []byte // what ShowOptions.Content prints of it, and one byte more
	n            int
}

func show(r *Row, view ShowOptions) *shown {
	s := &shown{Row: *r}
	for i, c := range [...]struct {
		name string
		data []byte
	}{{"request", r.Request}, {"response", r.Response}, {"inputs", r.Inputs}} {
		s.contents[i] = shownContent{name: c.name, digest: digest(c.data), n: len(c.data)}
		if view.Content {
			s.contents[i].head = c.data[:min(len(c.data)-1, view.ContentMax)+1]
		}
	}
	s.Request, s.Response, s.Inputs = nil, nil, nil
	return s
}

func (w *walker) shown(r *Row) *shown { return show(r, w.view) }

// size is the memory s takes, about.
func (s *shown) size() int {
	n := len(s.Meta)
	for i := range s.contents {
		n += len(s.contents[i].head)
	}
	return n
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
	// The header columns (migration 205).
	HeaderLevel       *string     `json:"header_level"`
	RequestHeaders    []sentShow  `json:"request_headers"`
	ResponseHeaders   headersShow `json:"headers"`
	CredentialHeaders []string    `json:"credential_headers"`
	HeadersWithheld   []string    `json:"headers_withheld"`
}

// sentShow is one request of request_headers: a value left out is nil.
type sentShow struct {
	Method  string           `json:"method"`
	Target  string           `json:"target"`
	Headers [][2]*headerText `json:"headers"`
	HeadCut bool             `json:"head_cut"`
	Answer  *struct {
		Status  int         `json:"status"`
		Headers headersShow `json:"headers"`
	} `json:"answer"`
}

// headersShow is a header map of the row: name -> its values, nil for a
// header whose value was left out.
type headersShow map[string]*[]headerText

// headerText is one header value as the row holds it: a JSON string, or
// {"base64": "…"} for bytes JSON text cannot carry (record.headerText).
type headerText string

func (h *headerText) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*h = headerText(s)
		return nil
	}
	var raw struct {
		Base64 []byte `json:"base64"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*h = headerText(raw.Base64)
	return nil
}

// showRow prints one row to b and flushes it. It prints as it goes: what a
// row prints can be many times what it holds.
func showRow(b *bufio.Writer, r *shown, view ShowOptions) error {
	var m showMeta
	if err := rows.Exact(r.Meta, &m); err != nil {
		return fmt.Errorf("call archive show: row %s: columns: %w", r.ID, err)
	}
	names := strings.Join(m.Scopes, ",")
	_, _ = b.WriteString(r.CreatedAt.UTC().Format(time.RFC3339Nano)) // b keeps its first error for Flush
	field(b, "id", esc(r.ID))
	field(b, "kind", esc(m.Kind))
	field(b, "pipeline", esc(m.Pipeline))
	field(b, "wire", optStr(m.Wire))
	field(b, "status", optInt(m.Status))
	field(b, "error", optStr(m.ErrorClass))
	field(b, "call", optStr(m.CallID))
	field(b, "group", optStr(m.GroupID))
	field(b, "attempt", optInt(m.Attempt))
	field(b, "retry", strconv.FormatBool(m.Retry))
	field(b, "scopes", esc(names))
	field(b, "sensitivity", optStr(r.Sensitivity))
	field(b, "backend", optStr(m.BackendName))
	field(b, "model", optStr(m.Model))
	field(b, "duration_ms", optInt(m.DurationMS))
	field(b, "decode", compactJSON(m.Decode))
	field(b, "header_level", optStr(m.HeaderLevel))
	field(b, "sent", sentSummary(m.RequestHeaders))
	field(b, "response_headers", responseSummary(m.ResponseHeaders))
	field(b, "credential_headers", nameList(m.CredentialHeaders))
	field(b, "headers_withheld", nameList(m.HeadersWithheld))
	for _, c := range r.contents {
		field(b, c.name, c.digest)
	}
	_ = b.WriteByte('\n')
	if view.Content {
		// The scopes stand before every content and header, so they are cut
		// like one.
		scopes := capped([]byte(names), view.ContentMax)
		for _, c := range r.contents {
			_, _ = fmt.Fprintf(b, "  scope=%s %s: %s\n", scopes, c.name, cappedHead(c.head, c.n, view.ContentMax))
		}
		for i, rq := range m.RequestHeaders {
			for _, h := range rq.Headers {
				_, _ = fmt.Fprintf(b, "  scope=%s sent[%d] %s: %s\n", scopes, i+1, headerName(h[0]), headerValue(h[1], view.ContentMax))
			}
			if rq.Answer != nil {
				showHeaders(b, fmt.Sprintf("  scope=%s sent[%d] answer_header", scopes, i+1), rq.Answer.Headers, view.ContentMax)
			}
		}
		showHeaders(b, fmt.Sprintf("  scope=%s response_header", scopes), m.ResponseHeaders, view.ContentMax)
	}
	return b.Flush()
}

// showHeaders prints one line per value of m, by name, each after prefix.
func showHeaders(b *bufio.Writer, prefix string, m headersShow, maxBytes int) {
	for _, name := range sortedKeys(m) {
		vs := m[name]
		if vs == nil {
			_, _ = fmt.Fprintf(b, "%s %s: %s\n", prefix, esc(name), headerValue(nil, maxBytes))
			continue
		}
		for _, v := range *vs {
			_, _ = fmt.Fprintf(b, "%s %s: %s\n", prefix, esc(name), headerValue(&v, maxBytes))
		}
	}
}

// sentSummary is the requests of request_headers without a value: per
// request "METHOD:target{Name:length,...}", a left-out value as
// "Name:withheld", then "(head cut)" for a head that was not written in full
// and "->status{Name:length,...}" for the redirect that answered it;
// requests joined by "|"; "-" for none.
func sentSummary(reqs []sentShow) string {
	if len(reqs) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(reqs))
	for _, rq := range reqs {
		fields := make([]string, 0, len(rq.Headers))
		for _, h := range rq.Headers {
			fields = append(fields, headerName(h[0])+":"+headerLength(h[1]))
		}
		part := esc(rq.Method) + ":" + esc(rq.Target) + "{" + strings.Join(fields, ",") + "}"
		if rq.HeadCut {
			part += "(head cut)"
		}
		if a := rq.Answer; a != nil {
			part += "->" + strconv.Itoa(a.Status) + responseSummary(a.Headers)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "|")
}

// responseSummary is the response headers without a value: "{Name:length,
// ...}" by name, one entry per value; "-" for none.
func responseSummary(m headersShow) string {
	if len(m) == 0 {
		return "-"
	}
	var fields []string
	for _, name := range sortedKeys(m) {
		vs := m[name]
		if vs == nil {
			fields = append(fields, esc(name)+":withheld")
			continue
		}
		for _, v := range *vs {
			fields = append(fields, esc(name)+":"+strconv.Itoa(len(v)))
		}
	}
	return "{" + strings.Join(fields, ",") + "}"
}

func sortedKeys(m headersShow) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func headerName(n *headerText) string {
	if n == nil {
		return "-"
	}
	return esc(string(*n))
}

func headerLength(v *headerText) string {
	if v == nil {
		return "withheld"
	}
	return strconv.Itoa(len(*v))
}

// headerValue is a header's value for -content, escaped and cut like a
// content; "<withheld>" for a value the level left out.
func headerValue(v *headerText, maxBytes int) string {
	if v == nil {
		return "<withheld>"
	}
	return capped([]byte(*v), maxBytes)
}

func nameList(names []string) string {
	if len(names) == 0 {
		return "-"
	}
	return esc(strings.Join(names, ","))
}

func field(b *bufio.Writer, k, v string) {
	_, _ = b.WriteString(" " + k + "=")
	_, _ = b.WriteString(v)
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

// compactJSON writes raw without white space, and its text the same whether it
// comes from the table or from a file, which escapes some characters more.
func compactJSON(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "-"
	}
	v := jsontext.Value(bytes.Clone(raw))
	if err := v.Format(jsontext.AllowDuplicateNames(true)); err != nil {
		return esc(string(raw))
	}
	return esc(string(v))
}

// digest is "<n>B:sha256:<prefix>" for a content, "-" for NULL.
func digest(b []byte) string {
	if b == nil {
		return "-"
	}
	return strconv.Itoa(len(b)) + "B:sha256:" + fmt.Sprintf("%x", sha256.Sum256(b))[:hashPrefix]
}

// capped is the content escaped and cut at max bytes of the original, on a
// rune boundary where the cut falls inside a valid rune.
func capped(b []byte, maxBytes int) string { return cappedHead(b, len(b), maxBytes) }

// cappedHead is capped for a content of n bytes that begins with b, which is
// all of it or longer than maxBytes.
func cappedHead(b []byte, n, maxBytes int) string {
	if b == nil {
		return "<null>"
	}
	if n <= maxBytes {
		return EscapeTerminal(b)
	}
	cut := maxBytes
	for cut > 0 && cut > maxBytes-utf8.UTFMax && !utf8.RuneStart(b[cut]) {
		cut--
	}
	if !utf8.RuneStart(b[cut]) {
		cut = maxBytes
	}
	return EscapeTerminal(b[:cut]) + fmt.Sprintf(" [cut: %d of %d bytes]", cut, n)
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

// JSONEscaper writes JSON on to W with the characters EscapeTerminal escapes
// as \uNNNN: the same JSON, and nothing in it acts on a terminal.
type JSONEscaper struct {
	W    io.Writer
	part []byte // the start of a character whose end is still to come
}

func (e *JSONEscaper) Write(p []byte) (int, error) {
	b := append(e.part, p...)
	out := make([]byte, 0, len(b))
	for len(b) > 0 && utf8.FullRune(b) {
		r, size := utf8.DecodeRune(b)
		if r > ' ' && unsafeRune(r) {
			out = fmt.Appendf(out, `\u%04x`, r)
		} else {
			out = append(out, b[:size]...)
		}
		b = b[size:]
	}
	e.part = append([]byte(nil), b...)
	if _, err := e.W.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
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
