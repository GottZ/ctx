//go:build integration

package handler

// A tool of /mcp ends with its client, a write tool up to its commit
// (mcp_cancel.go). The calls run through the production chain (RequestID,
// Logger, Auth, NewMCPHandler) on a real httptest server over a real
// database: a lock parks the tool in a statement, the client leaves, and the
// test looks at what the database and the server still do.
//
//	go test -tags=integration ./internal/handler/ -run 'TestMCPReadTool|TestMCPWriteTool' -count=1 -v

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
)

// leaveParked makes the call, waits until a statement of it is parked behind
// a lockedTx of the fixture's pool, runs parked, lets the client leave, and
// returns once the server has seen it go.
func (f *mcpLineFixture) leaveParked(t *testing.T, ar *auth.AuthResult, tool string, args map[string]any, parked ...func()) (done <-chan struct{}) {
	t.Helper()
	return f.leaveRequestParked(t, ar, func(ctx context.Context, url, plain string) *http.Request {
		return mcpToolRequest(t, ctx, url, plain, tool, args)
	}, 1, parked...)
}

// leaveRequestParked is leaveParked for any request, with that many of its
// statements parked.
func (f *mcpLineFixture) leaveRequestParked(t *testing.T, ar *auth.AuthResult, request func(ctx context.Context, url, plain string) *http.Request, waiters int, parked ...func()) (done <-chan struct{}) {
	t.Helper()
	reqCtx := make(chan context.Context, 1)
	url, done := f.serve(t, ar, reqCtx)
	plain := f.plain
	if ar != nil {
		plain = ""
	}
	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := request(cctx, url, plain)
	errc := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		errc <- err
	}()
	waitLockWaiters(t, f.pool, waiters)
	for _, p := range parked {
		p()
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("client: want its own cancellation, got %v", err)
	}
	rc := recvWithin(t, reqCtx, "the request on the server")
	recvWithin(t, rc.Done(), "the server to see the client leave")
	return done
}

// waitNoLockWaiters reports whether the parked statement is gone within d,
// the lock still held.
func (f *mcpLineFixture) waitNoLockWaiters(t *testing.T, d time.Duration) (time.Duration, bool) {
	t.Helper()
	start := time.Now()
	for {
		if heldLockWaiters(t, f.pool) == 0 {
			return time.Since(start), true
		}
		if time.Since(start) > d {
			return d, false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func textBlobArgs(title string) map[string]any {
	return map[string]any{"category": "mc1", "title": title, "filename": "p.txt", "mime_type": "text/plain", "text": "payload"}
}

// settleBlobBookings waits until every booked blob write names its blob:
// blob_store and blob_link write that reference after their answer, on a
// goroutine whose UPDATE would park behind the next case's lock and be taken
// for the call.
func (f *mcpLineFixture) settleBlobBookings(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var open int
		if err := f.pool.QueryRow(context.Background(),
			`SELECT count(*)::int FROM context_access_log WHERE action = $1 AND blob_id IS NULL`, store.ActionBlobWrite).Scan(&open); err != nil {
			t.Fatal(err)
		}
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d blob bookings without their blob after 10 s", open)
		}
	}
}

func TestMCPReadToolEndsWithItsClient(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newMCPLineFixture(t)
	f.cfg.Cfg = staticConfigStore{cfg: &config.Config{
		Pool: config.PoolConfig{DefaultBlockSensitivity: backends.SensPublic},
		MCP:  config.MCPServerConfig{ReadLogTypes: []string{"knowledge"}}, // search and recent book what they answer
	}}
	url, _ := f.serve(t, nil, nil)
	if text, isErr := callTool(t, url, f.plain, "store", storeArgs("mc1 read target", "a block to read")); isErr {
		t.Fatalf("store: %s", text)
	}
	if text, isErr := callTool(t, url, f.plain, "blob_store", textBlobArgs("mc1 blob")); isErr {
		t.Fatalf("blob_store: %s", text)
	}
	id := blockIDByTitle(t, f.pool, "mc1 read target")

	const blocks, blobs, grants = "context_blocks", "context_blobs", "context_block_grants"
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		park       string // the table whose lock parks the call
		msg        string // the call's own line
	}{
		{"search, a list", "search", map[string]any{}, blocks, "mcp search: query error"},
		{"search, a query", "search", map[string]any{"query": "block"}, blocks, "mcp search: query error"},
		{"search, a title", "search", map[string]any{"title": "mc1 read target"}, blocks, "mcp search: query error"},
		{"search, a root session", "search", map[string]any{"query": "block", "root_session": "s", "types": []string{"checkpoint"}}, blocks, "mcp search: query error"},
		{"search, in the grant lookup", "search", map[string]any{}, grants, "mcp search: query error"},
		{"get", "get", map[string]any{"id": id}, blocks, "mcp get: read error"},
		{"get, by prefix", "get", map[string]any{"id": id[:12]}, blocks, "mcp get: resolve error"},
		{"get, in the grant lookup", "get", map[string]any{"id": id}, grants, "mcp get: read error"},
		{"recent", "recent", map[string]any{}, blocks, "mcp recent: query error"},
		{"guard_list", "guard_list", map[string]any{}, blocks, "mcp: guard_list error"},
		{"blob_fetch", "blob_fetch", map[string]any{"category": "mc1", "title": "mc1 blob"}, blobs, "mcp blob_fetch: query error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := installRejectLogCapture(t)
			release := lockedTx(t, f.pool, `LOCK TABLE `+tc.park+` IN ACCESS EXCLUSIVE MODE`)
			done := f.leaveParked(t, nil, tc.tool, tc.args)
			// The lock is still held: only a cancel ends the statement.
			took, gone := f.waitNoLockWaiters(t, mcpCancelBound)
			if !gone {
				t.Errorf("the statement still runs %v after the client left", took)
				release()
			} else {
				t.Logf("the statement is gone %v after the server saw the client leave", took)
			}
			waitDone(t, done)
			assertClientGone(t, logs)
			own := logs.withMsg(tc.msg)
			if len(own) != 1 || own[0].level != slog.LevelInfo || own[0].attrs["client_gone"] != true {
				t.Errorf("%q lines = %+v, want one at INFO with client_gone=true", tc.msg, own)
			}
			for _, r := range logs.all() {
				if r.level == slog.LevelWarn {
					t.Errorf("a client that left produced a WARN line: %+v", r)
				}
			}
		})
	}

	// A call that was cut off read nothing for anybody: no read record.
	if err := store.SettleBlockReads(context.Background(), f.pool); err != nil {
		t.Fatal(err)
	}
	var reads int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*)::int FROM context_access_log WHERE action LIKE 'mcp-%'`).Scan(&reads); err != nil {
		t.Fatal(err)
	}
	if reads != 0 {
		t.Errorf("%d read records for calls whose client left", reads)
	}
}

// trace is what the calls of these tests can leave behind: the blocks, blobs,
// cards and bookings, as one value. The use of a card is not in it: a confirm
// spends its card in a transaction of its own, before it writes.
func (f *mcpLineFixture) trace(t *testing.T) (sum string) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT concat_ws(' ',
		(SELECT md5(string_agg(b::text, '|' ORDER BY b.id)) FROM context_blocks b),
		(SELECT md5(string_agg(b::text, '|' ORDER BY b.id)) FROM context_blobs b),
		(SELECT count(*) FROM context_pending_writes),
		(SELECT count(*) FROM context_access_log))`).Scan(&sum); err != nil {
		t.Fatal(err)
	}
	return sum
}

// TestMCPWriteToolEndsWithItsClientUpToItsCommit parks each write tool in a
// statement and lets the client leave. Before the commit of its write the call
// ends like the same write over REST: the statement is cancelled with the lock
// still held, and nothing is written or booked. After it, at the booking of a
// store or of a staged card, it goes on: a write without its booking is the
// half state such an end must not leave.
func TestMCPWriteToolEndsWithItsClientUpToItsCommit(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newMCPLineFixture(t)
	ctx := context.Background()
	url, seeded := f.serve(t, nil, nil)
	seed := func(t *testing.T, tool string, args map[string]any) string {
		t.Helper()
		text, isErr := callTool(t, url, f.plain, tool, args)
		waitDone(t, seeded)
		if isErr {
			t.Fatalf("%s: %s", tool, text)
		}
		return text
	}
	for _, title := range []string{"mc1 update", "mc1 archive", "mc1 staged archive", "mc1 resolve", "mc1 link"} {
		seed(t, "store", storeArgs(title, "content of "+title))
	}
	id := func(title string) string { return blockIDByTitle(t, f.pool, title) }
	if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review' WHERE id = $1::uuid`, id("mc1 resolve")); err != nil {
		t.Fatal(err)
	}
	jsonID := func(text, key string) string {
		var env map[string]any
		if err := json.Unmarshal([]byte(text), &env); err != nil {
			t.Fatalf("answer %q: %v", text, err)
		}
		if key != "" {
			env, _ = env[key].(map[string]any)
		}
		s, _ := env["id"].(string)
		return s
	}
	issue := jsonID(seed(t, "issue_create", map[string]any{"title": "mc1 seeded issue"}), "issue")
	blob := jsonID(seed(t, "blob_store", textBlobArgs("mc1 link")), "")

	staging, err := auth.AuthenticateRaw(ctx, f.pool, f.plain)
	if err != nil || !staging.IsValid {
		t.Fatalf("authenticate fixture key: %v", err)
	}
	staging.ConfirmWrites = true
	stagedURL, _ := f.serve(t, staging, nil)
	card, _ := callTool(t, stagedURL, "", "store", storeArgs("mc1 confirmed", "staged first"))
	_, hash, _ := strings.Cut(card, "payload_hash: ")
	hash, _, _ = strings.Cut(hash, "\n")

	const blocks, log, cards = "context_blocks", "context_access_log", "context_pending_writes"
	var covered []string
	for _, tc := range []struct {
		name, tool string
		ar         *auth.AuthResult
		args       map[string]any
		park       string // the table whose lock parks the call
		outcome    string // of the line: committed when the write stands by then; the issue writes cannot tell (statementOutcome)
	}{
		{"store", "store", nil, storeArgs("mc1 store", "stored"), blocks, writeRolledBack},
		{"store, at its booking", "store", nil, storeArgs("mc1 store", "stored"), log, writeCommitted},
		{"store, at its dates", "store", nil, storeArgs("mc1 store dates", "stored on 2026-12-24"), "context_temporal", writeCommitted},
		{"store, staged", "store", staging, storeArgs("mc1 staged", "staged"), cards, writeRolledBack},
		{"store, staged, at its booking", "store", staging, storeArgs("mc1 staged", "staged"), log, writeCommitted},
		{"store_batch, at the booking it commits with", "store_batch", nil, map[string]any{"items": []map[string]any{storeArgs("mc1 b1", "one"), storeArgs("mc1 b2", "two")}}, log, writeRolledBack},
		{"update, at the booking it commits with", "update", nil, map[string]any{"id": id("mc1 update"), "content": "changed"}, log, writeRolledBack},
		{"archive", "archive", nil, map[string]any{"id": id("mc1 archive")}, blocks, writeRolledBack},
		{"archive, staged, at its booking", "archive", staging, map[string]any{"id": id("mc1 staged archive")}, log, writeCommitted},
		{"confirm", "confirm", staging, map[string]any{"payload_hash": hash}, blocks, writeRolledBack},
		{"issue_create", "issue_create", nil, map[string]any{"title": "mc1 issue"}, blocks, writeUnknown},
		{"issue_comment", "issue_comment", nil, map[string]any{"issue_id": issue, "content": "a comment"}, blocks, writeUnknown},
		{"issue_state", "issue_state", nil, map[string]any{"issue_id": issue, "status": "in-progress"}, blocks, writeUnknown},
		{"guard_resolve", "guard_resolve", nil, map[string]any{"ids": []string{id("mc1 resolve")}, "resolution": "keep"}, blocks, writeRolledBack},
		{"blob_store, at the booking before it", "blob_store", nil, textBlobArgs("mc1 blob"), log, writeNone},
		{"blob_link, at the booking before it", "blob_link", nil, map[string]any{"id": blob, "context_block_id": id("mc1 link")}, log, writeNone},
	} {
		covered = append(covered, tc.tool)
		t.Run(tc.name, func(t *testing.T) {
			bookings := func() (n int) {
				if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM context_access_log WHERE action IN ('write', $1)`,
					store.ActionBlobWrite).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			f.settleBlobBookings(t)
			before, trace := bookings(), f.trace(t)
			logs := installRejectLogCapture(t)
			// SHARE parks the writes and lets the reads of the gates pass.
			release := lockedTx(t, f.pool, `LOCK TABLE `+tc.park+` IN SHARE MODE`)
			done := f.leaveParked(t, tc.ar, tc.tool, tc.args)
			want := 0
			if tc.outcome == writeCommitted {
				want = 1
				if took, gone := f.waitNoLockWaiters(t, 100*time.Millisecond); gone {
					t.Errorf("the booking was cut off %v after the client left", took)
				}
				release()
			} else if took, gone := f.waitNoLockWaiters(t, mcpCancelBound); !gone {
				t.Errorf("the write still waits %v after the client left", took)
				release()
			}
			waitDone(t, done)
			release()
			assertClientGone(t, logs)
			if line := toolLine(t, logs); line.attrs["write_outcome"] != tc.outcome || line.attrs["client_gone"] != true {
				t.Errorf("tool line = %+v, want write_outcome=%s client_gone=true", line.attrs, tc.outcome)
			}
			if got := bookings() - before; got != want {
				t.Errorf("%d rows booked, want %d", got, want)
			}
			if left := f.trace(t) != trace; left != (tc.outcome == writeCommitted) {
				t.Errorf("the call left something behind: %v, at write_outcome=%s", left, tc.outcome)
			}
		})
	}

	slices.Sort(covered)
	if _, writes := mcpToolsByHint(t, f.cfg); !slices.Equal(slices.Compact(covered), writes) {
		t.Errorf("write tools covered here %v, tools without ReadOnlyHint %v", slices.Compact(covered), writes)
	}
}

// TestMCPWriteToolInABatchBooksWithoutItsClient: the client of a batch
// leaves while its store is parked at its booking, after the commit, and its
// read tool in a read. The read ends, its answer cannot be written, and the
// SDK cancels what still runs on the connection: the store books its block all
// the same.
func TestMCPWriteToolInABatchBooksWithoutItsClient(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newMCPLineFixture(t)
	for _, read := range []string{"search", "get"} {
		t.Run("store beside "+read, func(t *testing.T) {
			title := "mc3 batch " + read
			args := map[string]map[string]any{"search": {}, "get": {"id": "00000000-0000-7000-8000-000000000001"}}[read]
			// One transaction for both locks: a runner with two cores has four
			// connections, for it, the two calls and the look at the waiters.
			release := lockedTx(t, f.pool, `DO $$ BEGIN
				LOCK TABLE context_access_log IN SHARE MODE;
				LOCK TABLE context_block_grants IN ACCESS EXCLUSIVE MODE;
			END $$`)
			done := f.leaveRequestParked(t, nil, func(ctx context.Context, url, plain string) *http.Request {
				return mcpBodyRequest(t, ctx, url, plain, []any{mcpToolCall(1, "store", storeArgs(title, title)), mcpToolCall(2, read, args)})
			}, 2)
			for deadline := time.Now().Add(mcpCancelBound); heldLockWaiters(t, f.pool) > 1; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the read did not end with its client: the test proves nothing")
				}
			}
			if took, gone := f.waitNoLockWaiters(t, 200*time.Millisecond); gone {
				t.Errorf("the booking was cut off %v after the read beside it ended", took)
			}
			select {
			case <-done: // what Shutdown waits for
				t.Fatal("the request was over before its store")
			default:
			}
			release()
			waitDone(t, done)
			var blocks, booked int
			if err := f.pool.QueryRow(context.Background(), `SELECT count(DISTINCT b.id)::int, count(l.id)::int
				FROM context_blocks b LEFT JOIN context_access_log l ON l.block_id = b.id AND l.action = 'write' WHERE b.title = $1`, title).Scan(&blocks, &booked); err != nil {
				t.Fatal(err)
			}
			if blocks != 1 || booked != 1 {
				t.Errorf("%d blocks and %d bookings, want one of each", blocks, booked)
			}
		})
	}
}

// TestMCPReadToolLeavesTheTypeBuildToTheOthers: the first read of a tenant's
// block types builds them for every caller that asks meanwhile. The client of
// the search that started the build leaves; a caller that waits for the same
// build still gets the tenant's own type, not the base set.
func TestMCPReadToolLeavesTheTypeBuildToTheOthers(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newMCPLineFixture(t)
	ctx := context.Background()
	blocktype.SetRequestScopeHook(RequestTenantScope)
	t.Cleanup(func() { blocktype.SetRequestScopeHook(nil) })
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_block_types (name, scope, display_name, builtin, is_default, config)
		SELECT 'mc1-notes', 'private', 'mc1', false, false, config FROM context_block_types WHERE name = 'knowledge' AND scope = '_global'`); err != nil {
		t.Fatal(err)
	}
	ar, err := auth.AuthenticateRaw(ctx, f.pool, f.plain)
	if err != nil || !ar.IsValid {
		t.Fatalf("authenticate fixture key: %v", err)
	}
	other := context.WithValue(ctx, authResultKey, ar)

	release := lockedTx(t, f.pool, `LOCK TABLE context_block_types IN ACCESS EXCLUSIVE MODE`)
	joined := make(chan *blocktype.Set, 1)
	done := f.leaveParked(t, ar, "search", map[string]any{}, func() {
		go func() { joined <- f.reg.SnapshotForRequest(other) }()
		time.Sleep(50 * time.Millisecond) // let it join; one that comes later builds its own, and the test sees less
	})
	if took, gone := f.waitNoLockWaiters(t, 200*time.Millisecond); gone {
		t.Errorf("the build ended %v after the client of the search left", took)
	}
	release()
	waitDone(t, done)
	if set := recvWithin(t, joined, "the caller that joined the build"); !slices.Contains(set.Names(), "mc1-notes") {
		t.Error("the caller that waited for the same build got the base set, without the tenant's type")
	}
}
