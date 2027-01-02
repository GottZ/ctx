package record

import (
	"context"
	"sync"
	"time"
)

// SetClockForTest sets the clock the recorder reads an attempt's start and
// duration from: a test puts ctxd's clock ahead of or behind the database's.
func SetClockForTest(r *Recorder, now func() time.Time) { r.now = now }

// BudgetForTest is what the recorder's budget holds for pipeline: admitted
// and not yet committed (inflight), and committed since the janitor's last
// measurement.
func BudgetForTest(r *Recorder, pipeline string) (inflight, committed int64) {
	r.budget.mu.Lock()
	defer r.budget.mu.Unlock()
	return r.budget.inflight[pipeline], r.budget.since[pipeline]
}

// HoldInsertForTest holds the recorder's next insert in flight: it has its
// gates and blocks and has read the switches, and stops before its INSERT.
// reached is closed when an insert stops there; release lets it go on and
// every later insert pass. Call it before the calls it is to hold.
func HoldInsertForTest(r *Recorder) (reached <-chan struct{}, release func()) {
	at, free := make(chan struct{}), make(chan struct{})
	var first, once sync.Once
	r.hooks.beforeInsert = func() {
		first.Do(func() {
			close(at)
			<-free
		})
	}
	return at, func() { once.Do(func() { close(free) }) }
}

// ParkedForTest is how many rows have stepped aside for a held lock.
func ParkedForTest(r *Recorder) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.parking.rows
}

// OrderCountsAskedForTest is how many numbers the counts of the erasure orders have had.
func OrderCountsAskedForTest(r *Recorder) int64 {
	r.jmu.Lock()
	defer r.jmu.Unlock()
	return r.ordersAsked
}

// CountOrdersForTest is the count behind a deletion, which has its number (OrdersGiven).
func CountOrdersForTest(r *Recorder) (count func(context.Context)) {
	asked := r.askCount()
	return func(ctx context.Context) { r.countOrders(ctx, asked) }
}

// AccountForTest is what the memory account holds.
func AccountForTest(r *Recorder) int64 { return r.account.used.Load() }
