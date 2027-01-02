//go:build integration

// The copies of the erasure orders in the directory of the archive's files (#698): every
// order of the catalog is there or is counted as missing, and no stop leaves half a file.
package cold

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
)

func (f *packFixture) copyOrders(t testing.TB, h testHooks) *CopiedOrders {
	t.Helper()
	c, err := CopyOrders(context.Background(), f.options(h))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// missing counts as the status does.
func (f *packFixture) missing(t testing.TB, c *CopiedOrders) int64 {
	t.Helper()
	_, n, err := store.CountArchiveOrders(context.Background(), f.pool, c.Orders, c.Incomplete)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// orders is every order of the catalog but the ids of the requests, a line each.
func (f *packFixture) orders(t testing.TB) (lines string) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg((to_jsonb(e) - 'request_id')::text, E'\n' ORDER BY e.id), '') FROM context_call_archive_erasures e`).Scan(&lines); err != nil {
		t.Fatal(err)
	}
	return lines
}

// ordersInFiles puts the orders of the files alone into an empty catalog, and returns them
// as orders does. Every file has to be whole.
func (f *packFixture) ordersInFiles(t testing.TB) string {
	t.Helper()
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `TRUNCATE context_call_archive_erasures CASCADE`); err != nil {
		t.Fatal(err)
	}
	for _, name := range f.files(t) {
		if !strings.HasSuffix(name, orderSuffix) {
			continue
		}
		if whole, err := sealed(must(openDirectory(f.dir)), name); err != nil || !whole {
			t.Errorf("%s is not whole (%v)", name, err)
		}
		lines := strings.Split(strings.TrimSuffix(string(must(os.ReadFile(filepath.Join(f.dir, name)))), "\n"), "\n")
		var head orderHeader
		if err := json.Unmarshal([]byte(lines[0]), &head); err != nil || head.Format != "ctxord" || head.Version != 1 || head.Orders != len(lines)-2 {
			t.Errorf("%s begins %s (%v)", name, lines[0], err)
		}
		for _, line := range lines[1 : len(lines)-1] {
			if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive_erasures SELECT (jsonb_populate_record(NULL::context_call_archive_erasures, $1::jsonb || jsonb_build_object('deletion_id', $2::text))).*`, line, head.DeletionID); err != nil {
				t.Errorf("%s: %s: %v", name, line, err)
			}
		}
	}
	return f.orders(t)
}

// threeDeletions gives orders of each kind: a clear, a purge of a scope with a block, and
// the delete of a tenant.
func (f *packFixture) threeDeletions(t testing.TB) {
	t.Helper()
	f.clear(t, "pk-gone")
	f.purge(t, "pk-a")
	if err := store.PruneTenant(context.Background(), f.pool, f.b, store.AuditStamp{ActorKeyID: uuid.NewString(), RequestID: "a text of the caller's"}); err != nil {
		t.Fatal(err)
	}
}

// The directory has every order, whole and with all that the catalog has of it, and a
// catalog that has lost them can be filled from there.
func TestEveryOrderIsCopied(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	if c := f.copyOrders(t, testHooks{}); c.Orders != 0 || len(must(os.ReadDir(f.dir))) != 0 {
		t.Errorf("without an order: %+v, and %v in the directory", c, f.files(t))
	}
	f.threeDeletions(t)
	want := f.orders(t)
	if n := f.missing(t, &CopiedOrders{}); n != int64(strings.Count(want, "\n")+1) || n < 4 {
		t.Fatalf("%d orders are missing before the first run, want all of\n%s", n, want)
	}
	c := f.copyOrders(t, testHooks{})
	if c.Error != "" || c.Written != 3 || f.missing(t, c) != 0 {
		t.Errorf("%+v, %d missing", c, f.missing(t, c))
	}
	files := f.files(t)
	for _, name := range files {
		text := string(must(os.ReadFile(filepath.Join(f.dir, name))))
		if strings.Contains(text, "a text of") || strings.Contains(text, "pk block") {
			t.Errorf("%s has a text: %s", name, text)
		}
		if st := must(os.Stat(filepath.Join(f.dir, name))); st.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v", name, st.Mode())
		}
	}
	// A second run finds them, also one of an instance in another zone.
	zone := time.Local
	time.Local = time.FixedZone("elsewhere", 19800)
	t.Cleanup(func() { time.Local = zone })
	if c := f.copyOrders(t, testHooks{}); c.Written != 0 || c.Error != "" || !slices.Equal(f.files(t), files) {
		t.Errorf("the second run: %+v, files %v", c, f.files(t))
	}
	if got := f.ordersInFiles(t); strings.Count(got, "\n") != strings.Count(want, "\n") || !sameOrders(got, want) {
		t.Errorf("the files have\n%s\nthe catalog had\n%s", got, want)
	}
}

// sameOrders compares two results of orders: jsonb writes a time in the zone of the session.
func sameOrders(a, b string) bool {
	read := func(s string) (rows []map[string]any) {
		in := bufio.NewScanner(strings.NewReader(s))
		in.Buffer(nil, 1<<20)
		for in.Scan() {
			var m map[string]any
			_ = json.Unmarshal(in.Bytes(), &m)
			for _, k := range []string{"as_of", "created_at", "completed_at"} {
				if v, ok := m[k].(string); ok {
					m[k] = must(time.Parse(time.RFC3339Nano, v)).UTC()
				}
			}
			rows = append(rows, m)
		}
		return rows
	}
	return fmt.Sprint(read(a)) == fmt.Sprint(read(b))
}

// A deletion that is at work, or has stopped, is copied as far as it is, and what it does
// afterwards is missing until the next run.
func TestADeletionIsCopiedWhileItGoes(t *testing.T) {
	f := newPackFixture(t)
	ctx, id := context.Background(), uuid.Must(uuid.NewV7()).String()
	give := func() {
		if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) VALUES ($1::uuid, 'clear', 'scopes', '{pk-a}', now())`, id); err != nil {
			t.Fatal(err)
		}
	}
	complete := func() {
		if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_erasures SET completed_at = now() WHERE id = (SELECT min(id::text)::uuid FROM context_call_archive_erasures WHERE completed_at IS NULL)`); err != nil {
			t.Fatal(err)
		}
	}
	last := &CopiedOrders{}
	for i, step := range []struct {
		do      func()
		missing int64
		state   string
	}{{give, 1, ".o1.c0"}, {give, 1, ".o2.c0"}, {complete, 1, ".o2.c1"}, {func() { complete(); give() }, 2, ".o3.c2"}, {complete, 1, ".o3.c3"}} {
		step.do()
		if n := f.missing(t, last); n != step.missing {
			t.Errorf("step %d: %d missing, want %d", i, n, step.missing)
		}
		last = f.copyOrders(t, testHooks{})
		if files := f.files(t); f.missing(t, last) != 0 || last.Error != "" || !slices.Equal(files, []string{id + step.state + orderSuffix}) {
			t.Errorf("step %d: %+v, files %v", i, last, files)
		}
	}
	// A database that knows less than the directory, as after a restore, takes nothing away
	// from there: neither the later state of a deletion nor one that it does not have.
	other := filepath.Join(f.dir, uuid.NewString()+".o1.c1"+orderSuffix)
	if err := os.WriteFile(other, []byte("whatever it says"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_erasures SET completed_at = NULL WHERE id = (SELECT max(id::text)::uuid FROM context_call_archive_erasures)`); err != nil {
		t.Fatal(err)
	}
	last = f.copyOrders(t, testHooks{})
	if files := f.files(t); len(files) != 3 || f.missing(t, last) != 0 || !slices.Contains(files, id+".o3.c3"+orderSuffix) || !slices.Contains(files, filepath.Base(other)) {
		t.Errorf("behind a restore: %+v, files %v", last, files)
	}
}

// dying is a disk on which nothing works any more from its call left on: a run that is
// killed there cleans nothing up. A write is cut in the middle.
type dying struct {
	disk
	left *int
}

var errDead = errors.New("dead")

func (d dying) dead() bool { *d.left--; return *d.left < 0 }

func (d dying) Create(name string) (outFile, error) {
	if d.dead() {
		return nil, errDead
	}
	f, err := d.disk.Create(name)
	return dyingFile{f, d}, err
}

func (d dying) Replace(from, to string) error {
	if d.dead() {
		return errDead
	}
	return d.disk.Replace(from, to)
}

func (d dying) Sync() error {
	if d.dead() {
		return errDead
	}
	return d.disk.Sync()
}

func (d dying) Open(name string) (io.ReadCloser, error) {
	if d.dead() {
		return nil, errDead
	}
	return d.disk.Open(name)
}

func (d dying) Remove(name string) error {
	if d.dead() {
		return errDead
	}
	return d.disk.Remove(name)
}

type dyingFile struct {
	outFile
	d dying
}

func (f dyingFile) Write(p []byte) (int, error) {
	if f.d.dead() {
		n, _ := f.outFile.Write(p[:len(p)/2])
		return n, errDead
	}
	return f.outFile.Write(p)
}

func (f dyingFile) Sync() error {
	if f.d.dead() {
		return errDead
	}
	return f.outFile.Sync()
}

// Wherever a run ends, each file with a finished name is whole, every order is in one of
// them or counted as missing, and the next run completes the rest.
func TestStoppedWhileCopying(t *testing.T) {
	f := newPackFixture(t)
	ctx := context.Background()
	f.clear(t, "pk-gone")
	before := f.copyOrders(t, testHooks{})
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) SELECT deletion_id, 'clear', 'scopes', '{pk-later}', now() FROM context_call_archive_erasures`); err != nil {
		t.Fatal(err)
	}
	f.clear(t, "pk-b")
	start := map[string][]byte{}
	for _, e := range must(os.ReadDir(f.dir)) {
		start[e.Name()] = must(os.ReadFile(filepath.Join(f.dir, e.Name())))
	}
	if f.missing(t, before) != 2 {
		t.Fatalf("%d missing, want the later order and the clear", f.missing(t, before))
	}
	for at := 0; ; at++ {
		for _, e := range must(os.ReadDir(f.dir)) {
			_ = os.Remove(filepath.Join(f.dir, e.Name()))
		}
		for name, b := range start {
			if err := os.WriteFile(filepath.Join(f.dir, name), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		left := at
		c, err := CopyOrders(ctx, f.options(testHooks{disk: func(d disk) disk { return dying{d, &left} }}))
		if err != nil {
			t.Fatalf("call %d: %v", at, err)
		}
		var inFiles int64
		states := map[string]int64{}
		for _, name := range f.files(t) {
			if part := orderName.FindStringSubmatch(name); part != nil {
				if whole, err := sealed(must(openDirectory(f.dir)), name); err != nil || !whole {
					t.Errorf("call %d: %s is not whole (%v)", at, name, err)
				}
				n, _ := orderState(name)
				states[part[1]] = max(states[part[1]], int64(n))
			}
		}
		for _, n := range states {
			inFiles += n
		}
		if missing := f.missing(t, c); inFiles+missing < 3 || inFiles < 1 {
			t.Errorf("call %d: %d orders in files, %d missing of 3", at, inFiles, missing)
		}
		if again := f.copyOrders(t, testHooks{}); again.Error != "" || f.missing(t, again) != 0 || len(f.files(t)) != 2 {
			t.Errorf("call %d, the next run: %+v, files %v", at, again, f.files(t))
		}
		if left >= 0 {
			if at < 12 || c.Error != "" {
				t.Errorf("a run is whole after %d calls: %+v", at, c)
			}
			return
		}
		if c.Error == "" {
			t.Errorf("call %d: the run says nothing of its end", at)
		}
	}
}

// A copy that is damaged or gone is written anew; one that is whole and says something else
// is not touched, and its orders count as missing. A deletion that cannot be copied holds up
// no other.
func TestACopyThatIsNotIt(t *testing.T) {
	f := newPackFixture(t)
	f.clear(t, "pk-a")
	f.clear(t, "pk-b")
	f.copyOrders(t, testHooks{})
	files := f.files(t)
	good, path := must(os.ReadFile(filepath.Join(f.dir, files[0]))), filepath.Join(f.dir, files[0])
	flipped := slices.Clone(good)
	flipped[len(good)/2] ^= 1
	for what, spoil := range map[string]func() error{
		"a bit":   func() error { return os.WriteFile(path, flipped, 0o600) },
		"cut":     func() error { return os.WriteFile(path, good[:len(good)-1], 0o600) },
		"longer":  func() error { return os.WriteFile(path, append(slices.Clone(good), '\n'), 0o600) },
		"empty":   func() error { return os.WriteFile(path, nil, 0o600) },
		"missing": func() error { return os.Remove(path) },
	} {
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		if c := f.copyOrders(t, testHooks{}); c.Written != 1 || c.Error != "" || f.missing(t, c) != 0 || string(must(os.ReadFile(path))) != string(good) {
			t.Errorf("%s: %+v", what, c)
		}
	}
	id := orderName.FindStringSubmatch(files[0])[1]
	if _, err := f.pool.Exec(context.Background(), `UPDATE context_call_archive_erasures SET scopes = '{pk-other}' WHERE deletion_id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	f.clear(t, "pk-gone")
	if c := f.copyOrders(t, testHooks{}); c.Written != 1 || !strings.Contains(c.Error, files[0]+" is whole and does not say") || f.missing(t, c) != 1 || string(must(os.ReadFile(path))) != string(good) {
		t.Errorf("a whole file that says something else: %+v, %d missing", c, f.missing(t, c))
	}
	// Out of the way, as the message says, the catalog's is written.
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if c := f.copyOrders(t, testHooks{}); c.Error != "" || f.missing(t, c) != 0 {
		t.Errorf("out of the way: %+v", c)
	}
}

// bending is a disk that says it has written what it was given, and has not.
type bending struct{ disk }

func (d bending) Create(name string) (outFile, error) {
	f, err := d.disk.Create(name)
	return bendingFile{f}, err
}

type bendingFile struct{ outFile }

func (f bendingFile) Write(p []byte) (int, error) {
	q := slices.Clone(p)
	q[0] ^= 1
	return f.outFile.Write(q)
}

// A file gets its name only when the disk gives back what was written.
func TestACopyIsReadBack(t *testing.T) {
	f := newPackFixture(t)
	f.clear(t, "pk-a")
	c := f.copyOrders(t, testHooks{disk: func(d disk) disk { return bending{d} }})
	if files := f.files(t); len(files) != 0 || !strings.Contains(c.Error, "read back") || f.missing(t, c) != 1 {
		t.Errorf("%+v, files %v", c, files)
	}
}

// recording is a recorder whose copies go through ask, installed as ctxd's.
func (f *packFixture) recording(t testing.TB, ask func(context.Context) (record.CopiedOrders, error)) *record.Recorder {
	t.Helper()
	r := record.New(record.Options{Pool: f.pool, Policy: func() record.Policy { return record.Policy{} }, JanitorEvery: time.Hour, CopyOrders: ask})
	record.Install(r)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done; record.Install(nil) })
	return r
}

func notCopied(s *callarchive.OrderCopies) int64 {
	if s == nil {
		return -1
	}
	return known(s.NotCopied)
}

// known is a number of the status, -1 when that says that it is not known.
func known(n *int64) int64 {
	if n == nil {
		return -1
	}
	return *n
}

// A directory that does not answer holds up no deletion, and the orders count as missing at
// once. When it answers they are copied without another word.
func TestNoDeletionWaitsForTheDirectory(t *testing.T) {
	f := newPackFixture(t)
	ctx, hangs, asked := context.Background(), make(chan struct{}), make(chan struct{}, 10)
	r := f.recording(t, func(context.Context) (record.CopiedOrders, error) {
		asked <- struct{}{}
		<-hangs
		c, err := CopyOrders(ctx, f.options(testHooks{}))
		if err != nil {
			return record.CopiedOrders{}, err
		}
		return record.CopiedOrders{Orders: c.Orders, Incomplete: c.Incomplete, Error: c.Error}, nil
	})
	answer := sync.OnceFunc(func() { close(hangs) })
	t.Cleanup(answer) // before the recorder is waited for
	<-asked           // the run at the start hangs
	for i := range int64(3) {
		f.clear(t, "pk-b")
		record.OrdersGiven(ctx)
		until(t, "the orders are counted", func() bool { return notCopied(r.Stats().OrderCopies) == i+1 })
	}
	if files := f.files(t); len(files) != 0 {
		t.Errorf("files %v", files)
	}
	answer()
	until(t, "the orders are copied", func() bool { return notCopied(r.Stats().OrderCopies) == 0 })
	if s := r.Stats().OrderCopies; known(s.Orders) != 3 || s.Error != "" || len(f.files(t)) != 3 {
		t.Errorf("%+v, files %v", s, f.files(t))
	}
	f.clear(t, "pk-a")
	record.OrdersGiven(ctx)
	until(t, "the next one is copied behind it", func() bool { return len(f.files(t)) == 4 && notCopied(r.Stats().OrderCopies) == 0 })
}

// What a failure leaves known: beside another run what was copied, else nothing.
func TestWhatIsNotKnownIsNotCopied(t *testing.T) {
	f := newPackFixture(t)
	ctx := context.Background()
	f.clear(t, "pk-a")
	var next error
	r := f.recording(t, func(context.Context) (record.CopiedOrders, error) { return record.CopiedOrders{Orders: 1}, next })
	until(t, "the first run", func() bool { return notCopied(r.Stats().OrderCopies) == 0 })
	for _, c := range []struct {
		err  error
		want int64
	}{{busy("a run"), 0}, {refuse("no marker: is the disk mounted?"), 1}, {nil, 0}, {&Refusal{Reason: "silent", Silent: true}, 1}} {
		next = c.err
		record.OrdersGiven(ctx)
		until(t, fmt.Sprintf("the status behind %v", c.err), func() bool {
			s := r.Stats().OrderCopies
			return notCopied(s) == c.want && (c.err == nil) == (s.Error == "") && (c.err == nil || s.Error == c.err.Error())
		})
	}
	// An instance without a directory says that it cannot know, once another one has one.
	bare := func(directory string) *callarchive.OrderCopies {
		counted := make(chan struct{}, 1)
		b := record.New(record.Options{Pool: f.pool, Policy: func() record.Policy { return record.Policy{} }, JanitorEvery: time.Hour, Directory: directory,
			Check: func(context.Context) (callarchive.FileCheck, []callarchive.UnfitFile, error) { // comes behind the count
				counted <- struct{}{}
				return callarchive.FileCheck{}, nil, nil
			}})
		of, stop := context.WithCancel(ctx)
		defer stop()
		go b.Run(of)
		<-counted
		return b.Stats().OrderCopies
	}
	if s := bare(""); s != nil {
		t.Errorf("no instance has a directory: %+v", s)
	}
	// One that nothing could open yet is one for which orders wait.
	if err := store.IntendArchiveStore(ctx, f.pool, "/nowhere"); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"another one has one that nothing could open", "another one has one"} {
		if s := bare(""); s == nil || s.NotCopied != nil || known(s.Orders) != 1 || !strings.Contains(s.Error, "this instance has no archive.cold_dir") {
			t.Errorf("%s: %+v", when, s)
		}
		f.copyOrders(t, testHooks{})
	}
	if s := bare(f.dir); s == nil || s.NotCopied != nil || known(s.Orders) != 1 || !strings.Contains(s.Error, "cannot start the process that works there") {
		t.Errorf("this one has a directory and no worker: %+v", s)
	}
}

// standsStill is a disk whose files never come to be on it.
type standsStill struct{ disk }

func (d standsStill) Create(name string) (outFile, error) {
	f, err := d.disk.Create(name)
	if !strings.HasSuffix(name, orderSuffix+tmpSuffix) { // the marker of the directory
		return f, err
	}
	return standingFile{f}, err
}

type standingFile struct{ outFile }

func (standingFile) Sync() error {
	fmt.Printf("\nat step %d\n", copyingOrders)
	select {}
}

// The server starts a child for the copies, and none without an order.
func TestTheWorkerCopiesOrders(t *testing.T) {
	f := newPackFixture(t)
	life := context.Background()
	if c, err := (&Worker{Argv: []string{"/nowhere"}, Life: life}).CopyOrders(life, f.pool); err != nil || c.Orders != 0 {
		t.Errorf("without an order: %+v %v", c, err)
	}
	f.clear(t, "pk-a")
	t.Setenv("WORKER_CHILD", "orders")
	w := &Worker{Argv: []string{os.Args[0], "-test.run=^TestWorkerChild$"}, Life: life}
	if c, err := w.CopyOrders(life, f.pool); err != nil || c.Orders != 3 || !slices.Equal(c.Incomplete, []string{"a"}) || c.Error != "one is not" {
		t.Errorf("%+v %v", c, err)
	}
	t.Setenv("WORKER_CHILD", "of a rewrite")
	if _, err := w.CopyOrders(life, f.pool); !errors.Is(err, errNoAnswer) {
		t.Errorf("the answer to a rewrite: %v", err)
	}
	// What the child does, by the way of its stdin and stdout.
	var out strings.Builder
	if err := RunWorker(life, f.options(testHooks{}), Request{Orders: true}, &out); err != nil || !strings.Contains(out.String(), `"orders":{"orders":1,`) {
		t.Errorf("%s %v", out.String(), err)
	}
}

// The child is killed while it writes; its lock ends with it, and the next run goes on.
func TestKilledWhileCopying(t *testing.T) {
	f := newPackFixture(t)
	f.clear(t, "pk-a")
	f.child(t, copyingOrders).kill()
	until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
	if files := f.files(t); len(files) != 1 || !strings.HasSuffix(files[0], orderSuffix+tmpSuffix) {
		t.Errorf("files %v, want the one it was writing", files)
	}
	if c := f.copyOrders(t, testHooks{}); f.missing(t, c) != 0 || len(f.files(t)) != 1 || !strings.HasSuffix(f.files(t)[0], orderSuffix) {
		t.Errorf("%+v, files %v", c, f.files(t))
	}
}
