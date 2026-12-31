//go:build integration

package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

// searchDefaultNoticeLog is the start of the line a boot logs while
// search.leave_out_never_ranked is off and nobody chose that.
const searchDefaultNoticeLog = `"msg":"search: search.leave_out_never_ranked is off`

// TestSearchDefaultOnNewInstallOffOnUpgrade (issue #342): the production main()
// in a child process, as in TestDreamDefaultOnFreshInstallOffOnUpgrade. A
// database this release installs answers a text search that names no type
// without the never-ranked types, though nobody set anything; one of the
// release before answers it as before, and each of its boots says once that the
// key is there, until its operator chooses, on or off. The answer is read the
// way a caller gets it (POST /api/search over a saved conversation), the source
// from the settings API.
//
//	go test -tags=integration -p 1 -count=1 -run TestSearchDefaultOnNewInstallOffOnUpgrade ./cmd/ctxd/
func TestSearchDefaultOnNewInstallOffOnUpgrade(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const settingPath = "/api/settings/" + leaveOutNeverRankedKey
	envKey := func(v string) map[string]string { return map[string]string{"CTX_SEARCH_LEAVE_OUT_NEVER_RANKED": v} }

	type boot struct {
		env        map[string]string
		wantOn     bool
		wantSource string
		wantNote   int
		// What the operator does before the next boot: "true" and "false" are
		// `ctx settings set`, "unset" is `ctx settings unset`.
		then string
	}
	for _, c := range []struct {
		name  string
		at    int // the migration the database is at; 0 = no history
		boots []boot
	}{
		{"new", 0, []boot{
			{wantOn: true, wantSource: "install"},
			{wantOn: true, wantSource: "install"},
			{env: envKey("false"), wantOn: false, wantSource: "env"},
			{wantOn: true, wantSource: "install", then: "false"},
			{wantOn: false, wantSource: "db", then: "unset"},
			{wantOn: true, wantSource: "install"},
		}},
		{"upgraded", 217, []boot{
			{wantOn: false, wantSource: "default", wantNote: 1},
			{wantOn: false, wantSource: "default", wantNote: 1, then: "true"},
			{wantOn: true, wantSource: "db", then: "false"},
			{wantOn: false, wantSource: "db", then: "unset"},
			{wantOn: false, wantSource: "default", wantNote: 1},
			{env: envKey("false"), wantOn: false, wantSource: "env"},
			{env: envKey("true"), wantOn: true, wantSource: "env"},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool, dsn := testdb.SetupTestDBUpToWithDSN(t, c.at)
			if _, err := pool.Exec(context.Background(), `CREATE EXTENSION IF NOT EXISTS vector;
				CREATE EXTENSION IF NOT EXISTS timescaledb;
				CREATE EXTENSION IF NOT EXISTS pgcrypto;
				CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
				t.Fatalf("init-data extensions: %v", err)
			}
			for i, b := range c.boots {
				env := map[string]string{"CTX_DREAM_ENABLED": "false"}
				for k, v := range b.env {
					env[k] = v
				}
				child := startDreamBootChild(t, dsn, env)
				if i == 0 {
					child.storeBatch(t, []map[string]any{
						{"category": "decisions", "title": "Harbour crane", "content": "The quokka crane is painted green."},
						{"category": "talks", "title": "A saved talk", "content": "We spoke of the quokka crane.", "type": "checkpoint"},
					})
				}
				value, source := child.settingSource(t, leaveOutNeverRankedKey)
				if value != b.wantOn || source != b.wantSource {
					t.Errorf("boot %d: %s = %v (source %q), want %v (source %q)", i+1, leaveOutNeverRankedKey, value, source, b.wantOn, b.wantSource)
				}
				hits, leftOut := child.textSearch(t, "quokka crane")
				wantHits := "A saved talk, Harbour crane"
				if b.wantOn {
					wantHits = "Harbour crane"
				}
				if hits != wantHits || leftOut != b.wantOn {
					t.Errorf("boot %d: the search finds %q and names checkpoint as left out = %v, want %q and %v", i+1, hits, leftOut, wantHits, b.wantOn)
				}
				switch b.then {
				case "":
				case "unset":
					if st, resp := child.adminCall(t, http.MethodDelete, settingPath, nil); st != http.StatusOK {
						t.Fatalf("boot %d: unset: HTTP %d %v", i+1, st, resp)
					}
				default:
					if st, resp := child.adminCall(t, http.MethodPut, settingPath, map[string]any{"value": b.then == "true"}); st != http.StatusOK {
						t.Fatalf("boot %d: set %s: HTTP %d %v", i+1, b.then, st, resp)
					}
				}
				out := child.stop(t)
				if got := strings.Count(out, searchDefaultNoticeLog); got != b.wantNote {
					t.Errorf("boot %d: the line about the unchosen default is logged %d times, want %d", i+1, got, b.wantNote)
				}
				if t.Failed() {
					t.Logf("boot %d output:\n%s", i+1, tailLines(out, 60))
					return
				}
			}
		})
	}
}

// textSearch runs POST /api/search with a query and no types, and returns the
// titles it finds in alphabetical order and whether the answer names checkpoint
// among the types it left out.
func (c *dreamBootChild) textSearch(t *testing.T, query string) (titles string, leftOutCheckpoint bool) {
	t.Helper()
	st, resp := c.adminCall(t, http.MethodPost, "/api/search", map[string]any{"query": query})
	if st != http.StatusOK {
		t.Fatalf("POST /api/search: HTTP %d %v", st, resp)
	}
	results, _ := resp["results"].([]any)
	found := make([]string, 0, len(results))
	for _, r := range results {
		row, _ := r.(map[string]any)
		title, _ := row["title"].(string)
		found = append(found, title)
	}
	slices.Sort(found)
	filters, _ := resp["filters"].(map[string]any)
	leftOut, _ := filters["types_left_out"].([]any)
	return strings.Join(found, ", "), slices.Contains(leftOut, any("checkpoint"))
}
