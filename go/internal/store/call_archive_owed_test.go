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
	giveUp := func(attempt string) string {
		return "NO copy of it is left that the catalog knows: BEGIN ISOLATION LEVEL READ COMMITTED; SET LOCAL lock_timeout = 2500; SELECT pg_advisory_xact_lock(hashtext('ctx:archive-erase'), 0); LOCK TABLE context_call_archive_cold IN SHARE MODE; SELECT drop_chunks('context_call_archive', newer_than => timestamptz '2026-12-10Z', older_than => timestamptz '2026-12-11Z') WHERE NOT EXISTS (SELECT 1 FROM context_call_archive_cold f WHERE f.range_start < '2026-12-11Z' AND f.range_end > '2026-12-10Z' AND (f.state IN ('packed', 'cold', 'empty') OR f.state = 'packing' AND f.part = 1) AND (f.state = 'packing' AND f.attempt " + attempt + ") IS NOT TRUE); DELETE FROM context_call_archive_cold WHERE id IN (SELECT id FROM context_call_archive_cold WHERE state = 'packing' AND attempt " + attempt + " AND part = 1 AND range_start = '2026-12-10Z' FOR UPDATE SKIP LOCKED); COMMIT"
	}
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
		// It can have failed, or not have begun.
		"a directory, and a packing of which nothing is there": {
			day: OwedArchiveDay{inTable: true}, directory: true, has: "its packing has come to no file: pack the day again (ctx manage call-archive-offload", lack: "was stopped",
		},
		"no directory, and a packing of which nothing is there": {
			day: OwedArchiveDay{inTable: true}, has: "its packing has come to no file, and this instance has no archive.cold_dir", lack: "was stopped",
		},
		"a directory, and it cannot be packed any more": {
			day: OwedArchiveDay{inTable: true}, directory: true, has: giveUp("IS NULL"), lack: "left anywhere",
		},
		"a directory, and what a run left there cannot be cleared": {
			day: OwedArchiveDay{Attempt: &attempt, inTable: true}, directory: true, has: giveUp("= 'a1'"), lack: "attempt IS NULL",
		},
		// It can have failed as well, and with it the removal of its files.
		"a directory, and a run that ended with its attempt open": {
			day: OwedArchiveDay{Attempt: &attempt, inTable: true}, directory: true, has: "its packing was stopped or has failed, as far as the catalog knows, and what that left, the files of attempt a1, is not cleared", lack: "was stopped,",
		},
		"a directory, and what a run left there can be the only copy": {
			day: OwedArchiveDay{Attempt: &attempt}, directory: true, has: "can be the only copy", lack: "DELETE",
		},
	} {
		tc.day.Day = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		tc.day.Explain(tc.directory, tc.kept)
		if why := tc.day.Reason; !strings.Contains(why, tc.has) || strings.Contains(why, tc.lack) {
			t.Errorf("%s: %s", name, why)
		}
	}
}
