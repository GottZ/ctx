package record

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/store"
)

// CopiedOrders is what a copying of the erasure orders left in the directory of the
// archive's files: how many orders of the catalog are there as it had them, which of these
// were not complete then, and why others are missing ("": none is).
type CopiedOrders struct {
	Orders     int64
	Incomplete []string
	Error      string
}

// Why an instance that copies no orders cannot say what is copied: it has no
// archive.cold_dir, or nothing that could work in it (Options.Directory).
const (
	noDirectory = "this instance has no archive.cold_dir: the status of one that has it says how many orders are not copied"
	noCopying   = "this instance has archive.cold_dir, but cannot start the process that works there, so it copies no order: its log has the reason, from its start"
)

// CopiesOrders: the installed recorder has a directory to copy the erasure orders into.
func CopiesOrders() bool {
	r := current.Load()
	return r != nil && r.opts.CopyOrders != nil
}

// OrdersGiven says that a deletion of this instance has ended, whatever came of it: its
// orders are counted, and the janitor's loop copies them when it comes to it. It waits for
// neither, so no deletion does.
//
// The request does not end the count, and nobody waits for it. So a database that does not
// answer would have it keep a connection for good, and a ctxd that ends waits for that one
// before its pool is closed. It has as long as the insert of a row of the archive, which the
// end of ctxd allows for as well (Settle), its turn behind another count included. One that
// was cut off says so in the status, until the next count: that of the loop, which the
// deletion wakes, at the latest.
func OrdersGiven(ctx context.Context) {
	if !CopiesOrders() {
		return
	}
	r := current.Load()
	counting, end := context.WithTimeout(context.WithoutCancel(ctx), r.opts.InsertTimeout)
	go func() { // the loop can be waiting for a directory that does not answer
		defer end()
		r.countOrders(counting)
	}()
	select {
	case r.ordersGiven <- struct{}{}:
	default: // the loop has not come to the last one, and will find this one with it
	}
}

// copyOrders has the orders copied that the directory lacks, and says in the status how
// many are left. While something else works in the directory what was there is; after any
// other failure nobody knows, and no order counts as copied until a run has looked again.
func (r *Recorder) copyOrders(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("call archive: the copying of the erasure orders panicked", "panic", p)
		}
	}()
	if r.opts.CopyOrders == nil {
		r.countOrders(ctx)
		return
	}
	r.countOrders(ctx) // the next line can take as long as the directory needs to be silent
	done, err := r.opts.CopyOrders(ctx)
	if ctx.Err() != nil {
		return
	}
	r.jmu.Lock()
	before := r.copied.Error
	switch {
	case err == nil:
		r.copied = done
	case errors.Is(err, ErrBusy):
		r.copied.Error = err.Error()
	default:
		r.copied = CopiedOrders{Error: err.Error()}
	}
	now := r.copied.Error
	r.jmu.Unlock()
	switch {
	case errors.Is(err, ErrBusy) || errors.Is(err, ErrSilent): // the last has been said when it fell silent
	case now == "" && r.copyFailed:
		r.copyFailed = false
		slog.Info("call archive: every erasure order is in the directory of the archive's files again")
	case now != "" && now != before:
		r.copyFailed = true
		slog.Warn("call archive: not every erasure order is in the directory of the archive's files; the next run of the janitor tries again", "error", now)
	}
	r.countOrders(ctx)
}

// countOrders counts the orders of the catalog against what is known to be copied, and the
// status has it. One count runs at a time, and the last one that was asked for stays. That
// holds for one whose time was up while it waited behind another one as well: the status then
// says that nothing is known. What the other one finds can be from before the deletion that
// this one was asked for, so the other one does not say it, and counts again.
func (r *Recorder) countOrders(ctx context.Context) {
	if r.opts.Pool == nil {
		return
	}
	asked := r.askCount()
	select {
	case r.orderCount <- struct{}{}:
		defer func() { <-r.orderCount }()
	case <-ctx.Done():
		r.sayOrders(asked, uncounted(fmt.Errorf("another count has not ended: %w", ctx.Err())))
		return
	}
	for !r.sayOrders(asked, r.orderCopies(ctx)) && ctx.Err() == nil {
		asked = r.askCount()
	}
}

func (r *Recorder) askCount() int64 {
	r.jmu.Lock()
	defer r.jmu.Unlock()
	r.ordersAsked++
	return r.ordersAsked
}

// sayOrders has c in the status, unless that is of a count that was asked for later.
func (r *Recorder) sayOrders(asked int64, c *callarchive.OrderCopies) bool {
	r.jmu.Lock()
	defer r.jmu.Unlock()
	if asked < r.ordersSaid {
		return false
	}
	r.ordersSaid, r.jstats.orderCopies = asked, c
	return true
}

// uncounted is the status when the orders could not be counted: there is no number.
func uncounted(err error) *callarchive.OrderCopies {
	return &callarchive.OrderCopies{At: time.Now().UTC(), Error: fmt.Sprintf("the orders could not be counted: %v", err)}
}

// orderCopies counts. nil: no instance is known to have a directory for the orders, and the
// status does not speak of them.
func (r *Recorder) orderCopies(ctx context.Context) *callarchive.OrderCopies {
	r.jmu.Lock()
	known := r.copied
	r.jmu.Unlock()
	if r.opts.CopyOrders == nil {
		some, err := store.ArchiveFilesHaveAPlace(ctx, r.opts.Pool)
		if err != nil {
			slog.Warn("call archive: whether an instance has a directory for the archive's files could not be read", "error", err)
		}
		if err != nil || !some {
			return nil
		}
		known = CopiedOrders{Error: noDirectory}
		if r.opts.Directory != "" {
			known.Error = noCopying
		}
	}
	all, missing, err := store.CountArchiveOrders(ctx, r.opts.Pool, known.Orders, known.Incomplete)
	if err != nil {
		return uncounted(err)
	}
	c := &callarchive.OrderCopies{At: time.Now().UTC(), Orders: &all, Error: known.Error}
	if r.opts.CopyOrders != nil {
		c.NotCopied = &missing
	}
	return c
}
