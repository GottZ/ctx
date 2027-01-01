package cold

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/store"
)

// Signs of life of the child. A directory that does not answer, a network share or a
// disk that is dying, holds the thread that asked it in the kernel, where no signal
// reaches it and no deadline of the child either. The child has other threads: one of
// them says at a steady pace which call of the directory is open, since when, and how
// much was moved. Everything else a run does, the database above all, is not looked at:
// the server would stand before the same database.
//
// The server holds that against two times. One is what the run had taken when the call
// began: a call has less to do than all before it together, also an fsync, which writes
// what the run has written. The other is the time between two runs of the archive's
// janitor (Worker.Every). A call that is over both is taken for one that does not come
// back. The server learns of it from the next pulse, and two of them come in that time:
// so it is found out up to half of it later, which is one and a half of it for a call at
// the start of a run. That costs the janitor a run. The
// one that waits for the call comes to its end that much later, and one that finds the
// run lock taken meanwhile drops no day behind the first that needs a file. Neither time
// is a limit of the work: a run that moves is waited for however long it takes, and one
// that is silent is not stopped. It goes on by itself when the directory answers, with
// all its checks still before it, and can fail then as any other: nobody waits for it, so
// the log says what came of it (follower.end), and a day that it was to pack is owed a
// file as before (owe).

// Pulse is such a sign.
type Pulse struct {
	Doing string        `json:"doing,omitempty"` // "": no call of the directory is open
	File  string        `json:"file,omitempty"`
	Lasts time.Duration `json:"lasts,omitempty"` // the call, up to now: no clock of the day is asked
	Bytes int64         `json:"bytes"`
}

// life is what a run does to the directory at this moment. A nil one keeps nothing.
type life struct {
	mu    sync.Mutex
	now   Pulse
	since time.Time // of the call
}

// during runs a call of the directory; n are the bytes it moved.
func (l *life) during(doing, file string, call func() (n int, err error)) (int, error) {
	if l == nil {
		return call()
	}
	l.mu.Lock()
	l.now.Doing, l.now.File, l.since = doing, file, time.Now()
	l.mu.Unlock()
	n, err := call()
	l.mu.Lock()
	l.now.Doing, l.now.File = "", ""
	l.now.Bytes += int64(n)
	l.mu.Unlock()
	return n, err
}

// call is during for a call that moves nothing.
func (l *life) call(doing, file string, call func() error) error {
	_, err := l.during(doing, file, func() (int, error) { return 0, call() })
	return err
}

// tell writes a pulse at once and then every so often, until the function it returns is
// called, and one more then: what the process still needs to its end is counted from there,
// and not from a pulse that was half as long ago as it takes to be silent.
func (l *life) tell(out io.Writer, every time.Duration) (end func()) {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		enc := json.NewEncoder(out)
		for ended := false; ; {
			l.mu.Lock()
			now := l.now
			if now.Doing != "" {
				now.Lasts = time.Since(l.since)
			}
			l.mu.Unlock()
			_ = enc.Encode(Answer{Pulse: &now}) // nobody listens any more: the run goes on
			if ended {
				return
			}
			select {
			case <-stop:
				ended = true
			case <-t.C:
			}
		}
	}()
	return func() { close(stop); <-done }
}

// watchedDisk is a disk whose every call is seen from outside.
type watchedDisk struct {
	disk
	life *life
}

func (d watchedDisk) Create(name string) (f outFile, err error) {
	if err := d.life.call("create", name, func() error { f, err = d.disk.Create(name); return err }); err != nil {
		return nil, err
	}
	return watchedFile{f, d.life, name}, nil
}

func (d watchedDisk) Publish(from, to string) error {
	return d.life.call("name", to, func() error { return d.disk.Publish(from, to) })
}

func (d watchedDisk) Replace(from, to string) error {
	return d.life.call("name", to, func() error { return d.disk.Replace(from, to) })
}

func (d watchedDisk) Names() (names []string, err error) {
	err = d.life.call("list", "", func() error { names, err = d.disk.Names(); return err })
	return names, err
}

func (d watchedDisk) Sync() error { return d.life.call("sync the names", "", d.disk.Sync) }

func (d watchedDisk) Open(name string) (f io.ReadCloser, err error) {
	if err := d.life.call("open", name, func() error { f, err = d.disk.Open(name); return err }); err != nil {
		return nil, err
	}
	return watchedReader{f, d.life, name}, nil
}

func (d watchedDisk) Stat(name string) (st fs.FileInfo, err error) {
	err = d.life.call("look at", name, func() error { st, err = d.disk.Stat(name); return err })
	return st, err
}

func (d watchedDisk) Remove(name string) error {
	return d.life.call("remove", name, func() error { return d.disk.Remove(name) })
}

func (d watchedDisk) Free() (n uint64, known bool, err error) {
	err = d.life.call("ask for its free space", "", func() error { n, known, err = d.disk.Free(); return err })
	return n, known, err
}

type watchedFile struct {
	outFile
	life *life
	name string
}

func (f watchedFile) Write(p []byte) (int, error) {
	return f.life.during("write", f.name, func() (int, error) { return f.outFile.Write(p) })
}
func (f watchedFile) Sync() error  { return f.life.call("sync", f.name, f.outFile.Sync) }
func (f watchedFile) Close() error { return f.life.call("close", f.name, f.outFile.Close) }

type watchedReader struct {
	io.ReadCloser
	life *life
	name string
}

func (f watchedReader) Read(p []byte) (int, error) {
	return f.life.during("read", f.name, func() (int, error) { return f.ReadCloser.Read(p) })
}
func (f watchedReader) Close() error { return f.life.call("close", f.name, f.ReadCloser.Close) }

// Watch knows the runs that are silent. A process has one for all its Workers: they work in
// one directory. More than one is there when the second began before the first fell silent.
type Watch struct {
	mu     sync.Mutex
	silent []*callarchive.SilentRun
}

// Silent is the run that has been silent the longest; nil: none is.
func (w *Watch) Silent() *callarchive.SilentRun {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.silent) == 0 {
		return nil
	}
	return w.silent[0]
}

func (w *Watch) enter(s *callarchive.SilentRun) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.silent = append(w.silent, s)
}

func (w *Watch) leave(s *callarchive.SilentRun) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.silent = slices.DeleteFunc(w.silent, func(o *callarchive.SilentRun) bool { return o == s })
}

// silent refuses q for as long as s is silent. begun: s is the run of q; without it
// another one stands before q, which was not begun.
func silent(s *callarchive.SilentRun, q Request, begun bool) error {
	then := "This one was not begun: ask again when it moves again or has ended"
	if begun {
		then = "It goes on by itself when the directory answers, and the log says what came of it then"
	}
	if q.owed {
		then += ". " + DayStays
	}
	return &Refusal{Silent: true, Reason: fmt.Sprintf("the packing process has been %s: does the directory of the archive's files answer? No other run begins until it moves again or has ended. %s", s, then)}
}

// follower reads the child's stdout and holds its pulses against the time.
type follower struct {
	ctx   context.Context
	watch *Watch
	every time.Duration
	asked Request // what the child is for
	began time.Time
	quiet chan *callarchive.SilentRun // the first time that it is silent

	line, answer []byte // written by one goroutine

	mu     sync.Mutex
	last   Pulse
	heard  time.Time   // the last pulse
	mute   *time.Timer // no pulse came for as long as every (unheard)
	late   bool        // that was so once
	silent *callarchive.SilentRun
	left   bool // nobody waits for the run any more
	ended  bool
}

// follow watches a child that began now. Without every nothing is held against the time.
func follow(ctx context.Context, w *Watch, every time.Duration, q Request) *follower {
	now := time.Now()
	f := &follower{ctx: ctx, watch: w, every: every, asked: q, began: now, heard: now, quiet: make(chan *callarchive.SilentRun, 1)}
	if every > 0 {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.mute = time.AfterFunc(every, f.unheard)
	}
	return f
}

// unheard is called when no pulse came for as long as every. The server gives it the time
// of one more: it can have stood still itself, as a machine without room or a container
// that was paused does, and has the pulse unread then.
func (f *follower) unheard() {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case time.Since(f.heard) < f.every: // one came while this waited, and has set the timer anew
	case !f.late:
		f.late = true
		f.mute.Reset(f.every / 2)
	default:
		f.falls(f.last.run(f.heard))
	}
}

// Write takes the child's stdout: a pulse a line, and the answer.
func (f *follower) Write(p []byte) (int, error) {
	f.line = append(f.line, p...)
	for {
		line, rest, whole := bytes.Cut(f.line, []byte("\n"))
		if !whole {
			return len(p), nil
		}
		var a Answer
		if json.Unmarshal(line, &a) == nil && a.Pulse != nil {
			f.pulse(*a.Pulse, time.Now())
		} else {
			f.answer = append(append(f.answer, line...), '\n')
		}
		f.line = rest
	}
}

func (f *follower) pulse(p Pulse, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last, f.heard, f.late = p, now, false
	if f.mute != nil {
		f.mute.Reset(f.every)
	}
	since := now.Add(-p.Lasts)
	switch {
	case f.every > 0 && p.Doing != "" && p.Lasts >= max(f.every, since.Sub(f.began)):
		f.falls(p.run(since))
	case f.silent != nil:
		slog.InfoContext(f.ctx, "call archive: the packing process moves again", "silent_since", f.silent.Since, "bytes", p.Bytes)
		f.watch.leave(f.silent)
		f.silent = nil
	}
}

func (p Pulse) run(since time.Time) callarchive.SilentRun {
	return callarchive.SilentRun{Since: since.UTC(), Doing: p.Doing, File: p.File, Bytes: p.Bytes}
}

// falls enters that the run is silent, once; f.mu is held.
func (f *follower) falls(s callarchive.SilentRun) {
	if f.ended || f.silent != nil {
		return
	}
	f.silent = &s
	f.watch.enter(f.silent)
	slog.WarnContext(f.ctx, "call archive: the packing process is silent, and nothing waits for it: what needs the directory of the archive's files stands still until it answers, the rest goes on",
		"since", s.Since, "doing", s.Doing, "file", s.File, "bytes", s.Bytes)
	if !f.left {
		f.left = true
		f.quiet <- f.silent
	}
}

// end is called when the child has ended, with what came of it: when nobody waits for
// that any more, the log has it.
func (f *follower) end(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = true
	if f.mute != nil {
		f.mute.Stop()
	}
	f.watch.leave(f.silent)
	if !f.left {
		return
	}
	level, about := slog.LevelInfo, f.asked.about()
	if err != nil {
		level, about = slog.LevelWarn, append(about, "error", err)
		if f.asked.owed {
			about = append(about, "the_day", DayStays, "pack_it_again", store.PackCommand(f.asked.Day))
		}
	}
	slog.Log(f.ctx, level, "call archive: the packing process that was silent has ended", about...)
}
