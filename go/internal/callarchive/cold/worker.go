package cold

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os/exec"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/store"
)

// WorkerCommand is the argument that makes ctxd the child process that packs
// (cmd/ctxd, callarchivepack.go). Packing a day takes about as much memory as
// the server may take itself, for a minute. In a process of its own that memory
// is given back, and when the container is short of it the child dies and not
// the server.
const WorkerCommand = "call-archive-pack-worker"

// Request is what the server writes to the child's stdin.
type Request struct {
	Day time.Time `json:"day"`
	// Drop: take the packed day out of the table (Drop), and not Pack.
	Drop bool `json:"drop"`
	// Apply: apply the erasure orders to files (Apply); day and drop are not read.
	Apply *ApplyRequest `json:"apply,omitempty"`
	// Tidy: clear what stopped runs left (Tidy), and nothing else. First: as the first run
	// of its server, at whose start a place that never had a file gives way (openPlace).
	Tidy  bool `json:"tidy,omitempty"`
	First bool `json:"first,omitempty"`
	// Check: check one file again (Check), and nothing else.
	Check *CheckRequest `json:"check,omitempty"`
	// Orders: copy the erasure orders (CopyOrders), and nothing else.
	Orders bool `json:"orders,omitempty"`
	// Pulse is how often the child says what it does (life.go); 0: never.
	Pulse time.Duration `json:"pulse,omitempty"`

	owed bool // of the day to pack: the catalog has it as owed a file (owe)
}

// about is what the log says of the run.
func (q Request) about() []any {
	switch {
	case q.Tidy:
		return []any{"run", "clear what stopped runs left"}
	case q.Check != nil:
		return []any{"run", "check a file"}
	case q.Orders:
		return []any{"run", "copy the erasure orders"}
	case q.Apply != nil:
		return []any{"run", "apply the erasure orders"}
	case q.Drop:
		return []any{"run", "drop the day", "day", q.Day.UTC().Format(time.DateOnly)}
	}
	return []any{"run", "pack the day", "day", q.Day.UTC().Format(time.DateOnly)}
}

// CheckRequest is Check's tried.
type CheckRequest struct {
	Tried map[string]time.Time `json:"tried,omitempty"`
}

// Answer is a line of what the child writes to stdout: a Pulse, as many as there are, and
// in the last one of the others.
type Answer struct {
	Pulse   *Pulse        `json:"pulse,omitempty"`
	Result  *Result       `json:"result,omitempty"`
	Applied *Applied      `json:"applied,omitempty"`
	Tidied  *Tidied       `json:"tidied,omitempty"`
	Checked *Checked      `json:"checked,omitempty"`
	Orders  *CopiedOrders `json:"orders,omitempty"`
	Refusal string        `json:"refusal,omitempty"`
	Busy    bool          `json:"busy,omitempty"` // of the refusal
}

// Tidied is what Tidy returned, both at once.
type Tidied struct {
	Kept  map[string]callarchive.KeptFile `json:"kept"`
	Error string                          `json:"error,omitempty"`
	// Opened: the directory was opened. With nothing left to clear it is not.
	Opened bool `json:"opened,omitempty"`
}

// ReadRequest reads the child's stdin.
func ReadRequest(r io.Reader) (Request, error) {
	var q Request
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil {
		return q, fmt.Errorf("call archive: request: %w", err)
	}
	return q, nil
}

// RunWorker does what q asks for in the child process and answers on stdout.
func RunWorker(ctx context.Context, o Options, q Request, stdout io.Writer) error {
	var a Answer
	var err error
	still := func() {}
	if q.Pulse > 0 {
		o.life = &life{}
		still = o.life.tell(stdout, q.Pulse)
	}
	switch {
	case q.Tidy:
		a.Tidied, o.first = &Tidied{}, q.First
		o.opened = &a.Tidied.Opened
		if a.Tidied.Kept, err = Tidy(ctx, o); err != nil && a.Tidied.Kept != nil {
			a.Tidied.Error, err = err.Error(), nil
		}
	case q.Check != nil:
		a.Checked, err = Check(ctx, o, q.Check.Tried)
	case q.Orders:
		a.Orders, err = CopyOrders(ctx, o)
	case q.Apply != nil:
		a.Applied, err = Apply(ctx, o, *q.Apply)
	case q.Drop:
		a.Result, err = Drop(ctx, o, q.Day)
	default:
		a.Result, err = Pack(ctx, o, q.Day)
	}
	still()
	var no *Refusal
	switch {
	case errors.As(err, &no):
		a = Answer{Refusal: err.Error(), Busy: no.Busy}
	case err != nil:
		return err
	}
	return json.NewEncoder(stdout).Encode(a)
}

// Worker runs Pack, Drop, Apply, Tidy, Check and CopyOrders in a child process of the server.
type Worker struct {
	// Argv is the child's command line: this binary and WorkerCommand.
	Argv []string
	// Pool: a day that is to be packed is entered in the catalog before the child is
	// started, which can fail or hang as well (owe). nil: the child alone enters it.
	Pool *pgxpool.Pool
	// Life ends when the server shuts down; a run in progress then stops and
	// takes back what it has written.
	Life context.Context
	// Every is the time between two runs of the archive's janitor, against which the
	// silence of a child is held (life.go); 0: who asks waits for it to the end.
	Every time.Duration
	// Watch has the run that is silent, for every Worker of the process.
	Watch *Watch
	// Dir is the directory that the server was started with, for Tidy to enter; "": it does
	// not.
	Dir string

	opened atomic.Bool // Tidy has opened the directory since the start
}

// stderrTail is how much an error carries of what the child wrote to stderr beside its
// log, the end of it.
const stderrTail = 4096

// Pack packs day. It does not end with ctx: whoever asked may be gone, and the
// work of a minute is still worth having. Ctx's values go along. A failure is a
// StaysError once the day is owed a file.
func (w *Worker) Pack(ctx context.Context, day time.Time) (*Result, error) {
	q := Request{Day: day}
	if w.Pool != nil {
		of, end := w.living(ctx)
		defer end()
		var err error
		if q.owed, err = owe(of, w.Pool, day); err != nil {
			return nil, err
		}
	}
	res, err := result(w.run(ctx, q))
	var no *Refusal
	if q.owed && err != nil && !errors.As(err, &no) && stillOwed(ctx, w.Pool, day) {
		err = &StaysError{err}
	}
	return res, err
}

// Drop takes the packed day out of the table, as Pack packs it.
func (w *Worker) Drop(ctx context.Context, day time.Time) (*Result, error) {
	return result(w.run(ctx, Request{Day: day, Drop: true}))
}

// Apply applies the erasure orders to the files q asks for, as Pack packs.
func (w *Worker) Apply(ctx context.Context, q ApplyRequest) (*Applied, error) {
	a, err := w.run(ctx, Request{Apply: &q})
	if err == nil && a.Applied == nil {
		err = errNoAnswer
	}
	return a.Applied, err
}

// Tidy clears what stopped runs left, as Pack packs: the file of one is read whole
// before it goes. Without anything left, which is nearly always, it starts nothing, once
// the catalog knows a place for files and that has had one, or the directory was opened.
// Before all that it sees to it that the catalog has the directory (store.IntendArchiveStore),
// which it does not when that failed at the start.
func (w *Worker) Tidy(ctx context.Context, pool *pgxpool.Pool) (map[string]callarchive.KeptFile, error) {
	if w.Dir != "" {
		if err := store.IntendArchiveStore(ctx, pool, w.Dir); err != nil {
			return nil, err
		}
	}
	first, err := w.first(ctx, pool)
	if err != nil {
		return nil, err
	}
	left, err := toTidy(ctx, pool, first)
	if err != nil {
		return nil, err
	}
	if !left {
		return map[string]callarchive.KeptFile{}, nil
	}
	a, err := w.run(ctx, Request{Tidy: true, First: first})
	switch {
	case err != nil:
		return nil, err
	case a.Tidied == nil:
		return nil, errNoAnswer
	case a.Tidied.Error != "":
		err = errors.New(a.Tidied.Error)
	}
	return a.Tidied.Kept, err
}

// first: no run of this server has opened its directory yet, and there is no other ctxd that
// has one, or may have one, which can be the right one.
func (w *Worker) first(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	if w.opened.Load() {
		return false, nil
	}
	return aloneWithADirectory(ctx, pool)
}

// aloneWithADirectory: there is no other ctxd that has a directory, or may have one.
func aloneWithADirectory(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	o, err := instances.ReadOthers(ctx, pool)
	return len(o.ArchiveDir)+len(o.ArchiveDirUnsaid)+len(o.Older) == 0, err
}

// Check has the file checked whose last check is the longest ago, as Pack packs.
func (w *Worker) Check(ctx context.Context, tried map[string]time.Time) (*Checked, error) {
	a, err := w.run(ctx, Request{Check: &CheckRequest{Tried: tried}})
	if err == nil && a.Checked == nil {
		err = errNoAnswer
	}
	return a.Checked, err
}

// CopyOrders copies the erasure orders, as Pack packs. Without one in the catalog it starts
// nothing.
func (w *Worker) CopyOrders(ctx context.Context, pool *pgxpool.Pool) (*CopiedOrders, error) {
	if all, _, err := store.CountArchiveOrders(ctx, pool, 0, nil); err != nil || all == 0 {
		return &CopiedOrders{}, err
	}
	a, err := w.run(ctx, Request{Orders: true})
	if err == nil && a.Orders == nil {
		err = errNoAnswer
	}
	return a.Orders, err
}

var errNoAnswer = errors.New("call archive: the packing process answered something else")

func result(a Answer, err error) (*Result, error) {
	if err == nil && a.Result == nil {
		err = errNoAnswer
	}
	return a.Result, err
}

// living is ctx without its end: what is done under it ends with the server.
func (w *Worker) living(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(w.Life, cancel)
	return ctx, func() { stop(); cancel() }
}

// run starts a child for q and waits for its answer, or until it is silent: then the
// child is left to itself, and until it moves again no other is started, which would come
// to stand beside it.
func (w *Worker) run(ctx context.Context, q Request) (Answer, error) {
	if s := w.Watch.Silent(); s != nil {
		return Answer{}, silent(s, q, false)
	}
	q.Pulse = w.Every / 2 // so that one that is late is not one that is missing
	in, err := json.Marshal(q)
	if err != nil {
		return Answer{}, err
	}
	ctx, end := w.living(ctx)
	type outcome struct {
		a   Answer
		err error
	}
	ended := make(chan outcome, 1)
	f := follow(ctx, w.Watch, w.Every, q)
	go func() {
		defer end()
		a, err := w.child(ctx, in, f)
		if a.Tidied != nil && a.Tidied.Opened { // also when nobody waits for it any more
			w.opened.Store(true)
		}
		f.end(err)
		ended <- outcome{a, err}
	}()
	select {
	case o := <-ended:
		return o.a, o.err
	case s := <-f.quiet:
		return Answer{}, silent(s, q, true)
	}
}

// child runs the child to its end.
func (w *Worker) child(ctx context.Context, in []byte, out *follower) (a Answer, err error) {
	log := &childLog{ctx: ctx}
	cmd := exec.CommandContext(ctx, w.Argv[0], w.Argv[1:]...) //nolint:gosec // G204: the server's own binary, never request input
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), out, log
	// The child gets the time to clean up that it takes itself, then it is
	// killed; the next run cleans up after a killed one.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = cleanupGrace
	err = cmd.Run()
	other := log.end()
	if err != nil {
		return a, fmt.Errorf("call archive: the packing process: %w (it says: %s)", err, other)
	}
	if len(other) > 0 {
		slog.InfoContext(ctx, "call archive: the packing process", "says", string(other))
	}
	answer := append(out.answer, out.line...) //nolint:gocritic // the child has ended
	if err := json.Unmarshal(answer, &a); err != nil || (a.Result == nil && a.Applied == nil && a.Tidied == nil && a.Checked == nil && a.Orders == nil) == (a.Refusal == "") {
		return a, fmt.Errorf("call archive: the packing process gave no answer (%v): %.200q", err, answer) //nolint:errorlint // no case of its own
	}
	if a.Refusal != "" {
		return a, &Refusal{Reason: a.Refusal, Busy: a.Busy}
	}
	return a, nil
}

// childLog is the child's stderr. Each record of its log becomes one of the server's
// when it is written, with its level and all it says, so none is lost, however many
// there are. What is no record, the reason of a failure or the trace of a crash, is
// kept for the error.
type childLog struct {
	ctx   context.Context
	line  []byte // the one that has no end yet
	other []byte
}

func (l *childLog) Write(p []byte) (int, error) {
	l.line = append(l.line, p...)
	for {
		line, rest, whole := bytes.Cut(l.line, []byte("\n"))
		if !whole {
			return len(p), nil
		}
		l.take(line)
		l.line = rest
	}
}

func (l *childLog) take(line []byte) {
	var record map[string]any
	var level slog.Level
	if json.Unmarshal(line, &record) == nil {
		name, _ := record[slog.LevelKey].(string)
		text, isText := record[slog.MessageKey].(string)
		if isText && level.UnmarshalText([]byte(name)) == nil {
			about := []any{"by", "the packing process"}
			for _, key := range slices.Sorted(maps.Keys(record)) {
				if key != slog.TimeKey && key != slog.LevelKey && key != slog.MessageKey {
					about = append(about, key, record[key])
				}
			}
			slog.Log(l.ctx, level, text, about...)
			return
		}
	}
	l.other = append(append(l.other, line...), '\n')
}

// end is the end of what was no record, when the child has ended.
func (l *childLog) end() []byte {
	if len(l.line) > 0 {
		l.take(l.line)
	}
	return bytes.TrimSpace(l.other[max(0, len(l.other)-stderrTail):])
}

// What packing takes, measured on days as large as real ones and on rows as large
// as the limit lets through (TestPackCost): packBase with small rows, most of it
// the 128 MiB window of the file, which the encoder keeps twice; and for a large
// row up to eight times its line, in the forms it passes through on its way from
// the table to the file. The ninth part is room.
const (
	packBase = 320 << 20
	perLine  = 9
)

// LimitMemory fits the process to what its container leaves beside the server
// and returns Options.Memory.
func LimitMemory() int64 { return limitMemory(containerMemory(), debug.SetMemoryLimit(-1)) }

func limitMemory(container, server int64) int64 {
	debug.SetGCPercent(50) // half the garbage of the default, at no more time
	left := memoryLeft(container, server)
	if left == 0 {
		return 0
	}
	debug.SetMemoryLimit(left)
	if left <= packBase {
		return -1
	}
	return (left - packBase) / perLine
}

// memoryLeft is the container's limit without the part that is the server's:
// its GOMEMLIMIT, which the child inherits. A server without one gets half. 0:
// there is no limit, or it is not known.
func memoryLeft(container, server int64) int64 {
	switch {
	case container <= 0:
		return 0
	case server >= container: // math.MaxInt64: the server has none
		return container / 2
	}
	return container - server
}
