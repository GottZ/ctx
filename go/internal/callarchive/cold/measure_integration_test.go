//go:build integration

package cold

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"
)

// bigDay writes a made-up day of the size of a real one (#698: up to 27,406 rows
// and 977 MB of text): prompts built of the same few thousand blocks, and one
// row in ten an embedding, numbers that do not repeat.
func (f *packFixture) bigDay(t testing.TB, rows int) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(698, 3)) //nolint:gosec // G404: test data
	words := make([]string, 6000)
	for i := range words {
		b := make([]byte, 3+rng.IntN(9))
		for j := range b {
			b[j] = byte('a' + rng.IntN(26))
		}
		words[i] = string(b)
	}
	z := rand.NewZipf(rng, 1.2, 4, uint64(len(words)-1))
	text := func(n int) string {
		var sb strings.Builder
		for sb.Len() < n {
			sb.WriteString(words[z.Uint64()])
			sb.WriteByte(" \n"[rng.IntN(12)/11])
		}
		return sb.String()
	}
	type block struct {
		id   uuid.UUID
		text string
	}
	blocks := make([]block, 2500)
	for i := range blocks {
		blocks[i] = block{uuid.Must(uuid.NewV7()), text(500 + rng.IntN(7000))}
	}
	bz := rand.NewZipf(rng, 1.1, 20, uint64(len(blocks)-1))
	system := text(3000)
	var archive, log [][]any
	flush := func() {
		if _, err := f.pool.CopyFrom(ctx, pgx.Identifier{"context_call_archive"},
			[]string{"created_at", "pipeline", "call_id", "scopes", "block_ids", "sensitivity", "status", "request_z", "response_z", "inputs_z", "stored_bytes"}, pgx.CopyFromRows(archive)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.CopyFrom(ctx, pgx.Identifier{"context_llm_log"},
			[]string{"created_at", "pipeline", "model", "host", "api_key_id", "metadata"}, pgx.CopyFromRows(log)); err != nil {
			t.Fatal(err)
		}
		archive, log = nil, nil
	}
	key := uuid.MustParse(f.key)
	for i := range rows {
		at := packDay.Add(time.Duration(i) * 24 * time.Hour / time.Duration(rows))
		scope := "pk-a"
		if i > rows*9/10 {
			scope = "pk-b"
		}
		var ids []uuid.UUID
		var request, response, inputs []byte
		pipeline := "dream-eval"
		if i%10 == 0 {
			pipeline = "embed-backfill"
			v := make([]float32, 1024)
			for j := range v {
				v[j] = float32(rng.NormFloat64() / 32)
			}
			b := blocks[bz.Uint64()]
			ids = []uuid.UUID{b.id}
			request = must(json.Marshal(map[string]any{"input": b.text}))
			response = must(json.Marshal(map[string]any{"embedding": v}))
		} else {
			var prompt strings.Builder
			for range 1 + rng.IntN(9) {
				b := blocks[bz.Uint64()]
				ids = append(ids, b.id)
				prompt.WriteString(b.text)
			}
			request = must(json.Marshal(map[string]any{"messages": []any{map[string]string{"role": "system", "content": system}, map[string]string{"role": "user", "content": prompt.String()}}}))
			inputs = f.enc.EncodeAll(must(json.Marshal(map[string]string{"text": prompt.String()})), nil)
			response = must(json.Marshal(map[string]string{"content": text(900)}))
		}
		call := uuid.New()
		requestZ, responseZ := f.enc.EncodeAll(request, nil), f.enc.EncodeAll(response, nil)
		archive = append(archive, []any{at, pipeline, call, []string{scope}, ids, "personal", int16(200), requestZ, responseZ, inputs, int32(len(requestZ) + len(responseZ) + len(inputs))}) //nolint:gosec // G115: small
		log = append(log, []any{at.Add(time.Second), pipeline, "m", "h", key, map[string]string{"call_id": call.String()}})
		if len(archive) == 500 {
			flush()
		}
	}
	flush()
	if _, err := f.pool.Exec(ctx, `VACUUM ANALYZE context_call_archive`); err != nil {
		t.Fatal(err)
	}
}

// largeRows puts one body of n bytes of text that does not compress into each of
// the three columns, in a row of its own.
func (f *packFixture) largeRows(t testing.TB, n int) {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()
	rng := rand.New(rand.NewPCG(698, 4)) //nolint:gosec // G404: test data
	body := make([]byte, n)
	for i := range body {
		body[i] = byte(' ' + 1 + rng.IntN(94))
	}
	z := enc.EncodeAll(body, nil)
	for i, column := range []string{"request_z", "response_z", "inputs_z", "request_z"} {
		if _, err := f.pool.Exec(context.Background(), `INSERT INTO context_call_archive (created_at, pipeline, scopes, `+column+`, stored_bytes) VALUES ($1, 'large', '{pk-a}', $2, $3)`,
			packDay.Add(time.Duration(i)*time.Minute), z, len(z)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPackCostChild is the process TestPackCost measures.
func TestPackCostChild(t *testing.T) {
	if os.Getenv("PACK_COST_DSN") == "" {
		t.Skip("a child of TestPackCost, TestDropCost or TestApplyCost")
	}
	pool, err := pgxpool.New(context.Background(), os.Getenv("PACK_COST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	mib := func(name string) int64 { return int64(must(strconv.Atoi(os.Getenv(name)))) << 20 }
	memory := limitMemory(mib("PACK_COST_CONTAINER"), mib("PACK_COST_SERVER"))
	report := func(n int) {
		var ru syscall.Rusage
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
		fmt.Fprintf(os.Stderr, "step %d: peak %d MiB\n", n, ru.Maxrss>>10)
	}
	q := Request{Day: packDay, Drop: os.Getenv("PACK_COST_DROP") == "1"}
	if os.Getenv("PACK_COST_DROP") == "apply" {
		q.Apply = &ApplyRequest{}
	}
	var out bytes.Buffer
	err = RunWorker(context.Background(), Options{Pool: pool, Dir: os.Getenv("PACK_COST_DIR"), Memory: memory, test: testHooks{after: func(n int, _ attempt) error {
		if n > 0 {
			report(n)
		}
		return nil
	}, dropped: func(n int, _ pgx.Tx) error { report(n); return nil }, applied: func(n int, _ pgx.Tx) error { report(n); return nil }}}, q, &out)
	fmt.Fprintf(os.Stderr, "line limit %d MiB, answer %s, error %v\n", memory>>20, out.String(), err)
}

// TestPackCost measures time and peak memory of packing a day of the size of a
// real one, in a process of its own as in ctxd. By hand:
//
//	PACK_COST=1 go test -tags=integration ./internal/callarchive/cold/ -run 'TestPackCost$' -count=1 -v
func TestPackCost(t *testing.T) {
	if os.Getenv("PACK_COST") == "" {
		t.Skip("a measurement; set PACK_COST=1")
	}
	number := func(name string, or int) int {
		if v := os.Getenv(name); v != "" {
			return must(strconv.Atoi(v))
		}
		return or
	}
	f := newPackFixture(t)
	if n := number("PACK_COST_LARGE", 0); n > 0 {
		f.largeRows(t, n<<20)
	} else {
		f.bigDay(t, number("PACK_COST_ROWS", 24000))
	}
	for _, c := range [][2]int{{1536, 768}, {1168, 768}, {0, 0}} {
		began := time.Now()
		cmd := exec.Command(os.Args[0], "-test.run=^TestPackCostChild$", "-test.v") //nolint:gosec // G204: the test binary itself
		cmd.Env = append(os.Environ(), "PACK_COST_DSN="+f.dsn, "PACK_COST_DIR="+f.dir, fmt.Sprint("PACK_COST_CONTAINER=", c[0]), fmt.Sprint("PACK_COST_SERVER=", c[1]))
		out, err := cmd.CombinedOutput()
		ru, _ := cmd.ProcessState.SysUsage().(*syscall.Rusage)
		t.Logf("container %d MiB, server %d MiB: %.1f s, peak %d MiB, cpu %.1f s (%v)\n%s", c[0], c[1], time.Since(began).Seconds(), ru.Maxrss>>10,
			(cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds(), errors.Join(err), out)
		for _, q := range []string{`DELETE FROM context_call_archive_copies`, `DELETE FROM context_call_archive_cold`} {
			if _, err := f.pool.Exec(context.Background(), q); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range f.files(t) {
			if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestDropCost measures the drop of such a day in a process of its own, and what
// waits for it: inserts into the day and into the one after, and deletions (here
// the lock each of them asks for first). 500 rows of the day came late. By hand,
// as TestPackCost.
func TestDropCost(t *testing.T) {
	if os.Getenv("PACK_COST") == "" {
		t.Skip("a measurement; set PACK_COST=1")
	}
	ctx := context.Background()
	f := newPackFixture(t)
	f.bigDay(t, 24000)
	// Each in a child: the peak of one starts at what its parent has taken.
	child := func(drop string) ([]byte, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPackCostChild$", "-test.v") //nolint:gosec // G204: the test binary itself
		cmd.Env = append(os.Environ(), "PACK_COST_DSN="+f.dsn, "PACK_COST_DIR="+f.dir, "PACK_COST_CONTAINER=1536", "PACK_COST_SERVER=768", "PACK_COST_DROP="+drop)
		return cmd.CombinedOutput()
	}
	if out, err := child(""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for i := range 500 {
		f.row(t, packDay.Add(time.Hour), i)
	}
	stop := make(chan struct{})
	var wait sync.WaitGroup
	worst := map[string]*atomic.Int64{}
	for name, sql := range map[string]string{
		"an insert into the day":       `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ('2026-12-10T05:00Z', 'pk', '{pk-late}')`,
		"an insert into the day after": `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ('2026-12-11T05:00Z', 'pk', '{pk-late}')`,
		"a deletion":                   `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`,
	} {
		most := &atomic.Int64{}
		worst[name] = most
		wait.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(3 * time.Millisecond):
				}
				began := time.Now()
				if _, err := f.pool.Exec(ctx, sql); err != nil {
					t.Errorf("%s: %v", name, err)
				}
				most.Store(max(most.Load(), int64(time.Since(began))))
			}
		})
	}
	began := time.Now()
	out, err := child("1")
	took := time.Since(began)
	close(stop)
	wait.Wait()
	t.Logf("%.1f s (%v)\n%s", took.Seconds(), err, out)
	for name, most := range worst {
		t.Logf("%s waited %s at most", name, time.Duration(most.Load()))
	}
}

// TestApplyCost measures a rewrite of the file of such a day in a process of its
// own, after an order for blocks that a hundredth of its rows show, and what waits
// for it. PACK_COST_LARGE: a file of four rows with a body of that many MiB, one of
// which goes. PACK_COST_IDS: the index lists that many blocks more. By hand, as
// TestPackCost.
func TestApplyCost(t *testing.T) {
	if os.Getenv("PACK_COST") == "" {
		t.Skip("a measurement; set PACK_COST=1")
	}
	ctx := context.Background()
	f := newPackFixture(t)
	number := func(name string, or int) int {
		if v := os.Getenv(name); v != "" {
			return must(strconv.Atoi(v))
		}
		return or
	}
	container := number("PACK_COST_LIMIT", 1536)
	child := func(what string) ([]byte, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPackCostChild$", "-test.v") //nolint:gosec // G204: the test binary itself
		cmd.Env = append(os.Environ(), "PACK_COST_DSN="+f.dsn, "PACK_COST_DIR="+f.dir, fmt.Sprint("PACK_COST_CONTAINER=", container), "PACK_COST_SERVER=768", "PACK_COST_DROP="+what)
		return cmd.CombinedOutput()
	}
	large := number("PACK_COST_LARGE", 0)
	if large > 0 {
		f.largeRows(t, large<<20)
	} else {
		f.bigDay(t, number("PACK_COST_ROWS", 24000))
	}
	if n := number("PACK_COST_IDS", 0); n > 0 {
		f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes, block_ids) SELECT $1::timestamptz + make_interval(secs => i), 'pk', '{pk-a}', ARRAY(SELECT gen_random_uuid() FROM generate_series(1, 1000) WHERE i > 0) FROM generate_series(1, $2::int / 1000) i`, packDay, n)
	}
	if out, err := child(""); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if large > 0 {
		f.exec(t, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) VALUES (gen_random_uuid(), 'clear', 'scopes', '{pk-a}', $1)`, packDay)
	} else {
		f.exec(t, `WITH shown AS (SELECT u.id, count(*) AS n FROM context_call_archive a, unnest(a.block_ids) u(id) WHERE a.pipeline <> 'pk' GROUP BY u.id),
		   picked AS (SELECT id, sum(n) OVER (ORDER BY n, id) AS total FROM shown)
		 INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, block_ids, as_of) SELECT gen_random_uuid(), 'purge', 'blocks', array_agg(id), now() FROM picked WHERE total <= $1`, number("PACK_COST_ROWS", 24000)/100)
	}
	f.exec(t, `INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT e.id, c.id FROM context_call_archive_erasures e, context_call_archive_cold c WHERE c.state = 'packed'`)
	stop := make(chan struct{})
	var wait sync.WaitGroup
	var most atomic.Int64
	wait.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(3 * time.Millisecond):
			}
			began := time.Now()
			if _, err := f.pool.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`); err != nil {
				t.Error(err)
			}
			most.Store(max(most.Load(), int64(time.Since(began))))
		}
	})
	began := time.Now()
	out, err := child("apply")
	took := time.Since(began)
	close(stop)
	wait.Wait()
	t.Logf("%.1f s (%v)\n%s\na deletion waited %s at most", took.Seconds(), err, out, time.Duration(most.Load()))
}
