package arcfile

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
)

// bomb is a file whose text fill writes between a header and nothing: a few
// kilobytes that decompress to what fill wants.
func bomb(t *testing.T, fill func(w io.Writer)) []byte {
	t.Helper()
	var out bytes.Buffer
	out.Write(forge(false, head2))
	enc, err := zstd.NewWriter(&out, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	fill(enc)
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestMemoryIsBounded: whatever a file decompresses to, a read stops with
// ErrMemory, and all it ever asked the allocator for (not only what it held
// at once) stays within a small multiple of the limit.
func TestMemoryIsBounded(t *testing.T) {
	const limit = 4 << 20
	repeat := func(n int, f func(w io.Writer, i int)) func(io.Writer) {
		return func(w io.Writer) {
			for i := range n {
				f(w, i)
			}
		}
	}
	for _, c := range []struct {
		name string
		fill func(io.Writer)
	}{
		{"one line without an end", repeat(64, func(w io.Writer, _ int) { _, _ = w.Write(bytes.Repeat([]byte{'x'}, 1<<20)) })},
		{"one line of names", func(w io.Writer) {
			_, _ = io.WriteString(w, keyOf1)
			for i := range 300_000 {
				_, _ = fmt.Fprintf(w, `,"%x":0`, i)
			}
			_, _ = io.WriteString(w, noBody)
		}},
		{"one row of scopes", func(w io.Writer) {
			_, _ = io.WriteString(w, keyOf1+`,"scopes":["a"`+strings.Repeat(`,"a"`, 900_000)+`]`+noBody)
		}},
		{"one row of owners", func(w io.Writer) {
			_, _ = io.WriteString(w, keyOf1+`,"scope_tenants":[null`+strings.Repeat(`,null`, 700_000)+`]`+noBody)
		}},
		{"rows without end", repeat(200_000, func(w io.Writer, i int) { _, _ = io.WriteString(w, strings.Replace(line1, rowID(1), rowID(i), 1)) })},
		{"long names of pipelines", repeat(64, func(w io.Writer, i int) {
			_, _ = io.WriteString(w, strings.Replace(line1, rowID(1)+`"`, fmt.Sprintf(`%s","pipeline":"%d%s"`, rowID(i+1), i, strings.Repeat("p", 1<<19)), 1))
		})},
		{"blocks without end", repeat(4, func(w io.Writer, i int) {
			_, _ = io.WriteString(w, `{"id":"`+rowID(i+1)+`","created_at":"2026-12-01T10:00:00Z","block_ids":["`+block1+`"`)
			for j := range 80_000 {
				_, _ = fmt.Fprintf(w, `,"%s"`, rowID(i*80_000+j))
			}
			_, _ = io.WriteString(w, "]"+noBody)
		})},
		{"tenants in every frame", nil},
		{"a trailer without end", func(w io.Writer) {
			_, _ = io.WriteString(w, `{"trailer":true,"counts":{"a":[""`+strings.Repeat(`,""`, 1_000_000)+"]}}\n")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var data []byte
			if c.fill != nil {
				data = bomb(t, c.fill)
			} else {
				// The index keeps the tenants of every frame.
				owners := strings.Repeat(`,"a"`, 999) + `],"scope_tenants":["` + tenantA + `"`
				for i := range 999 {
					owners += `,"` + rowID(i) + `"`
				}
				frames := []string{head2}
				for i := range 40 {
					frames = append(frames, strings.Replace(line1, rowID(1)+`"`, rowID(i+1)+`","scopes":["a"`+owners+`]`, 1))
				}
				data = forge(false, frames...)
			}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, err := Read(bytes.NewReader(data), ReaderOptions{Memory: limit}, nil)
			runtime.ReadMemStats(&after)
			if !errors.Is(err, ErrMemory) {
				t.Errorf("a file of %d bytes: %v, want ErrMemory", len(data), err)
			}
			asked := after.TotalAlloc - before.TotalAlloc
			t.Logf("%d bytes of file, %.1f MiB asked for, %v", len(data), float64(asked)/(1<<20), err)
			// The decoder's window (8 MiB in these files, twice) comes on top.
			if asked > 8*limit+32<<20 {
				t.Errorf("a file of %d bytes made the read ask for %d bytes", len(data), asked)
			}
		})
	}
}

// TestMeterCoversTheMaps: what the meter books per id is at least what a map
// of ids takes, old and new table together at the worst moment of its growth.
func TestMeterCoversTheMaps(t *testing.T) {
	var before, after runtime.MemStats
	for _, n := range []int{1_000, 60_000, 230_000, 460_000} {
		runtime.GC()
		runtime.ReadMemStats(&before)
		m := map[uuid.UUID]struct{}{}
		for i := range n {
			var id uuid.UUID
			binary.BigEndian.PutUint64(id[8:], uint64(i))
			m[id] = struct{}{}
		}
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(m)
		// TotalAlloc counts every table the map ever had: more than it
		// held at once.
		if per := float64(after.TotalAlloc-before.TotalAlloc) / float64(n); per > entryBytes {
			t.Errorf("%d ids: %.0f bytes each, the meter books %d", n, per, entryBytes)
		} else {
			t.Logf("%d ids: %.0f bytes each", n, per)
		}
	}
}

// fuzzOptions keep one execution small.
var fuzzOptions = ReaderOptions{Memory: 1 << 20, maxWindow: 1 << 20}

// FuzzRead: no file makes Read panic, and one it takes has the index it says:
// written again from its rows it gives the same.
func FuzzRead(f *testing.F) {
	small, _ := pack(f, testRows(), WriterOptions{WindowBytes: 1 << 10})
	f.Add(small)
	f.Add(small[:len(small)-sealBytes])
	f.Add(forge(true, head2, line1, tail(1)))
	v1, err := os.ReadFile("testdata/v1-export.zst")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(v1)
	f.Fuzz(func(t *testing.T, data []byte) { rewrite(t, data) })
}

// FuzzRow puts a line between a header and a trailer that fit it: what a
// mutated file does not reach behind the checksum of its frame.
func FuzzRow(f *testing.F) {
	for _, l := range []string{line1, `{"trailer":true,"rows":0}` + "\n",
		keyOf1 + `,"new":[{"a":1,"a":2}]` + noBody,
		keyOf1 + `,"scopes":["a"],"scope_tenants":["` + tenantA + `"],"log":{"api_key_id":"` + key1 + `","consumer_id":null},"block_ids":["` + block1 + `"],"pipeline":"p","sensitivity":null` + noBody,
		keyOf1 + `,"response":null,"response_sha256":null,"inputs":null,"inputs_sha256":null,"request_b64":"eA==","request_sha256":"` + xDigest + `"}` + "\n"} {
		f.Add(l, tail(1))
	}
	f.Fuzz(func(t *testing.T, line, end string) { rewrite(t, forge(true, head2, line, end)) })
}

// rewrite reads data and, if it is taken, writes its rows and compares the
// two indexes in all that the rows decide.
func rewrite(t *testing.T, data []byte) {
	idx, err := Read(bytes.NewReader(data), fuzzOptions, nil)
	if err != nil {
		if !errors.Is(err, ErrFormat) && !errors.Is(err, ErrDamaged) && !errors.Is(err, ErrMemory) {
			t.Fatalf("an error of no kind: %v", err)
		}
		return
	}
	var out bytes.Buffer
	w, err := NewWriter(&out, Header{}, WriterOptions{WindowBytes: 1 << 10, Memory: 8 * fuzzOptions.Memory})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Read(bytes.NewReader(data), fuzzOptions, w.Write); err != nil {
		t.Fatalf("a row Read took and Write did not: %v", err)
	}
	if _, err := w.Close(nil); err != nil {
		t.Fatal(err)
	}
	again, err := Read(bytes.NewReader(out.Bytes()), ReaderOptions{Memory: 8 * fuzzOptions.Memory}, nil)
	if err != nil {
		t.Fatalf("the file written from the rows of a version %d file: %v", idx.File.Version, err)
	}
	for _, x := range []*Index{idx, again} {
		x.File, x.Archive, x.CtxVersion, x.Migration, x.Filters, x.Frames = File{}, nil, "", 0, nil, nil
	}
	a, errA := json.Marshal(idx)
	b, errB := json.Marshal(again)
	if errA != nil || errB != nil || string(a) != string(b) {
		t.Fatalf("index of the file\n%s (%v)\nof its rows written again\n%s (%v)", a, errA, b, errB)
	}
}
