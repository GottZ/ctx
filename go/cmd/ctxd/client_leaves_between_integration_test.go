//go:build integration

package main

// A client that leaves between what a write spends and the write itself spends
// nothing: a confirm its card, a batch and a blob their budget. On the
// production router, over /mcp and over the REST route that shares the code.
//
//	go test -tags=integration ./cmd/ctxd/ -run TestClientLeavesBetween -count=1 -v

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
)

// leaving is the production router behind a real connection, whose client can
// leave.
type leaving struct {
	*nulSweepFixture
	url  string
	side *pgxpool.Pool // the test's own connections: the router's pool has four on two cores
	over chan struct{} // one per request whose handler has returned
}

func newLeaving(t *testing.T) *leaving {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test")
	}
	f := &leaving{nulSweepFixture: nulSweepRouter(t, map[string]string{"CTX_RATE_LIMIT_WRITE": "0"}), over: make(chan struct{}, 64)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { f.over <- struct{}{} }()
		f.router.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	side, err := pgxpool.NewWithConfig(context.Background(), f.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(side.Close)
	f.side = side
	return f
}

// start sends body to path; the answer arrives on the channel ("" for a client
// that left), and leave ends the client. mod changes the request before it goes.
func (f *leaving) start(t *testing.T, path, body string, mod ...func(*http.Request)) (answer <-chan string, leave context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "POST", f.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.keys["admin"])
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for _, m := range mod {
		m(req)
	}
	got := make(chan string, 1)
	go func() {
		var b []byte
		if resp, err := (&http.Transport{DisableKeepAlives: true}).RoundTrip(req); err == nil {
			b, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		got <- string(b)
	}()
	return got, cancel
}

func (f *leaving) ask(t *testing.T, path, body string, mod ...func(*http.Request)) string {
	t.Helper()
	answer, _ := f.start(t, path, body, mod...)
	<-f.over
	return <-answer
}

func (f *leaving) one(t *testing.T, sql string, args ...any) string {
	t.Helper()
	return nulSweepOne(t, f.side, sql, args...)
}

func (f *leaving) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.side.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// confirmWrites makes the client's key one whose MCP writes are staged, or not.
func (f *leaving) confirmWrites(t *testing.T, on bool) {
	t.Helper()
	f.exec(t, `UPDATE context_api_keys SET confirm_writes = $1`, on)
}

// block stores a block and returns its id.
func (f *leaving) block(t *testing.T, title string) string {
	t.Helper()
	f.ask(t, "/api/store", `{"category":"learnings","title":"`+title+`","content":"first of `+title+`"}`)
	return f.one(t, `SELECT id::text FROM context_blocks WHERE title = $1`, title)
}

func (f *leaving) blob(t *testing.T, title string) string {
	t.Helper()
	f.ask(t, "/api/blob/store", blobBody(title))
	return f.one(t, `SELECT id::text FROM context_blobs WHERE title = $1`, title)
}

func blobBody(title string) string {
	return `{"category":"files","title":"` + title + `","filename":"f","mime_type":"text/plain","file":"` +
		base64.StdEncoding.EncodeToString([]byte(title)) + `"}`
}

var stagedHash = regexp.MustCompile(`payload_hash: ([0-9a-f]{64})`)

// stage sends the MCP write and returns the hash of its card.
func (f *leaving) stage(t *testing.T, tool, args string) string {
	t.Helper()
	a := f.ask(t, "/mcp", mcpCall(tool, args))
	m := stagedHash.FindStringSubmatch(a)
	if m == nil {
		t.Fatalf("%s was not staged: %s", tool, a)
	}
	return m[1]
}

// card is the state of the newest card of hash.
func (f *leaving) card(t *testing.T, hash string) string {
	t.Helper()
	return f.one(t, `SELECT CASE WHEN consumed_at IS NOT NULL THEN 'consumed'
			WHEN expires_at <= created_at THEN 'refused' WHEN expires_at <= now() THEN 'expired' ELSE 'open' END
		  FROM context_pending_writes WHERE payload_hash = $1 ORDER BY created_at DESC LIMIT 1`, hash)
}

// parkedBehind waits until a statement waits for the one that waits for pid.
func (f *leaving) parkedBehind(t *testing.T, pid int32) bool {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if f.one(t, `SELECT (count(*) > 0)::text FROM pg_stat_activity b JOIN pg_stat_activity a ON a.pid = ANY(pg_blocking_pids(b.pid))
			WHERE b.datname = current_database() AND $1::int = ANY(pg_blocking_pids(a.pid))`, pid) == "true" {
			return true
		}
	}
	return false
}

func confirmOver(path, hash string) string {
	body := `{"payload_hash":"` + hash + `"}`
	if path == "/mcp" {
		return mcpCall("confirm", body)
	}
	return body
}

var confirmPaths = []string{"/api/confirm", "/mcp"}

// answers of a confirm, in the wording both surfaces share.
const (
	saysExecuted = "it was confirmed and its write was executed, so do not stage it again"
	saysRefused  = "its confirm was refused and nothing of it is written"
	saysExpired  = "and nothing of it is written — stage the write again"
)

// executed reports the answer of a confirm that executed the write.
func executed(answer string) bool {
	return strings.Contains(answer, `"success":true`) || strings.Contains(answer, "Confirmed and ")
}

// Every op of a card. The client leaves while the write waits behind a lock:
// the card is still open and nothing is written; of two confirms of the same
// hash that come next, side by side, one executes it and the other says that it
// was executed. Before, the first confirm had spent the card, nothing was
// written, and the next answered "already confirmed".
func TestClientLeavesBetweenTheCardAndItsWrite(t *testing.T) {
	f := newLeaving(t)
	for _, path := range confirmPaths {
		tag := " " + strings.Trim(path, "/")
		upd, arch, sup, ref := f.block(t, "clb update"+tag), f.block(t, "clb archive"+tag), f.block(t, "clb target"+tag), f.block(t, "clb ref"+tag)
		linked := f.blob(t, "clb linked"+tag)
		f.confirmWrites(t, true)
		for _, c := range []struct{ name, tool, args, held, written, id string }{
			{"store", "store", `{"category":"learnings","title":"clb store` + tag + `","content":"x"}`, "context_blocks",
				`SELECT count(*)::text FROM context_blocks WHERE title = $1`, "clb store" + tag},
			{"store that supersedes", "store", `{"category":"learnings","title":"clb supersedes` + tag + `","content":"x","supersedes":"` + sup + `"}`, "context_blocks",
				`SELECT count(*)::text FROM context_dream_links WHERE target_block_id = $1::uuid`, sup},
			{"update", "update", `{"id":"` + upd + `","content":"second"}`, "context_blocks",
				`SELECT count(*)::text FROM context_blocks WHERE id = $1::uuid AND content = 'second'`, upd},
			{"archive", "archive", `{"id":"` + arch + `"}`, "context_blocks",
				`SELECT count(*)::text FROM context_blocks WHERE id = $1::uuid AND is_archived`, arch},
			{"store_batch", "store_batch", `{"items":[{"category":"learnings","title":"clb batch a` + tag + `","content":"x"},{"category":"learnings","title":"clb batch b` + tag + `","content":"x"}]}`,
				"context_blocks", `SELECT (count(*) / 2.0)::float8::text FROM context_blocks WHERE title LIKE 'clb batch _' || $1`, tag},
			{"blob_store", "blob_store", `{"category":"files","title":"clb blob` + tag + `","filename":"f","mime_type":"text/plain","text":"x"}`, "context_blobs",
				`SELECT count(*)::text FROM context_blobs WHERE title = $1`, "clb blob" + tag},
			{"blob_link", "blob_link", `{"id":"` + linked + `","context_block_id":"` + ref + `"}`, "context_blobs",
				`SELECT count(*)::text FROM context_blobs WHERE id = $1::uuid AND context_block_id IS NOT NULL`, linked},
		} {
			t.Run(path+" "+c.name, func(t *testing.T) {
				hash := f.stage(t, c.tool, c.args)
				pid, release := holdTable(t, f.side, c.held, "SHARE")
				_, leave := f.start(t, path, confirmOver(path, hash))
				if !waitParked(t, f.side, pid, true, 10*time.Second) {
					t.Fatal("the confirmed write never reached its statement")
				}
				leave()
				<-f.over
				release()
				if card, n := f.card(t, hash), f.one(t, c.written, c.id); card != "open" || n != "0" {
					t.Errorf("the client left before the write: the card is %s and %s written, want open and 0", card, n)
				}
				pid, release = holdTable(t, f.side, c.held, "SHARE")
				one, _ := f.start(t, path, confirmOver(path, hash))
				if !waitParked(t, f.side, pid, true, 10*time.Second) {
					release()
					t.Fatalf("the next confirm does not get to its write: %s", <-one)
				}
				other, _ := f.start(t, path, confirmOver(path, hash))
				if !f.parkedBehind(t, pid) {
					t.Error("a second confirm does not wait for the one that is writing")
				}
				release()
				<-f.over
				<-f.over
				if a := <-one; !executed(a) {
					t.Errorf("the next confirm: %s, want the write executed", a)
				}
				if a := <-other; !strings.Contains(a, saysExecuted) {
					t.Errorf("the confirm beside it: %s, want %q", a, saysExecuted)
				}
				if card, n := f.card(t, hash), f.one(t, c.written, c.id); card != "consumed" || n != "1" {
					t.Errorf("after them the card is %s and %s written, want consumed and 1", card, n)
				}
			})
		}
		f.confirmWrites(t, false)
	}
}

// The client leaves in the COMMIT of the confirmed write: card and write land
// together, and the next confirm says that it was executed.
func TestClientLeavesInTheCommitOfAConfirm(t *testing.T) {
	f := newLeaving(t)
	for _, ddl := range []string{
		`CREATE TABLE clb_held ()`,
		`CREATE FUNCTION clb_hold() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM 1 FROM clb_held; RETURN NULL; END $$`,
		`CREATE CONSTRAINT TRIGGER clb_hold AFTER INSERT ON context_blocks DEFERRABLE INITIALLY DEFERRED
		 FOR EACH ROW WHEN (NEW.title LIKE 'clb commit%') EXECUTE FUNCTION clb_hold()`,
	} {
		f.exec(t, ddl)
	}
	f.confirmWrites(t, true)
	for _, path := range confirmPaths {
		title := "clb commit " + path
		hash := f.stage(t, "store", `{"category":"learnings","title":"`+title+`","content":"x"}`)
		pid, release := holdTable(t, f.side, "clb_held", "ACCESS EXCLUSIVE")
		_, leave := f.start(t, path, confirmOver(path, hash))
		if !waitParked(t, f.side, pid, true, 10*time.Second) {
			t.Fatalf("%s: the confirm never reached its COMMIT", path)
		}
		leave()
		time.Sleep(200 * time.Millisecond)
		release()
		<-f.over
		if card, n := f.card(t, hash), f.one(t, `SELECT count(*)::text FROM context_blocks WHERE title = $1`, title); card != "consumed" || n != "1" {
			t.Errorf("%s: the card is %s and %s blocks are written, want consumed and 1", path, card, n)
		}
		if a := f.ask(t, path, confirmOver(path, hash)); !strings.Contains(a, saysExecuted) {
			t.Errorf("%s: the next confirm: %s, want %q", path, a, saysExecuted)
		}
	}
}

// A second confirm of a card whose first is still writing waits for it, and
// then answers what became of it: executed, or, when the first one's client
// left, it executes the write itself. A card that expires meanwhile is no
// exception: the second confirm must not say that nothing was written while
// the first is about to commit.
func TestSecondConfirmWaitsForTheFirst(t *testing.T) {
	f := newLeaving(t)
	f.confirmWrites(t, true)
	for _, path := range confirmPaths {
		for _, c := range []struct {
			name           string
			leaves, lapses bool
			second         string // "" for a confirm that executes the write
			blocks         string
		}{
			{"the first executes it", false, false, saysExecuted, "1"},
			{"the first is given up", true, false, "", "1"},
			{"the first executes it, expired meanwhile", false, true, saysExecuted, "1"},
			{"the first is given up, expired meanwhile", true, true, saysExpired, "0"},
		} {
			t.Run(path+" "+c.name, func(t *testing.T) {
				title := "clb second " + path + " " + c.name
				hash := f.stage(t, "store", `{"category":"learnings","title":"`+title+`","content":"x"}`)
				pid, release := holdTable(t, f.side, "context_blocks", "SHARE")
				var first <-chan string
				var leave context.CancelFunc
				// The way to the card has no bound: a first confirm that finds
				// it expired already asks again.
				for turn := 1; ; turn++ {
					if c.lapses {
						f.exec(t, `UPDATE context_pending_writes SET expires_at = clock_timestamp() + interval '1500 ms' WHERE payload_hash = $1`, hash)
					}
					first, leave = f.start(t, path, confirmOver(path, hash))
					parked, over := false, false
					for deadline := time.Now().Add(10 * time.Second); !parked && !over && time.Now().Before(deadline); {
						select {
						case <-f.over:
							over = true
						default:
							parked = waitParked(t, f.side, pid, true, 0)
						}
					}
					if parked {
						break
					}
					if !over {
						t.Fatal("the first confirm never reached its statement")
					}
					if a := <-first; !c.lapses || turn == 10 || !strings.Contains(a, saysExpired) {
						t.Fatalf("the first confirm ended in front of its statement: %s", a)
					}
				}
				if c.lapses {
					time.Sleep(1700 * time.Millisecond)
				}
				second, _ := f.start(t, path, confirmOver(path, hash))
				if !f.parkedBehind(t, pid) {
					t.Errorf("the second confirm does not wait for the first")
				}
				if c.leaves {
					leave()
					<-f.over
				}
				release()
				<-f.over
				if !c.leaves {
					<-f.over
					if a := <-first; !executed(a) {
						t.Errorf("the first confirm: %s", a)
					}
				}
				if a := <-second; !strings.Contains(a, c.second) || executed(a) != (c.second == "") {
					t.Errorf("the second confirm: %s, want %q", a, c.second)
				}
				if n := f.one(t, `SELECT count(*)::text FROM context_blocks WHERE title = $1`, title); n != c.blocks {
					t.Errorf("%s blocks, want %s", n, c.blocks)
				}
			})
		}
	}
}

// A second confirm that looked its card up before the first one committed and
// reads the block after it finds the block changed or gone: by the card's own
// write. It must not tell its client to stage that again.
func TestSecondConfirmReadsTheBlockTheFirstOneWrote(t *testing.T) {
	f := newLeaving(t)
	ctx := context.Background()
	for _, path := range confirmPaths {
		for _, tool := range []string{"update", "archive", "store_batch"} {
			t.Run(path+" "+tool, func(t *testing.T) {
				f.confirmWrites(t, false)
				id := f.block(t, "clb own "+tool+" "+path)
				f.confirmWrites(t, true)
				args := `{"id":"` + id + `"}`
				switch tool {
				case "update":
					args = `{"id":"` + id + `","content":"second"}`
				case "store_batch":
					args = `{"items":[{"id":"` + id + `","content":"second"}]}`
				}
				hash := f.stage(t, tool, args)
				// The first waits for its write, a lock of the whole table waits
				// behind it, and the second's read of the block behind that one.
				pid, release := holdTable(t, f.side, "context_blocks", "SHARE")
				first, _ := f.start(t, path, confirmOver(path, hash))
				if !waitParked(t, f.side, pid, true, 10*time.Second) {
					t.Fatal("the first confirm never reached its statement")
				}
				tx, err := f.side.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				var between int32
				if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&between); err != nil {
					t.Fatal(err)
				}
				locked := make(chan error, 1)
				go func() {
					_, err := tx.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS EXCLUSIVE MODE`)
					locked <- err
				}()
				if !f.parkedBehind(t, pid) {
					t.Fatal("the lock of the table does not wait behind the first confirm")
				}
				second, _ := f.start(t, path, confirmOver(path, hash))
				if !waitParked(t, f.side, between, true, 10*time.Second) {
					t.Fatal("the second confirm does not wait at its read of the block")
				}
				release()
				if err := <-locked; err != nil {
					t.Fatal(err)
				}
				_ = tx.Rollback(ctx)
				<-f.over
				<-f.over
				if a := <-first; !executed(a) {
					t.Errorf("the first confirm: %s", a)
				}
				if a := <-second; !strings.Contains(a, saysExecuted) {
					t.Errorf("the second confirm: %s, want %q", a, saysExecuted)
				}
			})
		}
	}
}

// A card that was not executed and never will be answers so: it expired, or
// its confirm was refused, also when the client left before it read the
// refusal. Another key learns none of that.
func TestConfirmOfALapsedCardSaysThatNothingWasWritten(t *testing.T) {
	f := newLeaving(t)
	for _, path := range confirmPaths {
		tag := " " + strings.Trim(path, "/")
		id := f.block(t, "clb lapse a"+tag)
		f.block(t, "clb lapse b"+tag)
		f.confirmWrites(t, true)
		expired := f.stage(t, "store", `{"category":"learnings","title":"clb expired`+tag+`","content":"x"}`)
		// A card that lived for a microsecond, not one that is a minute old: the
		// table is a hypertable with chunks of an hour on created_at, and a row
		// moved back over the full hour violates the constraint of its chunk.
		f.exec(t, `UPDATE context_pending_writes SET expires_at = created_at + interval '1 microsecond' WHERE payload_hash = $1`, expired)
		if a := f.ask(t, path, confirmOver(path, expired)); !strings.Contains(a, "it expired at ") || !strings.Contains(a, saysExpired) {
			t.Errorf("%s: a confirm of an expired card: %s", path, a)
		}
		// The title is taken only after the stage: the write refuses it.
		rename := `{"id":"` + id + `","title":"clb taken` + tag + `"}`
		refused := f.stage(t, "update", rename)
		taken := f.block(t, "clb taken"+tag)
		if a := f.ask(t, path, confirmOver(path, refused)); !strings.Contains(a, "confirmed update not executed, the stage token is consumed: ") {
			t.Errorf("%s: the refused confirm: %s", path, a)
		}
		if card := f.card(t, refused); card != "refused" {
			t.Errorf("%s: the card of the refused confirm is %s", path, card)
		}
		if a := f.ask(t, path, confirmOver(path, refused)); !strings.Contains(a, saysRefused) {
			t.Errorf("%s: the next confirm of the refused card: %s, want %q", path, a, saysRefused)
		}

		// Staged anew and executed, the same hash no longer says otherwise.
		if again := f.stage(t, "store", `{"category":"learnings","title":"clb expired`+tag+`","content":"x"}`); again != expired {
			t.Fatalf("%s: the same payload has another hash", path)
		}
		if a := f.ask(t, path, confirmOver(path, expired)); !executed(a) {
			t.Errorf("%s: a confirm after staging anew: %s", path, a)
		}
		if a := f.ask(t, path, confirmOver(path, expired)); !strings.Contains(a, saysExecuted) {
			t.Errorf("%s: and once more: %s, want %q", path, a, saysExecuted)
		}
		f.exec(t, `UPDATE context_blocks SET is_archived = true WHERE id = $1::uuid`, taken)
		if again := f.stage(t, "update", rename); again != refused {
			t.Fatalf("%s: the same update of an unchanged block has another hash", path)
		}
		if a := f.ask(t, path, confirmOver(path, refused)); !executed(a) {
			t.Errorf("%s: a confirm of the refused update staged anew: %s", path, a)
		}
		if a := f.ask(t, path, confirmOver(path, refused)); !strings.Contains(a, saysExecuted) {
			t.Errorf("%s: and once more: %s, want %q", path, a, saysExecuted)
		}

		// The blob of a link is gone when it is confirmed: a verdict on the card,
		// so over REST no 5xx, for which the web chat would offer it again.
		linked, ref := f.blob(t, "clb gone"+tag), f.block(t, "clb gone ref"+tag)
		gone := f.stage(t, "blob_link", `{"id":"`+linked+`","context_block_id":"`+ref+`"}`)
		f.exec(t, `DELETE FROM context_blobs WHERE id = $1::uuid`, linked)
		req := httptest.NewRequest("POST", path, strings.NewReader(confirmOver(path, gone)))
		req.Header.Set("Authorization", "Bearer "+f.keys["admin"])
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		f.router.ServeHTTP(rec, req)
		if want := map[string]int{"/api/confirm": http.StatusConflict, "/mcp": http.StatusOK}[path]; rec.Code != want || !strings.Contains(rec.Body.String(), "blob no longer accessible") {
			t.Errorf("%s: a confirm of a link whose blob is gone: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		if a := f.ask(t, path, confirmOver(path, gone)); !strings.Contains(a, saysRefused) {
			t.Errorf("%s: and once more: %s, want %q", path, a, saysRefused)
		}

		// A card of another version of the server says neither.
		later := f.stage(t, "store", `{"category":"learnings","title":"clb later`+tag+`","content":"x"}`)
		f.exec(t, `UPDATE context_pending_writes SET payload = jsonb_set(payload, '{op}', '"later"') WHERE payload_hash = $1`, later)
		if a := f.ask(t, path, confirmOver(path, later)); !strings.Contains(a, "staged payload unreadable") {
			t.Errorf("%s: a confirm of an op this server does not know: %s", path, a)
		}

		f.exec(t, `UPDATE context_pending_writes SET api_key_id = gen_random_uuid() WHERE payload_hash = ANY($1)`, []string{expired, refused, later})
		unknown := f.ask(t, path, confirmOver(path, strings.Repeat("0", 64)))
		for _, hash := range []string{expired, refused, later} {
			if a := f.ask(t, path, confirmOver(path, hash)); a != unknown {
				t.Errorf("%s: another key's card answers %s, an unknown hash %s", path, a, unknown)
			}
		}
		f.confirmWrites(t, false)
	}
}

// The client of a batch leaves at its third item: no block, and no write
// booked. Before, the two items written before it stayed booked. The update
// item makes the staged batch run its items too, in the check of its stage.
func TestClientLeavesBetweenTheItemsOfABatch(t *testing.T) {
	f := newLeaving(t)
	for _, ddl := range []string{
		`CREATE TABLE clb_held ()`,
		`CREATE FUNCTION clb_hold() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM 1 FROM clb_held; RETURN NULL; END $$`,
		`CREATE TRIGGER clb_hold AFTER INSERT ON context_blocks FOR EACH ROW WHEN (NEW.title = 'clb cut c') EXECUTE FUNCTION clb_hold()`,
	} {
		f.exec(t, ddl)
	}
	seed := f.block(t, "clb seed of the cut")
	state := func() string {
		return f.one(t, `SELECT (SELECT count(*) FROM context_blocks WHERE title LIKE 'clb cut%') || ' blocks, ' ||
			(SELECT count(*) FROM context_access_log WHERE action = 'write' AND block_id IS NULL) || ' writes booked without a block, ' ||
			(SELECT count(*) FROM context_pending_writes) || ' cards'`)
	}
	items := `{"items":[`
	for _, item := range []string{"a", "b", "c"} {
		items += `{"category":"learnings","title":"clb cut ` + item + `","content":"x"},`
	}
	items += `{"id":"` + seed + `","content":"second"}]}`
	for _, c := range []struct {
		name, path, body string
		staged           bool
	}{
		{"POST /api/store/batch", "/api/store/batch", items, false},
		{"store_batch", "/mcp", mcpCall("store_batch", items), false},
		{"staged store_batch", "/mcp", mcpCall("store_batch", items), true},
	} {
		f.confirmWrites(t, c.staged)
		pid, release := holdTable(t, f.side, "clb_held", "ACCESS EXCLUSIVE")
		_, leave := f.start(t, c.path, c.body)
		if !waitParked(t, f.side, pid, true, 10*time.Second) {
			t.Fatalf("%s: the batch never reached its third item", c.name)
		}
		leave()
		<-f.over
		release()
		if got := state(); got != "0 blocks, 0 writes booked without a block, 0 cards" {
			t.Errorf("%s: %s, want none", c.name, got)
		}
	}
}

// The intent of a blob write is booked before the write. A client that leaves
// in between leaves no intent behind; one that is refused has paid for it.
func TestClientLeavesBetweenTheIntentAndItsBlob(t *testing.T) {
	f := newLeaving(t)
	blob, ref := f.blob(t, "clb intent linked"), f.block(t, "clb intent ref")
	booked := func() string {
		return f.one(t, `SELECT count(*)::text FROM context_access_log WHERE action = 'blob-write'`)
	}
	put := `{"category":"files","title":"clb intent","filename":"f","mime_type":"text/plain","text":"x"}`
	link := `{"id":"` + blob + `","context_block_id":"` + ref + `"}`
	before := booked()
	for _, c := range []struct {
		name, path, body, held string
		staged                 bool
	}{
		{"REST store", "/api/blob/store", blobBody("clb intent"), "context_blobs", false},
		{"blob_store", "/mcp", mcpCall("blob_store", put), "context_blobs", false},
		{"blob_link", "/mcp", mcpCall("blob_link", link), "context_blobs", false},
		{"staged blob_store", "/mcp", mcpCall("blob_store", put), "context_pending_writes", true},
		{"staged blob_link", "/mcp", mcpCall("blob_link", link), "context_pending_writes", true},
	} {
		f.confirmWrites(t, c.staged)
		pid, release := holdTable(t, f.side, c.held, "SHARE")
		_, leave := f.start(t, c.path, c.body)
		if !waitParked(t, f.side, pid, true, 10*time.Second) {
			t.Fatalf("%s: never reached its statement", c.name)
		}
		if during := booked(); during == before {
			t.Errorf("%s: no intent while the write runs, so a write beside it does not see it", c.name)
		}
		leave()
		<-f.over
		release()
		if after := booked(); after != before {
			t.Errorf("%s: %s intents after a write given up with its client, want the %s from before", c.name, after, before)
		}
	}

	// In its COMMIT the blob, or its card, is stored, so the intent stands.
	for _, ddl := range []string{
		`CREATE TABLE clb_held ()`,
		`CREATE FUNCTION clb_hold() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM 1 FROM clb_held; RETURN NULL; END $$`,
		`CREATE CONSTRAINT TRIGGER clb_hold AFTER INSERT OR UPDATE ON context_blobs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION clb_hold()`,
		`CREATE CONSTRAINT TRIGGER clb_hold AFTER INSERT ON context_pending_writes DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION clb_hold()`,
	} {
		f.exec(t, ddl)
	}
	for _, c := range []struct {
		name, body, stored string
		staged             bool
	}{
		{"blob_store", mcpCall("blob_store", put), `SELECT count(*)::text FROM context_blobs WHERE title = 'clb intent'`, false},
		{"blob_link", mcpCall("blob_link", link), `SELECT count(context_block_id)::text FROM context_blobs`, false},
		{"staged blob_store", mcpCall("blob_store", put), `SELECT count(*)::text FROM context_pending_writes WHERE op = 'blob_store'`, true},
		{"staged blob_link", mcpCall("blob_link", link), `SELECT count(*)::text FROM context_pending_writes WHERE op = 'blob_link'`, true},
	} {
		f.confirmWrites(t, c.staged)
		before := booked()
		pid, release := holdTable(t, f.side, "clb_held", "ACCESS EXCLUSIVE")
		_, leave := f.start(t, "/mcp", c.body)
		if !waitParked(t, f.side, pid, true, 10*time.Second) {
			t.Fatalf("%s: never reached its COMMIT", c.name)
		}
		leave()
		time.Sleep(200 * time.Millisecond)
		release()
		<-f.over
		if n := f.one(t, c.stored); n != "1" || booked() == before {
			t.Errorf("%s: a client that left in the COMMIT: %s stored, %s intents with %s before; want one of each", c.name, n, booked(), before)
		}
	}
	f.confirmWrites(t, false)
	f.exec(t, `DROP TRIGGER clb_hold ON context_blobs`)

	before = booked()
	// A fault of the server is not the request's either; a refusal is.
	f.exec(t, `CREATE FUNCTION clb_fault() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'clb'; END $$`)
	f.exec(t, `CREATE TRIGGER clb_fault BEFORE INSERT OR UPDATE ON context_blobs FOR EACH ROW EXECUTE FUNCTION clb_fault()`)
	for _, body := range []string{mcpCall("blob_store", put), mcpCall("blob_link", link)} {
		if a := f.ask(t, "/mcp", body); !strings.Contains(a, `"isError":true`) {
			t.Errorf("a write the server fails: %s", a)
		}
	}
	if after := booked(); after != before {
		t.Errorf("%s intents after writes the server failed, want the %s from before", after, before)
	}
	f.ask(t, "/mcp", mcpCall("blob_link", `{"id":"`+blob+`","context_block_id":"00000000-0000-4000-8000-000000000000"}`))
	if after := booked(); after == before {
		t.Error("a refused blob_link booked no intent: probing ids costs the prober nothing")
	}
	before = booked()
	f.exec(t, `DROP TRIGGER clb_fault ON context_blobs`)
	f.exec(t, `ALTER TABLE context_blobs ADD CONSTRAINT clb_refused CHECK (title <> 'clb refused')`)
	if a := f.ask(t, "/mcp", mcpCall("blob_store", strings.Replace(put, "clb intent", "clb refused", 1))); !strings.Contains(a, "clb_refused") || booked() == before {
		t.Errorf("a payload the database refuses: %s; %s intents with %s before, want one more", a, booked(), before)
	}
}

// guard_resolve keep over a flagged block and two the guard's verdict
// archived: the list is one transaction, each of the two another. The client
// leaves while the first of them waits, and the call is still finished.
func TestClientLeavesBetweenTheBlocksOfAGuardKeep(t *testing.T) {
	f := newLeaving(t)
	for _, path := range []string{"/api/manage", "/mcp"} {
		var ids []string
		for _, s := range []string{"live", "arch1", "arch2"} {
			ids = append(ids, f.block(t, "clb guard "+s+path))
		}
		f.exec(t, `UPDATE context_blocks SET guard_status = 'needs_review' WHERE id = $1::uuid`, ids[0])
		f.exec(t, `UPDATE context_blocks SET guard_status = 'archived_verdict', is_archived = true WHERE id = ANY($1::uuid[])`, ids[1:])
		ctx := context.Background()
		tx, err := f.side.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var pid int32
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM (SELECT pg_advisory_xact_lock_shared(hashtext('ctx:supersedes:' || scope))
			FROM context_blocks WHERE id = $1::uuid) l`, ids[0]).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		list := `["` + strings.Join(ids, `","`) + `"]`
		body := `{"action":"guard-resolve","data":{"ids":` + list + `,"resolution":"keep"}}`
		if path == "/mcp" {
			body = mcpCall("guard_resolve", `{"ids":`+list+`,"resolution":"keep"}`)
		}
		_, leave := f.start(t, path, body)
		if !waitParked(t, f.side, pid, true, 10*time.Second) {
			t.Fatalf("%s: the keep never waited for the scope's lock", path)
		}
		leave()
		time.Sleep(200 * time.Millisecond)
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		<-f.over
		if n := f.one(t, `SELECT count(*)::text FROM context_blocks WHERE id = ANY($1::uuid[]) AND NOT is_archived AND guard_status = 'active'`, ids); n != "3" {
			t.Errorf("%s: %s of 3 blocks are kept", path, n)
		}
	}
}

// An authorization code and a refresh token are spent like a card: by the
// transaction that writes the token they are for. The client that left in
// between sends the same one again and gets its token; before, it had to send
// its user through the authorization, or was logged out.
func TestClientLeavesBetweenACodeAndItsToken(t *testing.T) {
	f := newLeaving(t)
	ctx := context.Background()
	client, _, err := store.RegisterOAuthClient(ctx, f.side, store.RegisterOAuthClientSpec{
		Label: "clb", TokenEndpointAuthMethod: "none", Source: "admin", RedirectURIs: []string{"https://claude.ai/api/mcp/auth_callback"},
	})
	if err != nil {
		t.Fatal(err)
	}
	const verifier = "clbverifierclbverifierclbverifierclbverifierclb"
	challenge, codeHash := sha256.Sum256([]byte(verifier)), sha256.Sum256([]byte("clb-code"))
	if err := store.PutOAuthCode(ctx, f.side, hex.EncodeToString(codeHash[:]), store.OAuthCode{
		APIKeyID: f.one(t, `SELECT id::text FROM context_api_keys`), PrincipalID: f.one(t, `SELECT principal_id::text FROM context_api_keys`),
		ClientID: client.ClientID, RedirectURI: "https://claude.ai/api/mcp/auth_callback",
		CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	form := func(r *http.Request) {
		r.Header.Del("Authorization")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	token := func(code string) string {
		return "grant_type=authorization_code&code=" + code + "&code_verifier=" + verifier + "&client_id=" + client.ClientID
	}
	cutOff := func(what, table, path, body string, mod func(*http.Request)) {
		t.Helper()
		pid, release := holdTable(t, f.side, table, "SHARE")
		_, leave := f.start(t, path, body, mod)
		if !waitParked(t, f.side, pid, true, 10*time.Second) {
			t.Fatalf("%s: never reached its write", what)
		}
		leave()
		<-f.over
		release()
	}

	cutOff("code", "context_access_tokens", "/token", token("clb-code"), form)
	if a := f.ask(t, "/token", token("clb-code"), form); !strings.Contains(a, `"access_token"`) {
		t.Errorf("the code again, after its client left before the token: %s, want the token", a)
	}
	if a := f.ask(t, "/token", token("clb-code"), form); !strings.Contains(a, "invalid_grant") {
		t.Errorf("a code whose token was minted, once more: %s", a)
	}

	var cookies []*http.Cookie
	keep := func(r *http.Request) {
		r.Header.Del("Authorization")
		for _, c := range cookies {
			r.AddCookie(c)
		}
	}
	login, err := http.Post(f.url+"/auth/login", "application/json", strings.NewReader(`{"api_key":"`+f.keys["admin"]+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = login.Body.Close()
	<-f.over
	if cookies = login.Cookies(); len(cookies) != 2 {
		t.Fatalf("login: %d, %d cookies", login.StatusCode, len(cookies))
	}
	cutOff("refresh", "context_web_sessions", "/auth/refresh", "", keep)
	if a := f.ask(t, "/auth/refresh", "", keep); !strings.Contains(a, `"success":true`) {
		t.Errorf("the refresh again, after its client left before the session followed: %s", a)
	}
	if n := f.one(t, `SELECT count(*)::text FROM context_access_tokens a JOIN context_web_sessions s ON s.access_token_id = a.id WHERE a.revoked_at IS NULL`); n != "1" {
		t.Errorf("%s live sessions, want the one that was refreshed", n)
	}
}
