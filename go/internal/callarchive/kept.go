package callarchive

import "time"

// KeptFile is the finished file of a packing run that was stopped, which the clearing
// of what such runs left did not remove (package cold), and why. It is what that saw
// at CheckedAt; the catalog knows of the file no more than the attempt in its name.
type KeptFile struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
	// Rows are those of the file, and RowsOnlyHere those of them that nothing else has;
	// nil: the file could not be read.
	Rows         *int      `json:"rows"`
	RowsOnlyHere *int      `json:"rows_only_here"`
	CheckedAt    time.Time `json:"checked_at"`
	// Retired is the place that the file is in, when that is one the catalog has retired:
	// nothing there is looked at, and it holds up no packing.
	Retired string `json:"retired,omitempty"`
}
