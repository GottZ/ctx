//go:build integration

// External test package: internal/testdb imports internal/store, which the
// package under test must not need.
package export_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/testdb"
)

// fixtureRow is one synthetic archive row. Nothing in it comes from a real
// call; the markers make a leak visible in any output.
type fixtureRow struct {
	ageMin      int
	pipeline    string
	callID      *string
	scopes      []string
	sensitivity *string
	status      *int
	request     []byte
	response    []byte // nil: NULL
	inputs      []byte // nil: NULL
}

const (
	callA = "01900000-0000-7000-8000-00000000000a"
	callB = "01900000-0000-7000-8000-00000000000b"
)

func sp(s string) *string { return &s }
func ip(i int) *int       { return &i }

func fixture() []fixtureRow {
	return []fixtureRow{
		{30, "guard-verdict", sp(callA), []string{"private"}, sp("personal"), ip(200),
			[]byte("{\"messages\":[{\"role\":\"user\",\"content\":\"MARKER-REQ-A \x1b[2J\nline two\"}]}"),
			[]byte(`{"choices":[{"message":{"content":"MARKER-RESP-A grüße"}}]}`),
			[]byte(`{"left":"MARKER-IN-A"}`)},
		{20, "dream", sp(callB), []string{"shared", "private"}, sp("public"), nil,
			[]byte(`{"messages":[{"role":"user","content":"MARKER-REQ-B"}]}`), nil, nil},
		{15, "guard-verdict", nil, []string{"private"}, sp("credentials"), ip(200),
			[]byte(`SECRET-CRED-REQ password=hunter2`), []byte(`SECRET-CRED-RESP`), []byte(`SECRET-CRED-IN`)},
		{10, "guard-verdict", nil, []string{"private"}, nil, ip(200),
			[]byte(`SECRET-NULL-REQ`), []byte(`SECRET-NULL-RESP`), nil},
		{5, "dream", nil, []string{"private"}, sp("mystery"), ip(500),
			[]byte(`SECRET-UNKNOWN-REQ`), nil, nil},
	}
}

// seed inserts the fixture, compressed with the recorder's encoder settings
// (internal/callarchive/record), and returns the rows by request marker.
func seed(t *testing.T, pool *pgxpool.Pool) []fixtureRow {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()
	z := func(b []byte) []byte {
		if b == nil {
			return nil
		}
		return enc.EncodeAll(b, nil)
	}
	rows := fixture()
	for _, r := range rows {
		reqZ, respZ, inZ := z(r.request), z(r.response), z(r.inputs)
		var respBytes *int
		if r.response != nil {
			respBytes = ip(len(r.response))
		}
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO context_call_archive
			   (created_at, call_id, attempt, pipeline, wire, path, backend_name, model, scopes, sensitivity,
			    status, request_z, request_bytes, response_z, response_bytes, response_complete,
			    inputs_z, decode, stored_bytes)
			 VALUES (now() - make_interval(mins => $1), $2::uuid, 0, $3, 'openai', '/v1/chat/completions',
			         'spark-chat', 'qwen', $4::text[], $5, $6, $7, $8, $9, $10, true, $11,
			         '{"thinking":"low"}'::jsonb, $12)`,
			r.ageMin, r.callID, r.pipeline, r.scopes, r.sensitivity, r.status,
			reqZ, len(r.request), respZ, respBytes, inZ, len(reqZ)+len(respZ)+len(inZ)); err != nil {
			t.Fatalf("insert %s/%d: %v", r.pipeline, r.ageMin, err)
		}
	}
	return rows
}

// readArchive decompresses a .ctxarc stream and splits it into header, rows
// and trailer, failing on any structural deviation. It reads the file the way
// a reader without internal/callarchive/arcfile does.
func readArchive(t *testing.T, data []byte) (header map[string]json.RawMessage, rows []map[string]json.RawMessage, trailer map[string]json.RawMessage, raw []byte) {
	t.Helper()
	dec, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(dec); err != nil {
		t.Fatalf("zstd stream: %v", err)
	}
	raw = buf.Bytes()
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var lines []map[string]json.RawMessage
	for sc.Scan() {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %d is not a JSON object: %v", len(lines)+1, err)
		}
		lines = append(lines, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(lines) < 2 {
		t.Fatalf("an archive has at least header and trailer, got %d lines", len(lines))
	}
	header, trailer = lines[0], lines[len(lines)-1]
	if string(header["format"]) != `"ctxarc"` || string(header["version"]) != `2` {
		t.Fatalf("header: %v", header)
	}
	if !strings.Contains(string(header["private"]), "do not share") {
		t.Fatalf("header without the private note: %s", header["private"])
	}
	if string(trailer["trailer"]) != `true` {
		t.Fatalf("last line is not the trailer: %v", trailer)
	}
	return header, lines[1 : len(lines)-1], trailer, raw
}

func counts(t *testing.T, trailer map[string]json.RawMessage) export.Counts {
	t.Helper()
	var c export.Counts
	if err := json.Unmarshal(trailer["counts"], &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func liveColumns(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT column_name FROM information_schema.columns WHERE table_name = 'context_call_archive'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	return cols
}

// content is one content field: text, or base64 under <key>_b64; nil for JSON
// null.
func content(t *testing.T, row map[string]json.RawMessage, key string) []byte {
	t.Helper()
	raw, isText := row[key]
	b64, isB64 := row[key+"_b64"]
	if isText == isB64 {
		t.Fatalf("row with text %v and base64 %v for %s", isText, isB64, key)
	}
	if isB64 {
		raw = b64
	}
	if string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	b := []byte(s)
	if isB64 {
		var err error
		if b, err = base64.StdEncoding.DecodeString(s); err != nil {
			t.Fatalf("%s: base64: %v", key, err)
		}
	}
	return b
}

func checkContent(t *testing.T, row map[string]json.RawMessage, key string, want []byte) {
	t.Helper()
	got := content(t, row, key)
	if !bytes.Equal(got, want) || (got == nil) != (want == nil) {
		t.Fatalf("%s: exported bytes differ from the inserted ones\n got: %q\nwant: %q", key, got, want)
	}
	shaRaw := string(row[key+"_sha256"])
	if want == nil {
		if shaRaw != "null" {
			t.Fatalf("%s_sha256 must be null for a NULL column, got %s", key, shaRaw)
		}
		return
	}
	sum := sha256.Sum256(want)
	if shaRaw != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Fatalf("%s_sha256 = %s, want %x", key, shaRaw, sum)
	}
}

func byRequest(t *testing.T, rows []map[string]json.RawMessage, fx []fixtureRow) map[int]map[string]json.RawMessage {
	t.Helper()
	out := map[int]map[string]json.RawMessage{}
	for _, row := range rows {
		req := content(t, row, "request")
		found := false
		for i, f := range fx {
			if bytes.Equal(req, f.request) {
				out[i] = row
				found = true
			}
		}
		if !found {
			t.Fatalf("exported a row that is not in the fixture: %q", req)
		}
	}
	return out
}

func TestExportCredentialsAndBytes(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	fx := seed(t, pool)

	t.Run("without -include-credentials: credentials, NULL and unknown stay out and are counted", func(t *testing.T) {
		var out bytes.Buffer
		sum, err := export.Export(ctx, pool, &out, export.Options{BatchSize: 1})
		if err != nil {
			t.Fatalf("export: %v", err)
		}
		if sum.Bytes != int64(out.Len()) {
			t.Fatalf("summary bytes %d != written %d", sum.Bytes, out.Len())
		}
		header, rows, trailer, raw := readArchive(t, out.Bytes())
		if bytes.Contains(raw, []byte("SECRET-")) || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString([]byte("SECRET")))) {
			t.Fatal("a credentials, NULL or unknown row reached the archive")
		}
		var filters export.Filters
		if err := json.Unmarshal(header["filters"], &filters); err != nil {
			t.Fatal(err)
		}
		if filters.IncludeCredentials || filters.Until.IsZero() {
			t.Fatalf("header filters: %+v", filters)
		}
		c := counts(t, trailer)
		want := export.Counts{Rows: 2, SkippedCredentials: 1, SkippedUnclassified: 2, Tenants: 1} // every fixture row is in a scope of the default tenant
		if c != want || sum.Counts != want {
			t.Fatalf("counts: trailer %+v, summary %+v, want %+v", c, sum.Counts, want)
		}
		if len(rows) != 2 {
			t.Fatalf("rows: %d", len(rows))
		}
		got := byRequest(t, rows, fx)
		for _, i := range []int{0, 1} {
			row, ok := got[i]
			if !ok {
				t.Fatalf("fixture row %d missing", i)
			}
			checkContent(t, row, "request", fx[i].request)
			checkContent(t, row, "response", fx[i].response)
			checkContent(t, row, "inputs", fx[i].inputs)
		}
		// oldest first
		if !bytes.Equal(content(t, rows[0], "request"), fx[0].request) {
			t.Fatal("export order is not oldest first")
		}
		// The field set: every live column but the three compressed ones,
		// plus the three contents and their hashes, the owners of the scopes
		// and the caller.
		var wantKeys []string
		for _, c := range liveColumns(t, pool) {
			switch c {
			case "request_z", "response_z", "inputs_z":
				continue
			}
			wantKeys = append(wantKeys, c)
		}
		wantKeys = append(wantKeys, "request", "request_sha256", "response", "response_sha256", "inputs", "inputs_sha256", "scope_tenants", "log")
		sort.Strings(wantKeys)
		keys := make([]string, 0, len(rows[0]))
		for k := range rows[0] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
			t.Fatalf("row field set != live schema\n got:  %v\n want: %v", keys, wantKeys)
		}
	})

	t.Run("with -include-credentials: every row, byte-equal", func(t *testing.T) {
		var out bytes.Buffer
		sum, err := export.Export(ctx, pool, &out, export.Options{IncludeCredentials: true, BatchSize: 2})
		if err != nil {
			t.Fatalf("export: %v", err)
		}
		_, rows, trailer, _ := readArchive(t, out.Bytes())
		c := counts(t, trailer)
		want := export.Counts{Rows: 5, IncludedCredentials: 3, Tenants: 1}
		if c != want || sum.Counts != want {
			t.Fatalf("counts: trailer %+v, summary %+v, want %+v", c, sum.Counts, want)
		}
		got := byRequest(t, rows, fx)
		if len(got) != len(fx) {
			t.Fatalf("rows: %d distinct of %d", len(got), len(fx))
		}
		for i, f := range fx {
			checkContent(t, got[i], "request", f.request)
			checkContent(t, got[i], "response", f.response)
			checkContent(t, got[i], "inputs", f.inputs)
		}
	})

	t.Run("filters", func(t *testing.T) {
		run := func(opts export.Options) ([]map[string]json.RawMessage, export.Counts) {
			t.Helper()
			var out bytes.Buffer
			if _, err := export.Export(ctx, pool, &out, opts); err != nil {
				t.Fatalf("export %+v: %v", opts, err)
			}
			_, rows, trailer, _ := readArchive(t, out.Bytes())
			return rows, counts(t, trailer)
		}
		rows, c := run(export.Options{Pipelines: []string{"dream"}})
		if len(rows) != 1 || c.SkippedUnclassified != 1 || c.SkippedCredentials != 0 {
			t.Fatalf("pipeline: rows=%d counts=%+v", len(rows), c)
		}
		rows, _ = run(export.Options{CallID: callA})
		if len(rows) != 1 || !bytes.Equal(content(t, rows[0], "request"), fx[0].request) {
			t.Fatalf("call: rows=%d", len(rows))
		}
		rows, c = run(export.Options{Limit: 1, IncludeCredentials: true})
		if len(rows) != 1 || !c.LimitReached || !bytes.Equal(content(t, rows[0], "request"), fx[0].request) {
			t.Fatalf("limit: rows=%d counts=%+v", len(rows), c)
		}
		rows, _ = run(export.Options{Until: time.Now().Add(-25 * time.Minute), IncludeCredentials: true})
		if len(rows) != 1 {
			t.Fatalf("until: rows=%d", len(rows))
		}
		rows, c = run(export.Options{Since: time.Now().Add(-25 * time.Minute)})
		if len(rows) != 1 || !bytes.Equal(content(t, rows[0], "request"), fx[1].request) || c.SkippedCredentials != 1 || c.SkippedUnclassified != 2 {
			t.Fatalf("since: rows=%d counts=%+v", len(rows), c)
		}
		var out bytes.Buffer
		if _, err := export.Export(ctx, pool, &out, export.Options{CallID: "not-a-uuid"}); !errors.Is(err, export.ErrCallID) {
			t.Fatalf("bad call id: %v", err)
		}
	})
}

// refusingWriter is a target with room for that many bytes (a full disk).
type refusingWriter int

var errRefused = errors.New("the target takes no byte more")

func (w *refusingWriter) Write(p []byte) (int, error) {
	n := min(len(p), int(*w))
	*w -= refusingWriter(n)
	if n < len(p) {
		return n, errRefused
	}
	return n, nil
}

// TestExportCountsWhatItWrote is #698 point 15: a row whose write failed is in
// no count of the summary. The header finds room; the row is larger than what
// the encoder buffers and does not compress, so the error comes back while
// the row is written.
func TestExportCountsWhatItWrote(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	big := make([]byte, 4<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (pipeline, scopes, sensitivity, request_z, stored_bytes)
	  VALUES ('dream', ARRAY['private'], 'credentials', $1, 1)`, enc.EncodeAll(big, nil)); err != nil {
		t.Fatal(err)
	}
	room := refusingWriter(64 << 10)
	sum, err := export.Export(ctx, pool, &room, export.Options{IncludeCredentials: true})
	if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "write row") {
		t.Fatalf("export onto a target that takes nothing: %v, want the row's write to fail", err)
	}
	if sum.Counts != (export.Counts{}) || sum.Bytes != 64<<10 {
		t.Errorf("counts %+v and %d bytes after no row was written, want none and the 64 KiB the target took", sum.Counts, sum.Bytes)
	}
	room = 100 // not even the header
	if sum, err = export.Export(ctx, pool, &room, export.Options{IncludeCredentials: true}); !errors.Is(err, errRefused) || sum.Bytes != 100 {
		t.Errorf("a target full within the header: %v, %d bytes, want the 100 it took", err, sum.Bytes)
	}
}

func TestShow(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	fx := seed(t, pool)

	t.Run("without -content: no content text, only lengths and hashes", func(t *testing.T) {
		var out bytes.Buffer
		sum, err := export.Show(ctx, pool, &out, export.Options{}, export.ShowOptions{})
		if err != nil {
			t.Fatalf("show: %v", err)
		}
		s := out.String()
		for _, marker := range []string{"MARKER-", "SECRET-", "grüße", "line two"} {
			if strings.Contains(s, marker) {
				t.Fatalf("show without -content printed content (%q):\n%s", marker, s)
			}
		}
		lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
		if len(lines) != 2 || sum.Counts.Rows != 2 || sum.Counts.SkippedCredentials != 1 || sum.Counts.SkippedUnclassified != 2 {
			t.Fatalf("lines=%d counts=%+v:\n%s", len(lines), sum.Counts, s)
		}
		// newest first: the dream row (20 min) before the guard row (30 min)
		if !strings.Contains(lines[0], "pipeline=dream") || !strings.Contains(lines[1], "pipeline=guard-verdict") {
			t.Fatalf("show order is not newest first:\n%s", s)
		}
		reqSum := sha256.Sum256(fx[0].request)
		wantDigest := "request=" + strconv.Itoa(len(fx[0].request)) + "B:sha256:" + hex.EncodeToString(reqSum[:])[:16]
		for _, part := range []string{wantDigest, "call=" + callA, "scopes=private", "sensitivity=personal",
			"backend=spark-chat", "model=qwen", "status=200", "attempt=0", "retry=false", `decode={"thinking":"low"}`} {
			if !strings.Contains(lines[1], part) {
				t.Fatalf("guard row misses %q:\n%s", part, lines[1])
			}
		}
		if !strings.Contains(lines[0], "response=-") || !strings.Contains(lines[0], "status=-") || !strings.Contains(lines[0], "scopes=shared,private") {
			t.Fatalf("dream row (NULL response and status, scopes as stored):\n%s", lines[0])
		}
	})

	t.Run("with -content: escaped, scoped, capped", func(t *testing.T) {
		var out bytes.Buffer
		if _, err := export.Show(ctx, pool, &out, export.Options{CallID: callA}, export.ShowOptions{Content: true}); err != nil {
			t.Fatalf("show: %v", err)
		}
		s := out.String()
		if strings.ContainsRune(s, 0x1b) {
			t.Fatalf("a raw ESC reached the output:\n%q", s)
		}
		for _, part := range []string{
			`scope=private request: `, `MARKER-REQ-A \x1b[2J\x0aline two`,
			`scope=private response: `, `MARKER-RESP-A grüße`,
			`scope=private inputs: {"left":"MARKER-IN-A"}`,
		} {
			if !strings.Contains(s, part) {
				t.Fatalf("content output misses %q:\n%s", part, s)
			}
		}
		if n := strings.Count(s, "\n"); n != 4 {
			t.Fatalf("one row line and three content lines, got %d lines:\n%s", n, s)
		}

		out.Reset()
		if _, err := export.Show(ctx, pool, &out, export.Options{CallID: callA}, export.ShowOptions{Content: true, ContentMax: 8}); err != nil {
			t.Fatalf("show: %v", err)
		}
		if !strings.Contains(out.String(), "[cut: 8 of ") || strings.Contains(out.String(), "MARKER-REQ-A") {
			t.Fatalf("-content-max did not cut:\n%s", out.String())
		}
	})

	t.Run("with -content and -include-credentials: credentials rows shown", func(t *testing.T) {
		var out bytes.Buffer
		sum, err := export.Show(ctx, pool, &out, export.Options{IncludeCredentials: true}, export.ShowOptions{Content: true})
		if err != nil {
			t.Fatalf("show: %v", err)
		}
		if sum.Counts.Rows != 5 || sum.Counts.IncludedCredentials != 3 || !strings.Contains(out.String(), "SECRET-CRED-REQ") {
			t.Fatalf("counts=%+v\n%s", sum.Counts, out.String())
		}
	})
}
