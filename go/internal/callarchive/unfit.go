package callarchive

import "time"

// UnfitFile is a file of the archive that did not pass its last check (package cold,
// check.go). Nothing removes or replaces it, and no day leaves the table by way of it.
type UnfitFile struct {
	Day  time.Time `json:"day"`
	File string    `json:"file"`
	// State is damaged or missing, as the catalog has it, or unreadable: the disk did not
	// give the file, which says nothing about its content. That is known to this process
	// alone.
	State string    `json:"state"`
	Since time.Time `json:"since"` // the first check that found it so
	// OnlyCopy: the table does not have the day.
	OnlyCopy bool   `json:"only_copy"`
	Reason   string `json:"reason"` // and what to do
}

// OrderCopies says how far the erasure orders of the archive are copied into the directory
// of its files (cold.CopyOrders).
type OrderCopies struct {
	// At is when the orders of the catalog were counted: at each run of the janitor, and
	// behind each deletion of this instance when it copies the orders (record.OrdersGiven).
	At time.Time `json:"at"`
	// Orders are those of the catalog. nil: they could not be counted, and Error says why.
	Orders *int64 `json:"orders"`
	// NotCopied are those of them that are not known to be in the directory as the catalog
	// has them. nil: that is not known, and Error says why.
	NotCopied *int64 `json:"not_copied"`
	// Error is why the last copying did not do all it had to, or the orders could not be
	// counted; "" when it did.
	Error string `json:"error,omitempty"`
}

// FileCheck is the last check of a file of the archive. The janitor checks one a run,
// that whose last check is the longest ago.
type FileCheck struct {
	At   time.Time `json:"at"`
	File string    `json:"file"` // "": there is none to check
	// Error is why no file could be checked since; "" when the last run did.
	Error string `json:"error,omitempty"`
}
