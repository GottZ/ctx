package export

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
)

// fileOf packs rows of these columns; each is given an id, a time and a
// body.
func fileOf(t *testing.T, columns ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := arcfile.NewWriter(&out, arcfile.Header{}, arcfile.WriterOptions{WindowBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range columns {
		if err := w.Write(&arcfile.Row{Request: []byte("body"), Columns: fmt.Appendf(nil,
			`{"id":"01900000-0000-7000-8000-%012d","created_at":"2026-12-01T10:00:00Z","kind":"wire","pipeline":"p",%s}`, i, c)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Close(nil); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestShowFileHoldsBack: the credentials rule over a file, one row per way to
// fall under it. A name in another spelling is another name: a file cannot
// say "Sensitivity" beside "sensitivity" and be read by the wrong one.
func TestShowFileHoldsBack(t *testing.T) {
	data := fileOf(t,
		`"scopes":["shown"],"sensitivity":"internal"`,
		`"scopes":["held"],"sensitivity":"credentials"`,
		`"scopes":["held"],"sensitivity":"credentials","Sensitivity":"public"`,
		`"scopes":["held"]`,
		`"scopes":["held"],"sensitivity":"mystery"`,
		`"scopes":["held"],"sensitivity":"internal","header_level":"all","credential_headers":["Authorization"]`,
		`"scopes":["held"],"sensitivity":"internal","headers":{"Set-Cookie":["x"]}`,
		`"scopes":["held"],"sensitivity":"credentials","header_level":"all","credential_headers":["X-Api-Key"],"Credential_Headers":[]`,
	)
	var out bytes.Buffer
	sum, err := ShowFile(bytes.NewReader(data), &out, Options{}, ShowOptions{}, arcfile.ReaderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Counts{Rows: 1, SkippedCredentials: 3, SkippedUnclassified: 2, SkippedCredentialHeaders: 3, RowsWithoutOwners: 1}); sum.Counts != want {
		t.Errorf("counts %+v, want %+v", sum.Counts, want)
	}
	if s := out.String(); strings.Contains(s, "scopes=held") || strings.Count(s, "\n") != 1 {
		t.Errorf("shown:\n%s", s)
	}
	sum, err = ShowFile(bytes.NewReader(data), io.Discard, Options{IncludeCredentials: true}, ShowOptions{}, arcfile.ReaderOptions{})
	if want := (Counts{Rows: 8, IncludedCredentials: 5, IncludedCredentialHeaders: 3, RowsWithoutOwners: 8}); err != nil || sum.Counts != want {
		t.Errorf("with -include-credentials: %v, counts %+v, want %+v", err, sum.Counts, want)
	}
}

// TestShowFileOfNoOwners: a row that names an empty list of owners names
// none: it belongs to no tenant a filter asks for.
func TestShowFileOfNoOwners(t *testing.T) {
	var file bytes.Buffer
	w, err := arcfile.NewWriter(&file, arcfile.Header{}, arcfile.WriterOptions{WindowBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	const id = "01900000-0000-7000-8000-000000000001"
	if err := w.Write(&arcfile.Row{ScopeTenants: []string{}, Columns: []byte(`{"id":"` + id + `","created_at":"2026-12-01T10:00:00Z","scopes":[],"sensitivity":"internal"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(nil); err != nil {
		t.Fatal(err)
	}
	if sum, err := ShowFile(bytes.NewReader(file.Bytes()), io.Discard, Options{TenantID: id}, ShowOptions{}, arcfile.ReaderOptions{}); !errors.Is(err, ErrNoOwners) || sum.Counts.Rows != 0 {
		t.Errorf("with a tenant filter: %v, %+v; want ErrNoOwners", err, sum.Counts)
	}
	if sum, err := ShowFile(bytes.NewReader(file.Bytes()), io.Discard, Options{}, ShowOptions{}, arcfile.ReaderOptions{}); err != nil || sum.Counts.RowsWithoutOwners != 1 {
		t.Errorf("%v, %+v; want one row without owners", err, sum.Counts)
	}
}

// heapPeak notes the highest heap at every 64th write.
type heapPeak struct {
	n    int
	peak uint64
	out  int64
}

func (h *heapPeak) Write(p []byte) (int, error) {
	if h.n++; h.n%64 == 1 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		h.peak = max(h.peak, m.HeapAlloc)
	}
	h.out += int64(len(p))
	return len(p), nil
}

// TestShowFileMemory: showing a row takes a bounded part of the limit too,
// whatever its columns blow up to.
func TestShowFileMemory(t *testing.T) {
	const limit = 16 << 20
	list := func(entry string, n int) string { return entry + strings.Repeat(","+entry, n-1) }
	for _, c := range []struct {
		name, columns string
		refused       bool
	}{
		// Every header line begins with the scopes.
		{"long scopes times many headers", `"scopes":["` + strings.Repeat("s", 100_000) + `"],"sensitivity":"internal","header_level":"all","request_headers":[{"headers":[` + list(`["a","b"]`, 12_000) + `]}]`, false},
		{"requests without a header", `"scopes":["s"],"sensitivity":"internal","header_level":"all","request_headers":[` + list("{}", 80_000) + `]`, false},
		{"more requests without a header", `"scopes":["s"],"sensitivity":"internal","header_level":"all","request_headers":[` + list("{}", 1_000_000) + `]`, true},
	} {
		data := fileOf(t, c.columns)
		runtime.GC()
		h := &heapPeak{}
		_, err := ShowFile(bytes.NewReader(data), h, Options{}, ShowOptions{Content: true}, arcfile.ReaderOptions{Memory: limit})
		if errors.Is(err, arcfile.ErrMemory) != c.refused || (err != nil && !c.refused) {
			t.Errorf("%s: %v, want refused %v", c.name, err, c.refused)
		}
		t.Logf("%s: a file of %d bytes, %d MiB printed, heap up to %d MiB", c.name, len(data), h.out>>20, h.peak>>20)
		if h.peak > 6*limit || h.out > 6*limit {
			t.Errorf("%s: a file of %d bytes took %d bytes of heap and printed %d at a limit of %d", c.name, len(data), h.peak, h.out, limit)
		}
	}
}

// TestJSONEscaper: the same JSON whatever the pieces, and no character that
// acts on a terminal.
func TestJSONEscaper(t *testing.T) {
	const in = "{\"a\":\"\u009b31m \u202e ü 🙂 \x7f \\n \u2028\"}\n"
	const want = "{\"a\":\"\\u009b31m \\u202e ü 🙂 \\u007f \\n \\u2028\"}\n"
	for size := 1; size <= len(in); size++ {
		var out bytes.Buffer
		e := &JSONEscaper{W: &out}
		for i := 0; i < len(in); i += size {
			if n, err := io.WriteString(e, in[i:min(i+size, len(in))]); err != nil || n != min(size, len(in)-i) {
				t.Fatal(n, err)
			}
		}
		if out.String() != want {
			t.Fatalf("in pieces of %d: %q, want %q", size, out.String(), want)
		}
	}
}
