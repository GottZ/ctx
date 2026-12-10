package store

import "time"

// TemporalAnchorsForTest is temporalAnchors, the anchors every temporal
// writer builds its rows from, for the differential test of issue #451.
func TemporalAnchorsForTest(contentTimes []time.Time, createdAt time.Time) []time.Time {
	return temporalAnchors(contentTimes, createdAt)
}

// ContentHashHexForTest is contentHashHex, the hash the temporal writers send
// in the place of the content (issue #451).
func ContentHashHexForTest(content string) string { return contentHashHex(content) }
