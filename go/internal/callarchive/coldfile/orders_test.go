package coldfile

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
)

// TestArchiveRow: what an order goes by, read out of a row of a file as the
// deletions read it out of the table.
func TestArchiveRow(t *testing.T) {
	at := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	started := time.Date(2026, 12, 10, 0, 59, 59, 123456000, time.UTC)
	for name, c := range map[string]struct {
		columns  string
		start    time.Time
		noBlocks bool
	}{
		"no block":                {`"block_ids": null, "decode": null`, at, true},
		"no such column":          {`"pipeline": "pk"`, at, true},
		"an empty list":           {`"block_ids": [], "decode": null`, at, false},
		"a block":                 {`"block_ids": ["01a2b067-06d4-72f3-a7fc-1097ee4cfff9"]`, at, false},
		"no start":                {`"block_ids": null, "decode": {"a": 1}`, at, true},
		"a start of null":         {`"block_ids": null, "decode": {"call_started_at": null}`, at, true},
		"a start":                 {`"block_ids": null, "decode": {"call_started_at": "2026-12-10T00:59:59.123456Z"}`, started, true},
		"nanoseconds, rounded":    {`"block_ids": null, "decode": {"call_started_at": "2026-12-10T01:59:59.123456499+01:00"}`, started, true},
		"nanoseconds, to above":   {`"block_ids": null, "decode": {"call_started_at": "2026-12-10T00:59:59.123455501Z"}`, started, true},
		"a start nobody can read": {`"block_ids": null, "decode": {"call_started_at": "soon"}`, time.Time{}, false},
	} {
		var b bytes.Buffer
		w, err := arcfile.NewWriter(&b, arcfile.Header{}, arcfile.WriterOptions{WindowBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Write(&arcfile.Row{Columns: json.RawMessage(`{"id": "` + uuid.NewString() + `", "created_at": "2026-12-10T01:00:00+00:00", "scopes": ["x"], ` + c.columns + `}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Close(nil); err != nil {
			t.Fatal(err)
		}
		if _, err := arcfile.Read(&b, arcfile.ReaderOptions{}, func(r *arcfile.Row) error {
			if a := ArchiveRow(r); a.NoBlocks != c.noBlocks || !c.start.IsZero() && !a.CallStart.Equal(c.start) || !a.At.Equal(at) {
				t.Errorf("%s: %+v", name, a)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
