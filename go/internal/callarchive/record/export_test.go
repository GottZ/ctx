package record

import "time"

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
