package arcfile

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Row is one row of the call archive.
type Row struct {
	// Columns is the row as a JSON object: every column but the three
	// compressed bodies. A reader finds here whatever a line carries that it
	// does not know.
	Columns json.RawMessage
	// Request, Response and Inputs are the bodies, decompressed; nil where
	// the column is NULL, empty where it is empty.
	Request, Response, Inputs []byte
	// ScopeTenants is the tenant that owns each entry of the column scopes,
	// in its order ("": none does); nil when nobody asked.
	ScopeTenants []string
	// Log is what the call's row in the LLM log says; nil when none is known.
	Log *Log

	// What the index is made of, read out of Columns on both ways.
	id                    uuid.UUID
	hasID                 bool
	createdAt             time.Time
	pipeline, sensitivity *string
	scopes                []string // "" for an entry without a name
	blockIDs              []uuid.UUID
	blockUnknown          bool // an entry of block_ids is null

	line []byte // of a row that was read
}

// Log is who made a call, from its row in context_llm_log ("": not this
// kind of caller).
type Log struct {
	APIKeyID, ConsumerID string
}

// ID is the row's id, CreatedAt its created_at.
func (r *Row) ID() string           { return r.id.String() }
func (r *Row) CreatedAt() time.Time { return r.createdAt }

// Line is the line of a row that was read, with its newline and every byte as
// the file has it.
func (r *Row) Line() []byte { return r.line }

// Names are the scopes of the row, "" for an entry without a name, and the
// blocks it shows; unknown: an entry of its block_ids is null.
func (r *Row) Names() (scopes []string, blocks []uuid.UUID, unknown bool) {
	return r.scopes, r.blockIDs, r.blockUnknown
}

// contents are the three bodies of a row by their name in a line.
var contents = [...]string{"request", "response", "inputs"}

func (r *Row) content(i int) *[]byte {
	return [...]*[]byte{&r.Request, &r.Response, &r.Inputs}[i]
}

// reserved are the names of a row line that are no column.
var reserved = func() map[string]bool {
	m := map[string]bool{"scope_tenants": true, "log": true, "trailer": true}
	for _, c := range contents {
		m[c], m[c+"_b64"], m[c+"_sha256"] = true, true, true
	}
	return m
}()

// meter bounds what is kept in memory for one purpose.
type meter struct{ limit, used int64 }

// entryBytes is what one entry of a Go map with a 16-byte key takes at the
// most, while the map grows (TestMeterCoversTheMaps measures it). Names are
// booked with their text on top.
const entryBytes = 96

func (m *meter) take(n int) error {
	if m.used += int64(n); m.used > m.limit {
		return fmt.Errorf("%w of %d bytes", ErrMemory, m.limit)
	}
	return nil
}

// column takes what the index needs from the column name; m bounds the
// scopes of the row.
func (r *Row) column(name string, value jsontext.Value, m *meter) (err error) {
	switch name {
	case "id":
		r.id, err = readID(value)
		r.hasID = err == nil
	case "created_at":
		var s *string
		if s, err = readText(value); err == nil && s != nil {
			r.createdAt, err = time.Parse(time.RFC3339Nano, *s)
		}
	case "pipeline":
		r.pipeline, err = readText(value)
	case "sensitivity":
		r.sensitivity, err = readText(value)
	case "scopes":
		err = eachElement(value, func(v jsontext.Value) error {
			s, err := readText(v)
			if err != nil {
				return err
			}
			if s == nil {
				s = new(string)
			}
			r.scopes = append(r.scopes, *s)
			return m.take(entryBytes + len(*s))
		})
	case "block_ids":
		err = eachElement(value, func(v jsontext.Value) error {
			if v.Kind() == 'n' {
				r.blockUnknown = true
				return nil
			}
			id, err := readID(v)
			r.blockIDs = append(r.blockIDs, id)
			return err
		})
	}
	return named(name, err)
}

// whole checks what every row has: the two columns of its key, and one owner
// per scope where owners are named.
func (r *Row) whole() error {
	switch {
	case !r.hasID:
		return errors.New("a row without an id")
	case r.createdAt.IsZero():
		return errors.New("a row without created_at")
	case r.ScopeTenants != nil && len(r.ScopeTenants) != len(r.scopes):
		return fmt.Errorf("scope_tenants has %d entries for %d scopes", len(r.ScopeTenants), len(r.scopes))
	}
	return nil
}

// parseID reads a uuid in the one spelling PostgreSQL writes. Another
// spelling would be a second name for the same row or block.
func parseID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id.String() != s {
		return uuid.UUID{}, fmt.Errorf("%.40q is no uuid in lower-case 8-4-4-4-12 form", s)
	}
	return id, nil
}

func readID(value jsontext.Value) (uuid.UUID, error) {
	s, err := readText(value)
	if err != nil {
		return uuid.UUID{}, err
	}
	if s == nil {
		return uuid.UUID{}, errors.New("null in place of a uuid")
	}
	return parseID(*s)
}

// readText is a JSON string, nil for null.
func readText(value jsontext.Value) (*string, error) {
	switch value.Kind() {
	case 'n':
		return nil, nil
	case '"':
		b, err := jsontext.AppendUnquote(nil, value)
		s := string(b)
		return &s, err
	}
	return nil, errors.New("neither text nor null")
}

func named(name string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// nestedNames: a second name in an object is looked for by eachMember, where
// it matters and within a meter; the decoder itself would keep every name of
// every nested object of a foreign line. The encoder takes what the decoder
// takes.
var nestedNames = jsontext.AllowDuplicateNames(true)

// eachMember hands every member of the one JSON object dec holds to fn; the
// value is valid until fn returns. Anything but one object is an error, and
// so is a name that stands there twice: two readers could come to different
// values.
func eachMember(dec *jsontext.Decoder, m *meter, fn func(name string, value jsontext.Value) error) error {
	if tok, err := dec.ReadToken(); err != nil {
		return noEOF(err)
	} else if tok.Kind() != '{' {
		return errors.New("not a JSON object")
	}
	seen := map[string]struct{}{}
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return noEOF(err)
		}
		name := tok.String()
		if _, twice := seen[name]; twice {
			return fmt.Errorf("the name %.40q stands there twice", name)
		}
		seen[name] = struct{}{}
		if err := m.take(entryBytes + len(name)); err != nil {
			return err
		}
		value, err := dec.ReadValue()
		if err != nil {
			return noEOF(err)
		}
		if err := fn(name, value); err != nil {
			return err
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return noEOF(err)
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return errors.New("text behind the JSON object")
	}
	return nil
}

// eachElement hands every element of the JSON array value to fn; null is an
// array without one.
func eachElement(value jsontext.Value, fn func(jsontext.Value) error) error {
	if value.Kind() == 'n' {
		return nil
	}
	if value.Kind() != '[' {
		return errors.New("neither an array nor null")
	}
	dec := jsontext.NewDecoder(bytes.NewBuffer(value), nestedNames)
	if _, err := dec.ReadToken(); err != nil {
		return noEOF(err)
	}
	for dec.PeekKind() != ']' {
		v, err := dec.ReadValue()
		if err != nil {
			return noEOF(err)
		}
		if err := fn(v); err != nil {
			return err
		}
	}
	return nil
}

// noEOF keeps an end inside a value from reading as the end of the file.
func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// lineWriter writes one row line and books it as the reader will: a row it
// takes is one the reader takes.
type lineWriter struct {
	*jsontext.Encoder
	m *meter
}

func (w lineWriter) name(n string) error {
	return errors.Join(w.m.take(entryBytes+len(n)), w.WriteToken(jsontext.String(n)))
}

// id writes a uuid, null for "".
func (w lineWriter) id(s string) error {
	if s == "" {
		return w.WriteToken(jsontext.Null)
	}
	if _, err := parseID(s); err != nil {
		return err
	}
	return w.WriteToken(jsontext.String(s))
}

// appendLine writes r as one line, with its newline, to buf, and reads the
// row's own fields on the way.
func (r *Row) appendLine(buf *bytes.Buffer, limit int64) error {
	// The encoder refuses text that is not valid UTF-8; eachMember refuses a
	// name twice. U+2028 and U+2029 are escaped: some readers of JSON lines
	// end a line at them.
	m := &meter{limit: limit}
	w := lineWriter{jsontext.NewEncoder(buf, jsontext.EscapeForJS(true), nestedNames), m}
	if err := w.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	r.hasID, r.createdAt, r.pipeline, r.sensitivity = false, time.Time{}, nil, nil
	r.scopes, r.blockIDs, r.blockUnknown = nil, nil, false
	// eachMember books the names of the columns.
	if err := eachMember(jsontext.NewDecoder(bytes.NewReader(r.Columns), nestedNames), m, func(name string, value jsontext.Value) error {
		if reserved[name] {
			return fmt.Errorf("the table has a column %q, a name the format uses itself", name)
		}
		if err := r.column(name, value, m); err != nil {
			return err
		}
		if err := w.WriteToken(jsontext.String(name)); err != nil {
			return err
		}
		return w.WriteValue(value)
	}); err != nil {
		return fmt.Errorf("columns: %w", err)
	}
	if err := r.whole(); err != nil {
		return err
	}
	if r.ScopeTenants != nil {
		if err := errors.Join(w.name("scope_tenants"), w.WriteToken(jsontext.BeginArray)); err != nil {
			return err
		}
		for _, o := range r.ScopeTenants {
			if err := errors.Join(m.take(entryBytes), w.id(o)); err != nil {
				return fmt.Errorf("scope_tenants: %w", err)
			}
		}
		if err := w.WriteToken(jsontext.EndArray); err != nil {
			return err
		}
	}
	if err := w.log(r.Log); err != nil {
		return fmt.Errorf("log: %w", err)
	}
	for i, name := range contents {
		if err := w.content(name, *r.content(i)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return w.WriteToken(jsontext.EndObject)
}

func (w lineWriter) log(l *Log) error {
	if err := w.name("log"); err != nil {
		return err
	}
	if l == nil {
		return w.WriteToken(jsontext.Null)
	}
	return errors.Join(w.WriteToken(jsontext.BeginObject), w.name("api_key_id"), w.id(l.APIKeyID),
		w.name("consumer_id"), w.id(l.ConsumerID), w.WriteToken(jsontext.EndObject))
}

// content writes one body and its digest.
func (w lineWriter) content(name string, b []byte) error {
	key, body, digest := name, jsontext.Null, jsontext.Null
	if b != nil {
		digest = jsontext.String(sha256Hex(b))
		if utf8.Valid(b) {
			body = jsontext.String(string(b))
		} else {
			key, body = name+"_b64", jsontext.String(base64.StdEncoding.EncodeToString(b))
		}
	}
	return errors.Join(w.name(key), w.WriteToken(body), w.name(name+"_sha256"), w.WriteToken(digest))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// rowParser reads row lines. The row it returns is valid until the next one:
// it keeps the buffers.
type rowParser struct {
	version int
	limit   int64
	row     Row
	cols    []byte
	bodies  [len(contents)][]byte
}

// parse reads line as a row and checks every digest it carries.
func (p *rowParser) parse(line []byte) (*Row, error) {
	p.row = Row{}
	p.cols = append(p.cols[:0], '{')
	var seen [len(contents)]bool
	var digests [len(contents)]*string
	m := &meter{limit: p.limit}
	if err := eachMember(jsontext.NewDecoder(bytes.NewBuffer(line), nestedNames), m, func(name string, value jsontext.Value) error {
		for i, c := range contents {
			switch {
			case name == c || (name == c+"_b64" && p.version >= 2):
				if seen[i] {
					return fmt.Errorf("%s stands there as text and as base64", c)
				}
				seen[i] = true
				return named(name, p.body(i, value, name != c || p.version < 2))
			case name == c+"_sha256":
				var err error
				digests[i], err = readText(value)
				return named(name, err)
			}
		}
		switch {
		case p.version >= 2 && name == "scope_tenants":
			return named(name, p.scopeTenants(value, m))
		case p.version >= 2 && name == "log":
			return named(name, p.log(value, m))
		case name == "trailer":
			return errors.New("a row line with the member trailer")
		}
		if len(p.cols) > 1 {
			p.cols = append(p.cols, ',')
		}
		var err error
		if p.cols, err = jsontext.AppendQuote(p.cols, name); err != nil {
			return err
		}
		p.cols = append(append(p.cols, ':'), value...)
		return p.row.column(name, value, m)
	}); err != nil {
		return nil, err
	}
	p.cols = append(p.cols, '}')
	p.row.Columns = p.cols
	for i, c := range contents {
		if !seen[i] {
			return nil, fmt.Errorf("a row without %s", c)
		}
		if err := checkDigest(*p.row.content(i), digests[i]); err != nil {
			return nil, named(c, err)
		}
	}
	return &p.row, p.row.whole()
}

// body decodes one body into the parser's buffer for it; nil for null.
func (p *rowParser) body(i int, value jsontext.Value, encoded bool) error {
	if value.Kind() == 'n' && (!encoded || p.version < 2) {
		return nil
	}
	if value.Kind() != '"' {
		return errors.New("no text")
	}
	b, err := jsontext.AppendUnquote(slices.Grow(p.bodies[i][:0], len(value)), value)
	if err != nil {
		return err
	}
	p.bodies[i] = b
	if encoded {
		if b, err = base64.StdEncoding.Strict().AppendDecode(make([]byte, 0, base64.StdEncoding.DecodedLen(len(b))), b); err != nil {
			return err
		}
	}
	*p.row.content(i) = b
	return nil
}

func (p *rowParser) scopeTenants(value jsontext.Value, m *meter) error {
	if value.Kind() == 'n' {
		return nil
	}
	p.row.ScopeTenants = []string{}
	return eachElement(value, func(v jsontext.Value) error {
		s, err := readOptionalID(v)
		p.row.ScopeTenants = append(p.row.ScopeTenants, s)
		return errors.Join(err, m.take(entryBytes))
	})
}

func (p *rowParser) log(value jsontext.Value, m *meter) error {
	if value.Kind() == 'n' {
		return nil
	}
	l := &Log{}
	p.row.Log = l
	said := 0
	if err := eachMember(jsontext.NewDecoder(bytes.NewBuffer(value), nestedNames), m, func(name string, v jsontext.Value) (err error) {
		switch name {
		case "api_key_id":
			said++
			l.APIKeyID, err = readOptionalID(v)
		case "consumer_id":
			said++
			l.ConsumerID, err = readOptionalID(v)
		}
		return named(name, err)
	}); err != nil {
		return err
	}
	if said != 2 {
		// Taken for a null it would say: neither made the call.
		return errors.New("does not say both api_key_id and consumer_id")
	}
	return nil
}

// readOptionalID is a uuid as text, "" for null.
func readOptionalID(value jsontext.Value) (string, error) {
	if value.Kind() == 'n' {
		return "", nil
	}
	id, err := readID(value)
	return id.String(), err
}

func checkDigest(b []byte, digest *string) error {
	switch {
	case b == nil && digest == nil:
		return nil
	case b == nil || digest == nil:
		return errors.New("a body without a digest, or a digest without a body")
	case sha256Hex(b) != *digest:
		return errors.New("the bytes do not have the SHA-256 the line gives")
	}
	return nil
}
