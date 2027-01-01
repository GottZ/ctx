package callarchive

import "time"

const (
	// InsertTimeout bounds the insert of a row of the archive (package record).
	InsertTimeout = 5 * time.Second
	// LockWait bounds the wait for the locks that keep deletions and inserts waiting. It is
	// half of what an insert may take, so the wait and the work under the locks together
	// stay below it.
	LockWait = InsertTimeout / 2
)
