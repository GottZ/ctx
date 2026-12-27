package store

import (
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
)

// TestExplainNamesTheWayOut: the reason of an owed day says nothing that can cost the
// only copy of it, and names the way that leads out.
func TestExplainNamesTheWayOut(t *testing.T) {
	attempt := "a1"
	for name, tc := range map[string]struct {
		day       OwedArchiveDay
		directory bool
		kept      map[string]callarchive.KeptFile
		has, lack string
	}{
		"no directory, and no row in the table": {
			day: OwedArchiveDay{Attempt: &attempt}, has: "enter it in the catalog (ctx-callarchive adopt", lack: "nothing is left to pack",
		},
		"a file in a retired place": {
			day:  OwedArchiveDay{Attempt: &attempt, inTable: true},
			kept: map[string]callarchive.KeptFile{attempt: {File: "f", Retired: "/old", Reason: "r"}},
			has:  "if the table has every row of the day, pack the day again (ctx manage call-archive-offload", lack: "removed it",
		},
		"a file that the catalog has forgotten": {
			day: OwedArchiveDay{inTable: true}, has: "first look for it (ctx-callarchive adopt", lack: "left anywhere",
		},
		"a directory, and a file there that the catalog has forgotten": {
			day: OwedArchiveDay{inTable: true}, directory: true, has: "look for it before you pack (ctx-callarchive adopt", lack: "left anywhere",
		},
	} {
		tc.day.Day = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		tc.day.Explain(tc.directory, tc.kept)
		if why := tc.day.Reason; !strings.Contains(why, tc.has) || strings.Contains(why, tc.lack) {
			t.Errorf("%s: %s", name, why)
		}
	}
}
