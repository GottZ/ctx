//go:build integration

package cold

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/export"
)

// TestReadCostChild is the process TestReadCost measures.
func TestReadCostChild(t *testing.T) {
	what := os.Getenv("READ_COST")
	if what == "" {
		t.Skip("a child of TestReadCost")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("PACK_COST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	o := export.Options{IncludeCredentials: true, ColdDir: os.Getenv("PACK_COST_DIR")}
	began := time.Now()
	var sum export.Summary
	switch what {
	case "export":
		sum, err = export.Export(ctx, pool, io.Discard, o)
	case "show 50":
		o.Limit = 50
		fallthrough
	default:
		sum, err = export.Show(ctx, pool, io.Discard, o, export.ShowOptions{Content: strings.HasSuffix(what, "-content")})
	}
	took := time.Since(began)
	status, _ := os.ReadFile("/proc/self/status") // rusage would have the peak of the parent
	_, peak, _ := strings.Cut(string(status), "VmHWM:")
	peak, _, _ = strings.Cut(strings.TrimSpace(peak), "\n")
	fmt.Fprintf(os.Stderr, "MEASURED %s: %.1f s, peak %s, %d rows, %v\n", what, took.Seconds(), peak, sum.Counts.Rows, err)
}

// TestReadCost measures the readers on a day of the size of a real one, from the
// table and then from its file, each in a process of its own. By hand:
//
//	PACK_COST=1 go test -tags=integration ./internal/callarchive/cold/ -run 'TestReadCost$' -count=1 -v
func TestReadCost(t *testing.T) {
	if os.Getenv("PACK_COST") == "" {
		t.Skip("a measurement; set PACK_COST=1")
	}
	f := newPackFixture(t)
	f.bigDay(t, 24000)
	f.pack(t, testHooks{})
	for _, where := range []string{"table", "file"} {
		if where == "file" {
			f.drop(t, testHooks{})
		}
		for _, what := range []string{"export", "show 50", "show all", "show all -content"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestReadCostChild$", "-test.v") //nolint:gosec // G204: the test binary itself
			cmd.Env = append(os.Environ(), "PACK_COST_DSN="+f.dsn, "PACK_COST_DIR="+f.dir, "READ_COST="+what)
			out, err := cmd.CombinedOutput()
			for line := range strings.Lines(string(out)) {
				if m, ok := strings.CutPrefix(line, "MEASURED "); ok {
					t.Logf("%s: %s", where, strings.TrimSpace(m))
				}
			}
			if err != nil {
				t.Errorf("%v\n%s", err, out)
			}
		}
	}
}
