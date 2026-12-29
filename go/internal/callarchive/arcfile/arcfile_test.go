package arcfile

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	tenantA = "01900000-0000-7000-8000-0000000000a1"
	tenantB = "01900000-0000-7000-8000-0000000000a2"
	key1    = "01900000-0000-7000-8000-0000000000c1"
	cons1   = "01900000-0000-7000-8000-0000000000d1"
	block1  = "01900000-0000-7000-8000-0000000000b1"
	block2  = "01900000-0000-7000-8000-0000000000b2"
)

func rowID(i int) string { return fmt.Sprintf("01900000-0000-7000-8000-%012x", i) }

// columnsOf is a row's columns as to_jsonb renders them; the nulls and the
// number no float64 holds have to come back as they are.
func columnsOf(i int, pipeline, scopes, blocks, sensitivity string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"id":%q,"model":null,"scopes":%s,"decode":{"big":12345678901234567890.1230,"t":"\u2028ü"},"pipeline":%q,"block_ids":%s,"created_at":%q,"sensitivity":%s}`,
		rowID(i), scopes, pipeline, blocks, time.Date(2026, 12, 1, 10, 0, i, 1000, time.UTC).Format(time.RFC3339Nano), sensitivity))
}

// allBytes holds every byte value, so it is not valid UTF-8.
var allBytes = func() []byte {
	b := make([]byte, 256)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}()

func testRows() []*Row {
	return []*Row{
		{Columns: columnsOf(1, "guard-verdict", `["a"]`, `["`+block2+`","`+block1+`"]`, `"personal"`),
			Request: []byte("NUL \x00, U+2028 \u2028, U+2029 \u2029, U+FFFD \ufffd, \x7f \x1b[2J \\ \" \r\n\t </script> 🙂"), Response: allBytes, Inputs: []byte{},
			ScopeTenants: []string{tenantA}, Log: &Log{APIKeyID: key1}},
		{Columns: columnsOf(2, "dream-eval", `["a","b"]`, `null`, `null`),
			Request: []byte("\xed\xa0\x80 a surrogate half is no UTF-8"), Response: nil, Inputs: []byte("x"),
			ScopeTenants: []string{tenantA, tenantB}, Log: &Log{ConsumerID: cons1}},
		{Columns: columnsOf(3, "dream-eval", `["b","gone"]`, `["`+block1+`"]`, `"credentials"`),
			Request: []byte("cut in a rune \xc3"), Response: []byte("\n"), Inputs: nil,
			ScopeTenants: []string{tenantB, ""}, Log: &Log{}},
		{Columns: columnsOf(4, "dream-eval", `["b"]`, `[]`, `"credentials"`), Request: []byte("{}")},
	}
}

// smallWindow keeps the tests that read a file hundreds of times quick.
var smallWindow = WriterOptions{WindowBytes: 1 << 20}

func pack(t testing.TB, rows []*Row, o WriterOptions) ([]byte, *Index) {
	t.Helper()
	var out bytes.Buffer
	end := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	w, err := NewWriter(&out, Header{Archive: &Archive{ID: rowID(0xfff), RangeEnd: &end, Part: 1, Generation: 1}, CtxVersion: "v0", Migration: 215}, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if err := w.Write(r); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := w.Close(map[string]int{"rows": len(rows)})
	if err != nil {
		t.Fatal(err)
	}
	if idx.File.Bytes != int64(out.Len()) {
		t.Fatalf("the index says %d bytes, written %d", idx.File.Bytes, out.Len())
	}
	return out.Bytes(), idx
}

func unpack(t testing.TB, data []byte) string {
	t.Helper()
	dec, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	b, err := io.ReadAll(dec)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func verify(data []byte) error {
	_, err := Read(bytes.NewReader(data), ReaderOptions{}, nil)
	return err
}

func TestRoundTrip(t *testing.T) {
	rows := testRows()
	data, _ := pack(t, rows, WriterOptions{})
	i := 0
	if _, err := Read(bytes.NewReader(data), ReaderOptions{}, func(got *Row) error {
		want := rows[i]
		i++
		for c, name := range contents {
			g, w := *got.content(c), *want.content(c)
			if !bytes.Equal(g, w) || (g == nil) != (w == nil) {
				t.Errorf("row %d: %s = %q (nil %v), want %q (nil %v)", i, name, g, g == nil, w, w == nil)
			}
		}
		// to_jsonb's text, but for the escapes: the number keeps its digits.
		if g, w := string(got.Columns), strings.ReplaceAll(string(want.Columns), "\u2028", `\u2028`); g != w {
			t.Errorf("row %d: columns\n got %s\nwant %s", i, g, w)
		}
		if got.ID() != rowID(i) || got.CreatedAt().Second() != i || !reflect.DeepEqual(got.ScopeTenants, want.ScopeTenants) || !reflect.DeepEqual(got.Log, want.Log) {
			t.Errorf("row %d: id %s at %s, tenants %q, log %+v", i, got.ID(), got.CreatedAt(), got.ScopeTenants, got.Log)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if i != len(rows) {
		t.Fatalf("%d rows came back, want %d", i, len(rows))
	}
	text := unpack(t, data)
	if n := strings.Count(text, "\n"); n != len(rows)+2 {
		t.Errorf("%d lines, want one per row, the header and the trailer", n)
	}
	if strings.ContainsAny(text, "\u2028\u2029\x00") {
		t.Error("a line holds a raw U+2028, U+2029 or NUL")
	}
	for _, part := range []string{`"limits":{"window_bytes":134217728,"line_bytes":1073741824}`, `"response_b64":"AAEC`, `"inputs":""`, `"response":null,"response_sha256":null`, `</script> 🙂`} {
		if !strings.Contains(text, part) {
			t.Errorf("the text misses %s", part)
		}
	}
}

// TestIndex: the index of a file is the index of its rows, and it says what
// they say.
func TestIndex(t *testing.T) {
	data, written := pack(t, testRows(), WriterOptions{})
	read, err := Read(bytes.NewReader(data), ReaderOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(read, written) {
		t.Fatalf("index of the file\n%+v\nindex of the rows\n%+v", read, written)
	}
	var text bytes.Buffer
	if err := read.WriteJSON(&text); err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(text.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"format": `"ctxidx"`, "version": `1`, "ctx_version": `"v0"`, "migration": `215`, "rows": `4`,
		"archive":   `{"id":"` + rowID(0xfff) + `","range_start":null,"range_end":"2026-12-02T00:00:00Z","part":1,"generation":1}`,
		"first_row": `"2026-12-01T10:00:01.000001Z"`, "last_row": `"2026-12-01T10:00:04.000001Z"`,
		"scopes": `[{"scope":"a","tenant_id":"` + tenantA + `","rows":2},{"scope":"b","tenant_id":null,"rows":1},` +
			`{"scope":"b","tenant_id":"` + tenantB + `","rows":2},{"scope":"gone","tenant_id":null,"rows":1}]`,
		"tenants":       `{"` + tenantA + `":2,"` + tenantB + `":2}`,
		"pipelines":     `{"dream-eval":3,"guard-verdict":1}`,
		"sensitivities": `{"credentials":2,"personal":1}`,
		"api_keys":      `{"` + key1 + `":1}`, "consumers": `{"` + cons1 + `":1}`,
		"block_ids":          `["` + block1 + `","` + block2 + `"]`,
		"rows_without_scope": `0`, "rows_without_tenant": `2`, "rows_without_pipeline": `0`, "rows_without_sensitivity": `1`,
		"rows_without_block_ids": `2`, "rows_without_log": `1`, "rows_without_caller": `1`,
	} {
		if string(got[name]) != want {
			t.Errorf("%s = %s, want %s", name, got[name], want)
		}
	}

	// The index file: one line in one zstd frame.
	var file bytes.Buffer
	if err := read.WriteFile(&file); err != nil {
		t.Fatal(err)
	}
	if got := unpack(t, file.Bytes()); got != text.String() || strings.Count(got, "\n") != 1 {
		t.Errorf("the index file holds %s", got)
	}
}

// TestIndexOfRowsInAnyOrder: first_row and last_row are the lowest and the
// highest created_at wherever they stand, and a scope whose owner changes has
// an entry per owner.
func TestIndexOfRowsInAnyOrder(t *testing.T) {
	var rows []*Row
	for i, owner := range []string{tenantA, tenantB, tenantA, tenantB} {
		rows = append(rows, &Row{Columns: columnsOf([]int{5, 2, 9, 7}[i], "p", `["s","s"]`, `null`, `null`), ScopeTenants: []string{owner, owner}})
	}
	data, _ := pack(t, rows, smallWindow)
	idx, err := Read(bytes.NewReader(data), ReaderOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if idx.FirstRow.Second() != 2 || idx.LastRow.Second() != 9 {
		t.Errorf("from %s to %s", idx.FirstRow, idx.LastRow)
	}
	a, b := tenantA, tenantB
	if want := []ScopeRows{{"s", &a, 2}, {"s", &b, 2}}; !reflect.DeepEqual(idx.Scopes, want) {
		t.Errorf("scopes %+v", idx.Scopes)
	}
}

// TestFrames: a new frame begins with every tenant group and after
// FrameBytes, and each is a zstd file of its own whose rows the index counts.
func TestFrames(t *testing.T) {
	var rows []*Row
	for i := range 9 {
		r := &Row{Columns: columnsOf(i+1, "p", `["a"]`, `null`, `null`), Request: bytes.Repeat([]byte("x"), 1000), ScopeTenants: []string{tenantA}}
		if i >= 5 {
			r.ScopeTenants = []string{""}
		}
		rows = append(rows, r)
	}
	// Two rows reach 2500 bytes of text.
	data, idx := pack(t, rows, WriterOptions{WindowBytes: 1 << 20, FrameBytes: 2500})
	var got []string
	for _, f := range idx.Frames {
		text := unpack(t, data[f.Offset:f.Offset+f.Bytes])
		if int64(len(text)) != f.PlainBytes || int64(strings.Count(text, "\n")) != f.Rows {
			t.Errorf("frame at %d: %d bytes, %d lines of text, the index says %+v", f.Offset, len(text), strings.Count(text, "\n"), f)
		}
		got = append(got, fmt.Sprint(f.Rows, f.Tenants, f.RowsWithoutTenant))
	}
	want := []string{"2 [" + tenantA + "] 0", "2 [" + tenantA + "] 0", "1 [" + tenantA + "] 0", "2 [] 2", "2 [] 2"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("frames %q, want %q", got, want)
	}
	if err := verify(data); err != nil {
		t.Error(err)
	}
}

// TestEveryFlippedBitIsReported: 200 bits anywhere, every bit of the first
// frame's header and of the seal's, and one in each byte behind it. A zstd
// frame header has a bit no decoder looks at; the seal covers it.
func TestEveryFlippedBitIsReported(t *testing.T) {
	rng := rand.New(rand.NewPCG(698, 1))
	rows := testRows()
	for i := range 20 {
		body := make([]byte, 2000)
		for j := range body {
			body[j] = byte(rng.IntN(256))
		}
		rows = append(rows, &Row{Columns: columnsOf(100+i, "p", `["a"]`, `null`, `null`), Request: body, Response: []byte(hex.EncodeToString(body))})
	}
	data, _ := pack(t, rows, smallWindow)
	if err := verify(data); err != nil {
		t.Fatal(err)
	}
	var bits []int
	for range 200 {
		bits = append(bits, rng.IntN(8*len(data)))
	}
	for i := range 8 * 8 {
		bits = append(bits, i, 8*(len(data)-sealBytes)+i)
	}
	for i := len(data) - sealBytes + 8; i < len(data); i++ {
		bits = append(bits, 8*i+i%8)
	}
	for _, bit := range bits {
		bad := bytes.Clone(data)
		bad[bit/8] ^= 1 << (bit % 8)
		if err := verify(bad); err == nil {
			t.Errorf("bit %d of byte %d (of %d) flipped: not reported", bit%8, bit/8, len(data))
		}
	}
}

// TestCutFileIsReported: at every frame boundary, one byte beside it, and
// anywhere in the seal.
func TestCutFileIsReported(t *testing.T) {
	data, idx := pack(t, testRows(), smallWindow)
	cuts := []int64{0, 1, idx.Frames[0].Offset}
	for _, f := range idx.Frames {
		cuts = append(cuts, f.Offset+1, f.Offset+f.Bytes-1, f.Offset+f.Bytes)
	}
	for i := int64(len(data) - sealBytes - 1); i < int64(len(data)); i++ {
		cuts = append(cuts, i)
	}
	if n := len(idx.Frames); n != 4 {
		t.Fatalf("%d frames, want one per row of the fixture", n)
	}
	for _, n := range cuts {
		if err := verify(data[:n]); err == nil {
			t.Errorf("cut after %d of %d bytes: not reported", n, len(data))
		} else if n > 1 && !errors.Is(err, ErrDamaged) {
			t.Errorf("cut after %d of %d bytes: %v, want ErrDamaged", n, len(data), err)
		}
	}
}

// TestZstdProgramReadsIt: the zstd program opens a file without a switch,
// skips the seal and gives the lines. A frame of one block carries no window,
// so the row is larger than a block.
func TestZstdProgramReadsIt(t *testing.T) {
	prog, err := exec.LookPath("zstd")
	if err != nil {
		t.Skip("no zstd program on this host")
	}
	rng := rand.New(rand.NewPCG(698, 2))
	big := make([]byte, 1<<20)
	for i := range big {
		big[i] = byte('a' + rng.IntN(20))
	}
	rows := append(testRows(), &Row{Columns: columnsOf(9, "p", `["a"]`, `null`, `null`), Request: big})
	data, _ := pack(t, rows, WriterOptions{})
	cmd := exec.Command(prog, "-dc")
	cmd.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("zstd -dc: %v: %s", err, stderr.String())
	}
	if string(out) != unpack(t, data) {
		t.Fatal("zstd -dc gives other text")
	}
}

// TestReadsVersion1 reads testdata/v1-export.zst, which the writer of
// version 1 wrote: export.Export at d33e2517 over three synthetic rows, with
// IncludeCredentials.
func TestReadsVersion1(t *testing.T) {
	data, err := os.ReadFile("testdata/v1-export.zst")
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ request, response, inputs []byte }{
		{[]byte("{\"messages\":[\"grüße\\n\"]}\x00\u2028\n\x1b[2J"), []byte("\xff\xfe not UTF-8 \x00"), []byte(`{"left":"a"}`)},
		{[]byte("x"), []byte{}, nil},
		{[]byte("\\ \" \x7f \u2029 \ufffd"), nil, []byte("{}")},
	}
	i := 0
	idx, err := Read(bytes.NewReader(data), ReaderOptions{}, func(r *Row) error {
		w := want[i]
		i++
		for c, b := range [][]byte{w.request, w.response, w.inputs} {
			if g := *r.content(c); !bytes.Equal(g, b) || (g == nil) != (b == nil) {
				t.Errorf("row %d: %s = %q, want %q", i, contents[c], g, b)
			}
		}
		if r.ID() != rowID(i) || !bytes.Contains(r.Columns, []byte(`"decode":{"big":12345678901234567890.123}`)) || !bytes.Contains(r.Columns, []byte(`"request_key":"\\x00ff"`)) {
			t.Errorf("row %d: %s", i, r.Columns)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if i != 3 || idx.File.Version != 1 || idx.Rows != 3 || idx.RowsWithoutLog != 3 || idx.RowsWithoutTenant != 3 ||
		len(idx.BlockIDs) != 2 || idx.File.Bytes != int64(len(data)) || !bytes.Contains(idx.Filters, []byte(`"oldest first"`)) {
		t.Errorf("index %+v", idx)
	}
	for _, n := range []int{len(data) - 1, len(data) / 2} {
		if err := verify(data[:n]); !errors.Is(err, ErrDamaged) {
			t.Errorf("cut after %d of %d bytes: %v", n, len(data), err)
		}
	}
	if err := verify(append(bytes.Clone(data), data...)); !errors.Is(err, ErrDamaged) {
		t.Errorf("the file twice in one: %v", err)
	}
}

// forger compresses the frames of forge.
var forger = func() *zstd.Encoder {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithZeroFrames(true))
	if err != nil {
		panic(err)
	}
	return enc
}()

// forge makes a file out of frames of lines, valid zstd whatever the lines
// say.
func forge(sealed bool, frames ...string) []byte {
	var out []byte
	for _, f := range frames {
		out = forger.EncodeAll([]byte(f), out)
	}
	if sealed {
		return resealed(out)
	}
	return out
}

func resealed(data []byte) []byte {
	s := newFrameSource(nil, 0)
	s.took(data)
	return append(bytes.Clone(data), seal(s.sum.Sum(nil))...)
}

const (
	head2   = `{"format":"ctxarc","version":2}` + "\n"
	noBody  = `,"request":null,"request_sha256":null,"response":null,"response_sha256":null,"inputs":null,"inputs_sha256":null}` + "\n"
	keyOf1  = `{"id":"01900000-0000-7000-8000-000000000001","created_at":"2026-12-01T10:00:00Z"`
	line1   = keyOf1 + noBody
	xDigest = `2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881` // SHA-256 of "x"
)

// tail is the trailer of a file with the rows 1..n.
func tail(n int) string {
	ix := newIndexer(DefaultMemory)
	for i := range n {
		ix.rowIDs.Write([]byte(rowID(i+1) + "\n"))
	}
	return fmt.Sprintf(`{"trailer":true,"rows":%d,"row_ids_sha256":"%x"}`+"\n", n, ix.rowIDs.Sum(nil))
}

func TestRefusals(t *testing.T) {
	good := forge(true, head2, line1, tail(1))
	if err := verify(good); err != nil {
		t.Fatalf("the smallest file: %v", err)
	}
	row := func(members string) []byte { return forge(true, head2, keyOf1+members+noBody, tail(1)) }
	body := func(members string) []byte {
		return forge(true, head2, keyOf1+members+strings.Replace(noBody, `,"request":null,"request_sha256":null`, "", 1), tail(1))
	}
	archive := func(members string) string { return `{"format":"ctxarc","version":2,"archive":{` + members + "}}\n" }
	if err := verify(forge(true, archive(`"id":"`+rowID(9)+`","part":1,"generation":1,"range_start":"2026-12-01T10:00:00Z","range_end":"2026-12-01T10:00:00.000001Z"`), line1, tail(1))); err != nil {
		t.Errorf("a row at the start of the range: %v", err)
	}
	unsealed := good[:len(good)-sealBytes]
	skip := append(append([]byte{0x50, 0x2a, 0x4d, 0x18, 1, 0, 0, 0}, 'x'), unsealed...)
	// A frame of zero bytes with its checksum, which no encoder here writes.
	empty := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x24, 0, 1, 0, 0, 0x99, 0xe9, 0xd8, 0x51}
	var noSum []byte
	{
		var out bytes.Buffer
		enc, _ := zstd.NewWriter(&out, zstd.WithEncoderCRC(false))
		_, _ = io.WriteString(enc, head2)
		_ = enc.Close()
		noSum = append(out.Bytes(), forge(false, line1, tail(1))...)
	}
	var wide bytes.Buffer
	{
		enc, err := zstd.NewWriter(&wide, zstd.WithWindowSize(2*MaxWindow), zstd.WithEncoderConcurrency(1))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(enc, head2[:len(head2)-2]+`,"x":"`+strings.Repeat("x", 1<<20)+`"}`+"\n")
		_ = enc.Close()
	}
	for _, c := range []struct {
		name string
		data []byte
		is   error
		says string
	}{
		{"nothing", nil, ErrFormat, "empty"},
		{"no zstd", []byte("PK\x03\x04 something else"), ErrFormat, ""},
		{"zstd, but another file", forge(false, "hello\n"), ErrFormat, "no header"},
		{"another JSON file", forge(false, `{"version":2}`+"\n"), ErrFormat, "no header"},
		{"a later version", forge(true, `{"format":"ctxarc","version":3}`+"\n", line1, tail(1)), ErrFormat, "version 3, this program reads 1 to 2"},
		{"a header with a name twice", forge(true, `{"format":"ctxarc","version":2,"version":2}`+"\n", line1, tail(1)), ErrFormat, ""},
		{"no trailer", forge(true, head2, line1), ErrDamaged, "a seal that is not at the end"},
		{"no trailer and no seal", forge(false, head2, line1), ErrDamaged, "without its trailer"},
		{"no seal", unsealed, ErrDamaged, "without its seal"},
		{"the seal of another file", append(bytes.Clone(unsealed), seal(make([]byte, 32))...), ErrDamaged, "SHA-256 of the seal"},
		{"a row more than the trailer counts", forge(true, head2, line1, tail(0)), ErrDamaged, "counts 0 rows, the file holds 1"},
		{"a row less than the trailer counts", forge(true, head2, line1, tail(2)), ErrDamaged, "counts 2 rows, the file holds 1"},
		{"counts that say another number", forge(true, head2, line1, strings.Replace(tail(1), "}", `,"counts":{"rows":2}}`, 1)), ErrDamaged, "counts 2 rows"},
		{"a trailer without rows", forge(true, head2, line1, `{"trailer":true}`+"\n"), ErrDamaged, "without the number of rows"},
		{"a trailer that looks like a row", forge(true, head2, line1, strings.Replace(tail(1), "}", `,"id":"`+rowID(2)+`"}`, 1)), ErrDamaged, "the id of a row"},
		{"a header that looks like a row", forge(true, strings.Replace(head2, "}", `,"id":"`+rowID(2)+`"}`, 1), line1, tail(1)), ErrDamaged, "the id of a row"},
		{"other ids than the trailer's", forge(true, head2, strings.Replace(line1, "000001", "000002", 1), tail(1)), ErrDamaged, "ids of the rows"},
		{"one id twice", forge(true, head2, line1+line1, tail(1)), ErrDamaged, "stands in the file twice"},
		{"one id twice in two frames", forge(true, head2, line1, line1, tail(1)), ErrDamaged, "stands in the file twice"},
		{"data behind the seal", append(bytes.Clone(good), 'x'), ErrDamaged, "behind the seal"},
		{"a frame behind the seal", append(bytes.Clone(good), forge(false, line1)...), ErrDamaged, "behind the seal"},
		{"a second seal", append(bytes.Clone(good), good[len(good)-sealBytes:]...), ErrDamaged, "behind the seal"},
		{"a frame behind the trailer", forge(true, head2, line1, tail(1), line1), ErrDamaged, "behind the trailer"},
		{"rows behind the header", forge(true, head2+line1, tail(1)), ErrDamaged, "in the same frame"},
		{"a trailer among rows", forge(true, head2, line1+tail(1)), ErrDamaged, "a trailer in a frame of rows"},
		{"a second header", forge(true, head2, head2, tail(0)), ErrDamaged, "a row without"},
		{"an empty frame", resealed(append(append(forge(false, head2), empty...), forge(false, line1, tail(1))...)), ErrDamaged, "a frame without a line"},
		{"an empty line", forge(true, head2, "\n"+line1, tail(1)), ErrDamaged, ""},
		{"a frame that ends within a line", forge(true, head2, line1[:50], line1[50:], tail(1)), ErrDamaged, "ends within a line"},
		{"a skippable frame", resealed(skip), ErrFormat, "skippable"},
		{"a skippable frame between", resealed(append(forge(false, head2), skip...)), ErrDamaged, "skippable"},
		{"a frame without a checksum", resealed(noSum), ErrFormat, "without a checksum"},
		{"a window past the format's", resealed(append(wide.Bytes(), forge(false, line1, tail(1))...)), ErrFormat, "a window of"},
		{"a line past the header's limit", forge(true, `{"format":"ctxarc","version":2,"limits":{"window_bytes":1048576,"line_bytes":100}}`+"\n", line1, tail(1)), ErrDamaged, "the 100 bytes the header allows"},

		{"a window past the header's limit", append(forge(false, `{"format":"ctxarc","version":2,"limits":{"window_bytes":1024,"line_bytes":100000}}`+"\n"), forge(false, strings.Replace(line1, "}", `,"x":"`+strings.Repeat("x", 2000)+`"}`, 1), tail(1))...), ErrDamaged, "a window of"},
		{"a header past its own line limit", forge(true, `{"format":"ctxarc","version":2,"limits":{"window_bytes":1048576,"line_bytes":20}}`+"\n", tail(0)), ErrDamaged, "over the limits it gives"},
		{"a header past its own window", forge(true, `{"format":"ctxarc","version":2,"limits":{"window_bytes":1024,"line_bytes":100000},"x":"`+strings.Repeat("x", 2000)+`"}`+"\n", tail(0)), ErrDamaged, "over the limits it gives"},
		{"an archive without an id", forge(true, archive(`"id":"nope","part":1,"generation":1`), line1, tail(1)), ErrDamaged, "archive: id"},
		{"part 0", forge(true, archive(`"id":"`+rowID(9)+`","part":0,"generation":1`), line1, tail(1)), ErrDamaged, "count from 1"},
		{"a row before the range", forge(true, archive(`"id":"`+rowID(9)+`","part":1,"generation":1,"range_start":"2026-12-01T10:00:01Z"`), line1, tail(1)), ErrDamaged, "outside the range"},
		{"a row at the end of the range", forge(true, archive(`"id":"`+rowID(9)+`","part":1,"generation":1,"range_end":"2026-12-01T10:00:00Z"`), line1, tail(1)), ErrDamaged, "outside the range"},

		{"a column twice", row(`,"model":1,"model":1`), ErrDamaged, `"model" stands there twice`},
		{"a column twice, once escaped", row(`,"block_ids":null,"block\u005fids":["` + block1 + `"]`), ErrDamaged, "stands there twice"},
		{"no id", forge(true, head2, `{"created_at":"2026-12-01T10:00:00Z"`+noBody, tail(1)), ErrDamaged, "without an id"},
		{"no created_at", forge(true, head2, `{"id":"`+rowID(1)+`"`+noBody, tail(1)), ErrDamaged, "without created_at"},
		{"an id in upper case", forge(true, head2, strings.Replace(line1, "01900000-0000-7000-8000-000000000001", "0190000A-0000-7000-8000-000000000001", 1), tail(1)), ErrDamaged, "no uuid"},
		{"block_ids that is no array", row(`,"block_ids":"` + block1 + `"`), ErrDamaged, "block_ids: neither an array nor null"},
		{"a block id that is none", row(`,"block_ids":["x"]`), ErrDamaged, "block_ids: "},
		{"a scope that is no text", row(`,"scopes":[7]`), ErrDamaged, "scopes: neither text nor null"},
		{"a pipeline that is no text", row(`,"pipeline":{}`), ErrDamaged, "pipeline: "},
		{"more owners than scopes", row(`,"scopes":["a"],"scope_tenants":[null,null]`), ErrDamaged, "2 entries for 1 scopes"},
		{"an owner that is no uuid", row(`,"scopes":["a"],"scope_tenants":["x"]`), ErrDamaged, "scope_tenants: "},
		{"a key that is no uuid", row(`,"log":{"api_key_id":"x"}`), ErrDamaged, "api_key_id: "},
		{"a caller that is half said", row(`,"log":{"consumer_id":null,"note":1}`), ErrDamaged, "does not say both"},
		{"a caller that is not said", row(`,"log":{}`), ErrDamaged, "does not say both"},
		{"a key twice", row(`,"log":{"api_key_id":null,"api_key_id":"` + key1 + `"}`), ErrDamaged, "stands there twice"},
		{"a row that calls itself a trailer", row(`,"trailer":true`), ErrDamaged, "trailer"},
		{"text behind a row", forge(true, head2, line1[:len(line1)-1]+"{}\n", tail(1)), ErrDamaged, "behind the JSON object"},
		{"bytes that are not UTF-8", row(",\"model\":\"\xff\""), ErrDamaged, ""},
		{"half a surrogate pair", row(`,"model":"\ud800"`), ErrDamaged, ""},

		{"no body", body(``), ErrDamaged, "a row without request"},
		{"another digest", body(`,"request":"y","request_sha256":"` + xDigest + `"`), ErrDamaged, "SHA-256 the line gives"},
		{"another digest over base64", body(`,"request_b64":"/w==","request_sha256":"` + xDigest + `"`), ErrDamaged, "SHA-256 the line gives"},
		{"a digest without a body", body(`,"request":null,"request_sha256":"` + xDigest + `"`), ErrDamaged, "a digest without a body"},
		{"a body without a digest", body(`,"request":"x"`), ErrDamaged, "a body without a digest"},
		{"a body in both forms", body(`,"request":"x","request_b64":"eA==","request_sha256":"` + xDigest + `"`), ErrDamaged, "as text and as base64"},
		{"no base64", body(`,"request_b64":"?","request_sha256":"` + xDigest + `"`), ErrDamaged, "request_b64: "},
		{"a body that is no text", body(`,"request":{},"request_sha256":null`), ErrDamaged, "request: "},
	} {
		err := verify(c.data)
		if !errors.Is(err, c.is) || !strings.Contains(fmt.Sprint(err), c.says) {
			t.Errorf("%s: %v; want %q and %q", c.name, err, c.is, c.says)
		}
	}
}

// TestPassesOverWhatItDoesNotKnow: a later writer may add to a header, a row
// and a trailer. A member of a row line that is not known is a column, and a
// name in another spelling is another name.
func TestPassesOverWhatItDoesNotKnow(t *testing.T) {
	data := forge(true, `{"format":"ctxarc","new":{"a":[1]},"version":2}`+"\n",
		keyOf1+`,"Block_IDs":["`+block1+`"],"log":{"new":1,"api_key_id":"`+key1+`","consumer_id":null},"new":[{"a":1,"a":2}]`+noBody, strings.Replace(tail(1), "}", `,"new":1}`, 1))
	var cols string
	idx, err := Read(bytes.NewReader(data), ReaderOptions{}, func(r *Row) error {
		cols = string(r.Columns)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := keyOf1 + `,"Block_IDs":["` + block1 + `"],"new":[{"a":1,"a":2}]}`; cols != want {
		t.Errorf("columns %s, want %s", cols, want)
	}
	if len(idx.BlockIDs) != 0 || idx.RowsWithoutBlockIDs != 1 || idx.APIKeys[key1] != 1 {
		t.Errorf("index %+v", idx)
	}
}

// TestEntriesThatNameNothing: the table allows a scope without a name and a
// NULL in both lists. Such a row is kept whole, and the index counts it.
func TestEntriesThatNameNothing(t *testing.T) {
	data, _ := pack(t, []*Row{
		{Columns: columnsOf(1, "p", `["a",null]`, `["`+block1+`",null]`, `null`), ScopeTenants: []string{tenantA, ""}},
		{Columns: columnsOf(2, "p", `[""]`, `null`, `null`), ScopeTenants: []string{""}},
	}, smallWindow)
	var cols []string
	idx, err := Read(bytes.NewReader(data), ReaderOptions{}, func(r *Row) error {
		cols = append(cols, string(r.Columns))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cols[0], `"scopes":["a",null]`) || !strings.Contains(cols[0], `"block_ids":["`+block1+`",null]`) || !strings.Contains(cols[1], `"scopes":[""]`) {
		t.Errorf("columns %q", cols)
	}
	if idx.RowsWithoutScope != 2 || idx.RowsWithoutBlockIDs != 2 || len(idx.BlockIDs) != 1 || len(idx.Scopes) != 2 {
		t.Errorf("index %+v", idx)
	}
}

// TestWritesWhatItRead: a row of a foreign file goes into another one as it
// is, a nested name twice included.
func TestWritesWhatItRead(t *testing.T) {
	const nested = `"new":[{"a":1,"a":2}]`
	data := forge(true, head2, keyOf1+`,`+nested+noBody, tail(1))
	var out bytes.Buffer
	w, err := NewWriter(&out, Header{}, smallWindow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Read(bytes.NewReader(data), ReaderOptions{}, w.Write); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(nil); err != nil {
		t.Fatal(err)
	}
	if text := unpack(t, out.Bytes()); !strings.Contains(text, nested) || verify(out.Bytes()) != nil {
		t.Errorf("%v: %s", verify(out.Bytes()), text)
	}
}

func TestVisitError(t *testing.T) {
	data, _ := pack(t, testRows(), smallWindow)
	stop := errors.New("enough")
	n := 0
	if _, err := Read(bytes.NewReader(data), ReaderOptions{}, func(*Row) error { n++; return stop }); !errors.Is(err, stop) || errors.Is(err, ErrDamaged) || n != 1 {
		t.Fatalf("err %v after %d rows, want the visitor's own error after one", err, n)
	}
}

func TestWriterRefuses(t *testing.T) {
	ok := testRows()[0]
	for _, c := range []struct {
		name string
		opts WriterOptions
		rows []*Row
		is   error
		says string
	}{
		{"one id twice", smallWindow, []*Row{ok, ok}, nil, "twice"},
		{"a column with a name of the format", smallWindow, []*Row{{Columns: json.RawMessage(`{"request_b64":1}`)}}, nil, "request_b64"},
		{"columns that are no object", smallWindow, []*Row{{Columns: json.RawMessage(`[]`)}}, nil, "not a JSON object"},
		{"a row without a key", smallWindow, []*Row{{Columns: json.RawMessage(`{}`)}}, nil, "without an id"},
		{"a line past the limit", WriterOptions{WindowBytes: 1 << 20, Memory: 64 << 10}, []*Row{{Columns: ok.Columns, Request: make([]byte, 11<<10)}}, ErrMemory, "a line of"},
		{"an owner that is no uuid", smallWindow, []*Row{{Columns: ok.Columns, ScopeTenants: []string{"A"}}}, nil, "scope_tenants: "},
		{"a key in upper case", smallWindow, []*Row{{Columns: ok.Columns, Log: &Log{APIKeyID: strings.ToUpper(key1)}}}, nil, "log: "},
	} {
		w, err := NewWriter(io.Discard, Header{}, c.opts)
		if err != nil {
			t.Fatal(err)
		}
		for i, r := range c.rows {
			if err = w.Write(r); i < len(c.rows)-1 && err != nil {
				t.Fatal(err)
			}
		}
		if err == nil || !strings.Contains(err.Error(), c.says) || (c.is != nil && !errors.Is(err, c.is)) {
			t.Errorf("%s: %v", c.name, err)
		}
		if _, cerr := w.Close(nil); cerr == nil || cerr.Error() != err.Error() {
			t.Errorf("%s: Close after it: %v, want the first error", c.name, cerr)
		}
	}
	if _, err := NewWriter(io.Discard, Header{}, WriterOptions{WindowBytes: 2 * MaxWindow}); err == nil {
		t.Error("a window past MaxWindow was taken")
	}
	if _, err := NewWriter(io.Discard, Header{}, WriterOptions{WindowBytes: 3 << 20}); err == nil {
		t.Error("a window that is no power of two was taken")
	}
	if _, err := NewWriter(io.Discard, Header{Filters: json.RawMessage(`{"a":1,"a":2}`)}, smallWindow); err == nil {
		t.Error("filters with a name twice were taken")
	}
	w, err := NewWriter(io.Discard, Header{}, smallWindow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(map[string]int{"rows": 1}); err == nil || !strings.Contains(err.Error(), "counts 1 rows, the file holds 0") {
		t.Errorf("counts of another number of rows: %v", err)
	}
	if _, err := NewWriter(refusing{}, Header{}, smallWindow); !errors.Is(err, errFull) {
		t.Errorf("a target that takes nothing: %v", err)
	}
}

// TestWriterTakesWhatTheReaderTakes: a row is booked the same on both ways,
// so the reader takes a file at the lowest limit the writer took it at.
func TestWriterTakesWhatTheReaderTakes(t *testing.T) {
	const scopes = 700
	r := &Row{Columns: columnsOf(1, "p", `["s"`+strings.Repeat(`,"s"`, scopes-1)+`]`, `null`, `null`), Log: &Log{}}
	for range scopes {
		r.ScopeTenants = append(r.ScopeTenants, tenantA)
	}
	write := func(limit int64) ([]byte, error) {
		var out bytes.Buffer
		w, err := NewWriter(&out, Header{}, WriterOptions{WindowBytes: 1 << 10, Memory: limit})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Write(r); err != nil {
			return nil, err
		}
		_, err = w.Close(nil)
		return out.Bytes(), err
	}
	const from, to = 64 << 10, 256 << 10
	lowest := from + sort.Search(to-from, func(i int) bool { _, err := write(int64(from + i)); return err == nil })
	if lowest == from || lowest == to {
		t.Fatalf("the border lies outside %d to %d", from, to)
	}
	data, err := write(int64(lowest))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Read(bytes.NewReader(data), ReaderOptions{Memory: int64(lowest)}, nil); err != nil {
		t.Fatalf("at a limit of %d the writer took a row the reader refuses: %v", lowest, err)
	}
}

type refusing struct{}

var errFull = errors.New("no space left")

func (refusing) Write([]byte) (int, error) { return 0, errFull }

// TestDefaultMemoryHoldsTheLongestRow holds DefaultMemory against the bound
// it is derived from: the recorder's memory account.
func TestDefaultMemoryHoldsTheLongestRow(t *testing.T) {
	src, err := os.ReadFile("../record/record.go")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\tdefaultAccountBytes = (\d+) << 20$`).FindSubmatch(src)
	if m == nil {
		t.Fatal("record.go no longer says defaultAccountBytes = N << 20; derive DefaultMemory anew")
	}
	mib, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	if longest := 6 * 2 * int64(mib) << 20; longest > DefaultMemory {
		t.Errorf("a row of the recorder can take a line of %d bytes, DefaultMemory is %d", longest, DefaultMemory)
	}
}
