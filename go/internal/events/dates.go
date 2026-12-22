// The date pass (#451): an on-demand run over every live block that
// compares the dates it holds with those its content yields now, and writes the
// ones that differ. A content write leaves a block with its dates; the pass is
// for the blocks no write came for: written under an earlier extraction, or
// rewritten by one of the writers that ran no temporal afterwork before
// ctx had one for every writer. No LLM, no GPU; it does not yield to queries,
// like the credentials classify next door.
//
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package events

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// ErrDatesRunning rejects a second concurrent date pass.
var ErrDatesRunning = errors.New("date pass already running")

// DatesSample is one block whose dates are not those of its content.
type DatesSample struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Rows  bool   `json:"rows"` // its date rows differ; false: content_times alone
}

// DatesStatus is the in-memory state of the current/last date pass.
type DatesStatus struct {
	Running    bool          `json:"running"`
	DryRun     bool          `json:"dry_run"`
	StartedAt  time.Time     `json:"started_at,omitzero"`
	FinishedAt time.Time     `json:"finished_at,omitzero"`
	Scanned    int           `json:"scanned"`
	Stale      int           `json:"stale"`      // blocks that hold other dates than their content yields
	StaleRows  int           `json:"stale_rows"` // of these, the ones whose date rows differ
	Written    int           `json:"written"`
	Changed    int           `json:"changed"` // replaced or gone since the pass read them
	Failed     int           `json:"failed"`  // the write failed; last_error is the last one's
	Aborted    bool          `json:"aborted"`
	LastError  string        `json:"last_error,omitempty"`
	Samples    []DatesSample `json:"samples,omitempty"` // the first classifySampleCap
}

// datesState is the mutex-guarded run state on the scheduler.
type datesState struct {
	mu     sync.Mutex
	status DatesStatus
}

func (d *datesState) update(f func(*DatesStatus)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(&d.status)
}

// StartBlockDates launches a date pass in the background. dryRun counts and
// names the blocks it would write. limit 0 = every block; limit>0 stops after
// that many blocks read. ErrDatesRunning when one is in flight.
func (s *Scheduler) StartBlockDates(dryRun bool, limit int) error {
	s.blockDates.mu.Lock()
	defer s.blockDates.mu.Unlock()
	if s.blockDates.status.Running {
		return ErrDatesRunning
	}
	s.blockDates.status = DatesStatus{Running: true, DryRun: dryRun, StartedAt: time.Now()}
	go s.runBlockDates(s.lifecycleCtx(), dryRun, limit)
	return nil
}

// BlockDatesStatus returns a copy of the current/last run state.
func (s *Scheduler) BlockDatesStatus() DatesStatus {
	s.blockDates.mu.Lock()
	defer s.blockDates.mu.Unlock()
	st := s.blockDates.status
	st.Samples = append([]DatesSample(nil), st.Samples...)
	return st
}

// runBlockDates reads the blocks in id order, a batch at a time. A block
// written behind the cursor meanwhile has the dates its write left.
func (s *Scheduler) runBlockDates(ctx context.Context, dryRun bool, limit int) {
	defer s.blockDates.update(func(st *DatesStatus) { st.Running, st.FinishedAt = false, time.Now() })
	defer guardPanic("block dates")

	after := ""
	for scanned := 0; limit == 0 || scanned < limit; {
		batch := classifyBatchSize
		if limit > 0 {
			batch = min(batch, limit-scanned)
		}
		blocks, err := store.PickDatedBlocks(ctx, s.pool, after, batch)
		if err != nil {
			s.blockDates.update(func(st *DatesStatus) { st.Aborted, st.LastError = true, err.Error() })
			slog.Error("scheduler: date pass aborted", "error", err)
			return
		}
		for _, b := range blocks {
			if ctx.Err() != nil {
				s.blockDates.update(func(st *DatesStatus) { st.Aborted, st.LastError = true, "shutdown" })
				return
			}
			s.redate(ctx, b, dryRun)
		}
		scanned += len(blocks)
		s.blockDates.update(func(st *DatesStatus) { st.Scanned = scanned })
		if len(blocks) < batch {
			break
		}
		after = blocks[len(blocks)-1].ID
	}
	st := s.BlockDatesStatus()
	slog.Info("scheduler: date pass finished", "dry_run", dryRun, "scanned", st.Scanned, "stale", st.Stale,
		"stale_rows", st.StaleRows, "written", st.Written, "changed", st.Changed, "failed", st.Failed)
}

// redate is the pass over one block. A write that fails is counted, the first of
// a run logged, and the pass goes on: the next run finds the block again.
func (s *Scheduler) redate(ctx context.Context, b store.DatedBlock, dryRun bool) {
	times, rows := b.Stale()
	if !times && !rows {
		return
	}
	s.blockDates.update(func(st *DatesStatus) {
		st.Stale++
		if rows {
			st.StaleRows++
		}
		if len(st.Samples) < classifySampleCap {
			st.Samples = append(st.Samples, DatesSample{ID: b.ID, Title: b.Title, Rows: rows})
		}
	})
	if dryRun {
		return
	}
	applied, err := b.Redate(ctx, s.pool, times, rows)
	s.blockDates.update(func(st *DatesStatus) {
		switch {
		case err != nil:
			if st.Failed++; st.Failed == 1 {
				slog.Warn("scheduler: date pass: a write failed, further ones are only counted", "block_id", b.ID, "error", err)
			}
			st.LastError = err.Error()
		case applied:
			st.Written++
		default:
			st.Changed++
		}
	})
}
