package cold

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
	// Tidy: clear what stopped runs left (Tidy), and nothing else.
	Tidy bool `json:"tidy,omitempty"`
}

// Answer is what the child writes to stdout. One of the four is set.
type Answer struct {
	Result  *Result  `json:"result,omitempty"`
	Applied *Applied `json:"applied,omitempty"`
	Tidied  bool     `json:"tidied,omitempty"`
	Refusal string   `json:"refusal,omitempty"`
	Busy    bool     `json:"busy,omitempty"` // of the refusal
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
	switch {
	case q.Tidy:
		err = Tidy(ctx, o)
		a.Tidied = err == nil
	case q.Apply != nil:
		a.Applied, err = Apply(ctx, o, *q.Apply)
	case q.Drop:
		a.Result, err = Drop(ctx, o, q.Day)
	default:
		a.Result, err = Pack(ctx, o, q.Day)
	}
	var no *Refusal
	switch {
	case errors.As(err, &no):
		a = Answer{Refusal: err.Error(), Busy: no.Busy}
	case err != nil:
		return err
	}
	return json.NewEncoder(stdout).Encode(a)
}

// Worker runs Pack, Drop, Apply and Tidy in a child process of the server.
type Worker struct {
	// Argv is the child's command line: this binary and WorkerCommand.
	Argv []string
	// Life ends when the server shuts down; a run in progress then stops and
	// takes back what it has written.
	Life context.Context
}

// stderrTail is how much of the child's log an error carries, its end.
const stderrTail = 4096

// Pack packs day. It does not end with ctx: whoever asked may be gone, and the
// work of a minute is still worth having. Ctx's values go along.
func (w *Worker) Pack(ctx context.Context, day time.Time) (*Result, error) {
	return result(w.run(ctx, Request{Day: day}))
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
// before it goes. Without anything left, which is nearly always, it starts nothing.
func (w *Worker) Tidy(ctx context.Context, pool *pgxpool.Pool) error {
	left, err := stoppedAttempts(ctx, pool)
	if err != nil || !left {
		return err
	}
	a, err := w.run(ctx, Request{Tidy: true})
	if err == nil && !a.Tidied {
		err = errNoAnswer
	}
	return err
}

var errNoAnswer = errors.New("call archive: the packing process answered something else")

func result(a Answer, err error) (*Result, error) {
	if err == nil && a.Result == nil {
		err = errNoAnswer
	}
	return a.Result, err
}

func (w *Worker) run(ctx context.Context, q Request) (a Answer, err error) {
	in, err := json.Marshal(q)
	if err != nil {
		return a, err
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(w.Life, cancel)()

	var out, log bytes.Buffer
	cmd := exec.CommandContext(ctx, w.Argv[0], w.Argv[1:]...) //nolint:gosec // G204: the server's own binary, never request input
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), &out, &log
	// The child gets the time to clean up that it takes itself, then it is
	// killed; the next run cleans up after a killed one.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = cleanupGrace
	err = cmd.Run()
	tail := bytes.TrimSpace(log.Bytes()[max(0, log.Len()-stderrTail):])
	if err != nil {
		return a, fmt.Errorf("call archive: the packing process: %w (its log: %s)", err, tail)
	}
	if len(tail) > 0 {
		level := slog.LevelInfo
		if bytes.Contains(tail, []byte(`"level":"WARN"`)) {
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "call archive: the packing process", "log", string(tail))
	}
	if err := json.Unmarshal(out.Bytes(), &a); err != nil || (a.Result == nil && a.Applied == nil && !a.Tidied) == (a.Refusal == "") {
		return a, fmt.Errorf("call archive: the packing process gave no answer (%v): %.200q", err, out.Bytes()) //nolint:errorlint // no case of its own
	}
	if a.Refusal != "" {
		return a, &Refusal{Reason: a.Refusal, Busy: a.Busy}
	}
	return a, nil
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
