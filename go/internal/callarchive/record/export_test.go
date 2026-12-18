package record

import "time"

// SetClockForTest sets the clock the recorder reads an attempt's start and
// duration from: a test puts ctxd's clock ahead of or behind the database's.
func SetClockForTest(r *Recorder, now func() time.Time) { r.now = now }
