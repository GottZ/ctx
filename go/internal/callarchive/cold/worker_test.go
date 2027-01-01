package cold

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/testtree"
)

// TestMemoryLeft: the child takes what the container has beyond the server's
// share, never the server's.
func TestMemoryLeft(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct{ container, server, want int64 }{
		{1536 * mib, 768 * mib, 768 * mib}, // as shipped
		{4096 * mib, 768 * mib, 3328 * mib},
		{1536 * mib, math.MaxInt64, 768 * mib}, // no GOMEMLIMIT
		{512 * mib, 768 * mib, 256 * mib},      // one that the container does not hold
		{0, 768 * mib, 0},
	} {
		if got := memoryLeft(c.container, c.server); got != c.want {
			t.Errorf("container %d, server %d: %d, want %d", c.container, c.server, got, c.want)
		}
	}
}

// TestPackWithoutMemory: a container too small to pack in says so before
// anything is opened.
func TestPackWithoutMemory(t *testing.T) {
	_, err := (&run{Options: Options{Memory: -1}}).pack(context.Background())
	var no *Refusal
	if !errors.As(err, &no) || !strings.Contains(no.Reason, "320 MiB") {
		t.Errorf("%v", err)
	}
}

// TestPublishTakesNoName: a file never takes the name of another.
func TestPublishTakesNoName(t *testing.T) {
	dir := testtree.Scratch(t)
	d, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.root.Close() }()
	for _, name := range []string{"new", "old"} {
		if err := write(d, name, func(w io.Writer) error { _, err := io.WriteString(w, name); return err }); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Publish("new", "old"); !errors.Is(err, os.ErrExist) {
		t.Errorf("the name of another file: %v", err)
	}
	if _, err := d.Create("old"); !errors.Is(err, os.ErrExist) {
		t.Errorf("a new file under the name of another: %v", err)
	}
	for _, name := range []string{"new", "old"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != name {
			t.Errorf("%s holds %q (%v)", name, b, err)
		}
	}
}

// TestNamesStayInside: a name of a run never leads out of the directory, not
// over a link that somebody put there either.
func TestNamesStayInside(t *testing.T) {
	dir, outside := testtree.Scratch(t), testtree.Scratch(t)
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.root.Close() }()
	if err := os.Symlink(outside, filepath.Join(dir, "way")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"way/x", "../x", victim} {
		if _, err := d.Create(name); err == nil {
			t.Errorf("created %s", name)
		}
	}
	for _, name := range []string{"way/victim", "../" + filepath.Base(outside) + "/victim", victim} {
		if err := d.Remove(name); err == nil {
			t.Errorf("removed %s", name)
		}
		if _, err := d.Open(name); err == nil {
			t.Errorf("opened %s", name)
		}
	}
	if err := d.Remove("link"); err != nil { // the link, not what it names
		t.Error(err)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "mine" {
		t.Errorf("the file outside: %q (%v)", b, err)
	}
}

// The server's side of the child.

// TestWorkerChild is not a test: it is the child that TestWorker starts.
func TestWorkerChild(t *testing.T) {
	mode := os.Getenv("WORKER_CHILD")
	if mode == "" {
		t.Skip("a child of TestWorker")
	}
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "answer":
		if string(in) != `{"day":"2026-12-10T00:00:00Z","drop":false}` {
			t.Fatalf("stdin %s", in)
		}
		_, _ = os.Stdout.WriteString(`{"result":{"file":"f","rows":3}}`)
	case "refuse":
		_, _ = os.Stdout.WriteString(`{"refusal":"not today"}`)
	case "busy drop":
		if string(in) != `{"day":"2026-12-10T00:00:00Z","drop":true}` {
			t.Fatalf("stdin %s", in)
		}
		_, _ = os.Stdout.WriteString(`{"refusal":"held","busy":true}`)
	case "apply":
		if string(in) != `{"day":"0001-01-01T00:00:00Z","drop":false,"apply":{"archive":"a"}}` {
			t.Fatalf("stdin %s", in)
		}
		_, _ = os.Stdout.WriteString(`{"applied":{"files":[{"file":"g","rows_removed":2}]}}`)
	case "tidy":
		if string(in) != `{"day":"0001-01-01T00:00:00Z","drop":false,"tidy":true}` {
			t.Fatalf("stdin %s", in)
		}
		_, _ = os.Stdout.WriteString(`{"tidied":{"kept":{"a":{"file":"f"}}}}`)
	case "orders":
		if string(in) != `{"day":"0001-01-01T00:00:00Z","drop":false,"orders":true}` {
			t.Fatalf("stdin %s", in)
		}
		_, _ = os.Stdout.WriteString(`{"orders":{"orders":3,"incomplete":["a"],"error":"one is not"}}`)
	case "tidy beside a run":
		_, _ = os.Stdout.WriteString(`{"tidied":{"kept":null}}`)
	case "tidy in part":
		_, _ = os.Stdout.WriteString(`{"tidied":{"kept":{"a":{"file":"f"}},"error":"a rewrite is stuck"}}`)
	case "talk":
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
		for i := range 100 {
			slog.Warn("a file stays", "file", i, "files", []string{strings.Repeat("x", 200), "y"}, "error", errors.New("why"))
		}
		_, _ = os.Stderr.WriteString("no record\n")
		slog.Info("done")
		_, _ = os.Stderr.WriteString(`{"level":"WARN"`) // the end of a crash
		_, _ = os.Stdout.WriteString(`{"result":{"file":"f"}}`)
	case "something else":
		_, _ = os.Stdout.WriteString(`{"result":{}}`)
	case "of a rewrite": // whatever was asked
		_, _ = os.Stdout.WriteString(`{"applied":{"files":[]}}`)
	case "two answers":
		_, _ = os.Stdout.WriteString(`{"tidied":{},"refusal":"and not"}`)
	case "nonsense":
		_, _ = os.Stdout.WriteString(`{}`)
	case "fail":
		_, _ = os.Stderr.WriteString("the reason")
		os.Exit(1)
	case "hang":
		// A call of the directory that comes back when the file is gone, once the child has
		// worked for a while.
		q, err := ReadRequest(bytes.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		gone := func() (int, error) {
			for _, err := os.Stat(os.Getenv("WORKER_CHILD_FILE")); err == nil; _, err = os.Stat(os.Getenv("WORKER_CHILD_FILE")) {
				time.Sleep(time.Millisecond)
			}
			return 7, nil
		}
		o := &life{}
		still := o.tell(os.Stdout, q.Pulse)
		for i := range 30 { // longer than Every together, none of them alone
			_, _ = o.during("read", fmt.Sprint(i), func() (int, error) { time.Sleep(q.Pulse / 10); return 1, nil })
		}
		_, _ = o.during("read", "f", gone)
		time.Sleep(3 * q.Pulse)
		still()
		_, _ = os.Stdout.WriteString(`{"result":{"file":"f"}}`)
	case "mute": // no pulse at all
		for _, err := os.Stat(os.Getenv("WORKER_CHILD_FILE")); err == nil; _, err = os.Stat(os.Getenv("WORKER_CHILD_FILE")) {
			time.Sleep(time.Millisecond)
		}
		_, _ = os.Stdout.WriteString(`{"refusal":"not today"}`)
	case "stop":
		// Told to stop, it cleans up and ends.
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM)
		if err := os.WriteFile(os.Getenv("WORKER_CHILD_FILE"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		<-stop
		_ = os.Remove(os.Getenv("WORKER_CHILD_FILE"))
		_, _ = os.Stderr.WriteString("cleaned up")
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWorker(t *testing.T) {
	life, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	w := &Worker{Argv: []string{os.Args[0], "-test.run=^TestWorkerChild$"}, Life: life}
	gone, leave := context.WithCancel(context.Background())
	leave() // whoever asked has left; the run goes on
	pack := func(mode string) (*Result, error) {
		t.Setenv("WORKER_CHILD", mode)
		return w.Pack(gone, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	}
	if res, err := pack("answer"); err != nil || res.File != "f" || res.Rows != 3 {
		t.Errorf("an answer: %+v %v", res, err)
	}
	var no *Refusal
	if _, err := pack("refuse"); !errors.As(err, &no) || no.Reason != "not today" || errors.Is(err, record.ErrBusy) {
		t.Errorf("a refusal: %v", err)
	}
	t.Setenv("WORKER_CHILD", "busy drop")
	if _, err := w.Drop(gone, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)); !errors.As(err, &no) || no.Reason != "held" || !errors.Is(err, record.ErrBusy) {
		t.Errorf("a refusal that goes away: %v", err)
	}
	t.Setenv("WORKER_CHILD", "apply")
	if res, err := w.Apply(gone, ApplyRequest{Archive: "a"}); err != nil || len(res.Files) != 1 || res.Files[0].RowsRemoved != 2 {
		t.Errorf("applied: %+v %v", res, err)
	}
	if res, err := pack("answer"); err != nil || res == nil {
		t.Errorf("%+v %v", res, err)
	}
	t.Setenv("WORKER_CHILD", "something else")
	if _, err := w.Apply(gone, ApplyRequest{}); !errors.Is(err, errNoAnswer) {
		t.Errorf("the answer to a packing run is taken for that to a rewrite: %v", err)
	}
	if _, err := pack("of a rewrite"); !errors.Is(err, errNoAnswer) {
		t.Errorf("the answer to a rewrite is taken for that to a packing run: %v", err)
	}
	if _, err := pack("two answers"); err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("two answers: %v", err)
	}
	if _, err := pack("nonsense"); err == nil || errors.As(err, &no) || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("no answer: %v", err)
	}
	if _, err := pack("fail"); err == nil || errors.As(err, &no) || !strings.Contains(err.Error(), "the reason") {
		t.Errorf("a failure: %v", err)
	}
	if _, err := (&Worker{Argv: []string{filepath.Join(t.TempDir(), "nope")}, Life: life}).Pack(gone, time.Now()); err == nil {
		t.Error("a child that cannot be started")
	}

	// A shutdown stops the child and leaves it the time to clean up.
	flag := filepath.Join(t.TempDir(), "flag")
	t.Setenv("WORKER_CHILD_FILE", flag)
	go func() {
		for _, err := os.Stat(flag); err != nil; _, err = os.Stat(flag) {
			time.Sleep(5 * time.Millisecond)
		}
		shutdown()
	}()
	if _, err := pack("stop"); err == nil || !strings.Contains(err.Error(), "cleaned up") {
		t.Errorf("a shutdown: %v", err)
	}
}

// TestWorkerPassesTheLogOn (F3 of the review of #922): each record of the child's log is
// one of the server's, with its level and what it says, however many there are; what is
// no record is said as well.
func TestWorkerPassesTheLogOn(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	t.Setenv("WORKER_CHILD", "talk")
	w := &Worker{Argv: []string{os.Args[0], "-test.run=^TestWorkerChild$"}, Life: context.Background()}
	if _, err := w.Pack(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 102 {
		t.Fatalf("%d lines:\n%s", len(lines), log.String())
	}
	for i, line := range lines[:100] {
		if want := fmt.Sprintf(`level=WARN msg="a file stays" by="the packing process" error=why file=%d files="[%s y]"`, i, strings.Repeat("x", 200)); !strings.HasSuffix(line, want) {
			t.Errorf("line %d: %s", i, line)
		}
	}
	if !strings.HasSuffix(lines[100], `level=INFO msg=done by="the packing process"`) || !strings.Contains(lines[101], "no record") || !strings.Contains(lines[101], "WARN") {
		t.Errorf("the end: %q", lines[100:])
	}
}

// TestASilentChild (L2 of the reviews of #913 and #927): a child that does not come back
// from a call of the directory is not waited for once the call has taken longer than all
// before it and than a run of the janitor is away. Until then, and for one that moves, it is.
// While it is silent no other is started; when it moves again, or ends, the next one is.
func TestASilentChild(t *testing.T) {
	const every = 2 * time.Second // a child under the race detector takes a while to begin
	var log syncBuffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	for mode, want := range map[string]callarchive.SilentRun{"hang": {Doing: "read", File: "f", Bytes: 30}, "mute": {}} {
		t.Run(mode, func(t *testing.T) {
			hold := filepath.Join(t.TempDir(), "hold")
			if err := os.WriteFile(hold, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WORKER_CHILD_FILE", hold)
			t.Setenv("WORKER_CHILD", mode)
			w := &Worker{Argv: []string{os.Args[0], "-test.run=^TestWorkerChild$"}, Life: context.Background(), Every: every, Watch: &Watch{}}
			began := time.Now()
			_, err := w.Pack(context.Background(), time.Now())
			took := time.Since(began)
			var no *Refusal
			if !errors.Is(err, record.ErrSilent) || errors.Is(err, record.ErrBusy) || !errors.As(err, &no) || !strings.Contains(no.Reason, "silent since") {
				t.Fatalf("%v", err)
			}
			s := w.Watch.Silent()
			if s == nil || s.Doing != want.Doing || s.File != want.File || s.Bytes != want.Bytes || s.Since.Before(began) {
				t.Fatalf("silent: %+v", s)
			}
			// 30 calls of a twentieth of every have gone before: the one that hangs has to
			// be longer than these together.
			if worked := s.Since.Sub(began); mode == "hang" && (worked < every || took < 2*worked) {
				t.Errorf("silent after %s, of which %s in calls that came back", took, worked)
			}
			other := &Worker{Argv: []string{"/nope"}, Life: context.Background(), Every: every, Watch: w.Watch}
			if _, err := other.Drop(context.Background(), time.Now()); !errors.Is(err, record.ErrSilent) {
				t.Errorf("another was started beside it: %v", err)
			}
			if mode == "hang" {
				time.Sleep(every) // two more pulses say the same: that is no other silence
			}
			if err := os.Remove(hold); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(30 * time.Second); w.Watch.Silent() != nil && time.Now().Before(end); time.Sleep(time.Millisecond) {
			}
			if _, err := other.Drop(context.Background(), time.Now()); err == nil || errors.Is(err, record.ErrSilent) {
				t.Errorf("when it is not silent any more: %v", err)
			}
			for end := time.Now().Add(30 * time.Second); !strings.Contains(log.String(), "that was silent has ended") && time.Now().Before(end); time.Sleep(time.Millisecond) {
			}
			says := []string{`level=WARN msg="call archive: the packing process is silent`, "that was silent has ended"}
			if mode == "hang" {
				says = append(says, "doing=read file=f bytes=30", "moves again")
			} else {
				says = append(says, `error="not today"`)
			}
			for _, part := range says {
				if strings.Count(log.String(), part) != 1 {
					t.Errorf("not once %q in the log:\n%s", part, log.String())
				}
			}
			log.Reset()
		})
	}
}

// TestALateCallIsNoSilence: the two times a call is held against, each alone.
func TestALateCallIsNoSilence(t *testing.T) {
	for _, c := range []struct {
		doing          string
		worked, lasts  time.Duration // before the call, and in it
		every          time.Duration
		silent, waited bool
	}{
		{"sync", 20 * time.Minute, 19 * time.Minute, 10 * time.Minute, false, true}, // it writes what 20 minutes have written
		{"sync", 20 * time.Minute, 21 * time.Minute, 10 * time.Minute, true, false},
		{"open", time.Second, 9 * time.Minute, 10 * time.Minute, false, true}, // a disk that wakes up
		{"open", time.Second, 10 * time.Minute, 10 * time.Minute, true, false},
		{"", time.Hour, 5 * time.Hour, 10 * time.Minute, false, true}, // it waits for something else
		{"open", time.Second, time.Hour, 0, false, true},
	} {
		w := &Watch{}
		f := follow(context.Background(), w, c.every, Request{})
		now := f.began.Add(c.worked + c.lasts)
		f.pulse(Pulse{Doing: c.doing, Lasts: c.lasts}, now)
		if s := w.Silent(); (s != nil) != c.silent || (len(f.quiet) == 0) != c.waited || s != nil && !s.Since.Equal(f.began.Add(c.worked)) {
			t.Errorf("%+v: silent %+v", c, s)
		}
		f.end(nil)
		if w.Silent() != nil {
			t.Errorf("%+v: silent after its end", c)
		}
	}
}

// TestALatePulseIsNoSilence: a server that stood still has the pulse unread when its timer
// goes off, so it listens once more before it takes the child for silent. One that has
// come by then counts, also when the timer went off a moment before.
func TestALatePulseIsNoSilence(t *testing.T) {
	const every = time.Hour
	w := &Watch{}
	f := follow(context.Background(), w, every, Request{})
	defer f.end(nil)
	silent := func(ago time.Duration) bool {
		f.heard = time.Now().Add(-ago)
		f.unheard()
		return w.Silent() != nil
	}
	for _, c := range []struct {
		what   string
		pulse  bool // one comes before the timer goes off
		ago    time.Duration
		silent bool
	}{
		{"the timer goes off beside a pulse", true, 0, false},
		{"the first time without one", false, every, false},
		{"it has come late", true, every, false},
		{"and none in the time of one more", false, every + every/2, true},
	} {
		if c.pulse {
			f.pulse(Pulse{}, time.Now())
		}
		if got := silent(c.ago); got != c.silent {
			t.Errorf("%s: silent %v", c.what, got)
		}
	}
}

// TestTheLastPulse: when its work is done the child says so once more, with all it did.
func TestTheLastPulse(t *testing.T) {
	var out bytes.Buffer
	l := &life{}
	end := l.tell(&out, time.Hour)
	_, _ = l.during("read", "f", func() (int, error) { return 7, nil })
	end()
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 2 || lines[1] != `{"pulse":{"bytes":7}}` {
		t.Errorf("%q", lines)
	}
}

// TestTwoSilentRuns: the end of one does not say that the other moves, and each is there
// once, however often its pulses say the same.
func TestTwoSilentRuns(t *testing.T) {
	w := &Watch{}
	a, b := follow(context.Background(), w, time.Minute, Request{}), follow(context.Background(), w, time.Minute, Request{})
	for _, f := range []*follower{b, a} {
		for n := range 3 {
			f.pulse(Pulse{Doing: "open", Lasts: time.Hour + time.Duration(n)*time.Minute}, f.began.Add(time.Hour+time.Duration(n)*time.Minute))
		}
	}
	if len(w.silent) != 2 {
		t.Errorf("%d silent runs, not two", len(w.silent))
	}
	b.end(nil)
	if s := w.Silent(); s == nil || s != a.silent {
		t.Errorf("one has ended: %+v", s)
	}
	a.pulse(Pulse{}, time.Now())
	if s := w.Silent(); s != nil {
		t.Errorf("the other moves: %+v", s)
	}
	a.end(nil)
}

// syncBuffer is a buffer that more than one goroutine writes to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.b.Reset()
}

func TestReadRequest(t *testing.T) {
	for _, bad := range []string{"", "{", `{"day":"2026-12-10"}`, `{"day":"2026-12-10T00:00:00Z","dorp":true}`} {
		if _, err := ReadRequest(bytes.NewReader([]byte(bad))); err == nil {
			t.Errorf("%q is taken for a request", bad)
		}
	}
}
