package events

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testrefused"
)

// Issue #745: the distill prompt is held to the window of the rows that
// serve it. A chunk its prompt leaves out is booked as processed and never
// comes back, so the group is sized to the budget before the call.

// distillWindowPool is a pool whose digest rows declare the given windows; a
// negative one is an external row's.
func distillWindowPool(windows ...int) *backends.Pool {
	rows := make([]backends.Backend, len(windows))
	for i, w := range windows {
		rows[i] = dvRow("row"+strings.Repeat("i", i), "http://unused", 100-i, nil)
		rows[i].NumCtx = max(w, -w)
		if w < 0 {
			rows[i].Locality = backends.LocalityExternal
		}
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest(rows)
	return p
}

// TestDistillPromptBudgetReadsTheRowsOfTheCall: the largest window lowers
// the ceiling, a row without one counts with the operator's fallback,
// and an external row, which this call never walks (LocalOnly), does not count.
func TestDistillPromptBudgetReadsTheRowsOfTheCall(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pool     *backends.Pool
		fallback int
		want     int
	}{
		{"large window", distillWindowPool(393216), 0, promptguard.BudgetDistill},
		{"small window behind a large one", distillWindowPool(393216, 8192), 0, promptguard.BudgetDistill},
		{"small windows", distillWindowPool(4096, 8192), 0, promptguard.RuneBudget(8192)},
		{"no window", distillWindowPool(0), 0, promptguard.BudgetDistill},
		{"no window, fallback", distillWindowPool(0), 8192, promptguard.RuneBudget(8192)},
		{"external row beside a small one", distillWindowPool(-393216, 8192), 0, promptguard.RuneBudget(8192)},
	} {
		if got := distillPromptBudget(distillRows(tc.pool, tc.fallback)); got != tc.want {
			t.Errorf("%s: budget %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestDistillGroupIsWhatThePromptHoldsWhole: a group is the longest prefix
// that no rendering a row is sent cuts, never less than one item; at the
// ceiling the default group of prose is taken whole.
func TestDistillGroupIsWhatThePromptHoldsWhole(t *testing.T) {
	items := dvItems(5, 1500)
	if n := distillGroupSize(dvItems(5, 4000), distillRows(distillWindowPool(393216), 0), promptguard.BudgetDistill); n != 5 {
		t.Errorf("the default group of prose at the ceiling: %d items, want 5", n)
	}
	for _, picks := range []map[string]string{nil, {promptDistill.ID: "source-language"}} {
		body := distillSystemPrompt
		if picks != nil {
			body = distillVariants["source-language"]
		}
		for _, window := range []int{16384, 8192, 4096, 2048} {
			row := dvRow("row", "http://unused", 1, picks)
			row.NumCtx = window
			pool := backends.NewPool(nil, nil)
			pool.SeedSnapshotForTest([]backends.Backend{row})
			budget := promptguard.RuneBudget(window)
			n := distillGroupSize(items, distillRows(pool, 0), budget)
			if n < 1 || n > len(items) {
				t.Fatalf("window %d: group of %d", window, n)
			}
			if n > 1 && distillCuts(items[:n], body, budget) {
				t.Errorf("window %d, picks %v: a group of %d is cut", window, picks, n)
			}
			if n < len(items) && !distillCuts(items[:n+1], body, budget) {
				t.Errorf("window %d, picks %v: a group of %d, and %d items are held whole too", window, picks, n, n+1)
			}
		}
	}
}

// TestDistillBooksWhatItsPromptsShowed (#745): whatever the windows of the
// rows and the prompt variants they pick, a chunk is booked as processed only
// after it stood whole in a prompt that was sent, and what is not booked ends
// the tick to wait. Every width of a band around the window of the row that
// sizes the prompt, for a smaller and a larger row beside it, before it and
// behind it, with and without the longer variant; and the same around a window
// that is short of a chunk. Booked by the size of the group alone, the second
// chunk was lost where the small row's rendering left it out and was short
// enough for its window.
func TestDistillBooksWhatItsPromptsShowed(t *testing.T) {
	var mu sync.Mutex
	var sent strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		for _, m := range body.Messages {
			sent.WriteString(m.Content)
		}
		mu.Unlock()
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"insights\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	items := append(dvItems(1, 3000), dxItem("019f5b5f-e51c-7a94-a374-91c104490099", 7, strings.Repeat("the second chunk names the pump ", 7)[:200]))
	pick := map[string]string{promptDistill.ID: "source-language"}
	booked, waited := 0, 0
	// The first window holds the long chunk beside either body, the second
	// beside none.
	for _, window := range []int{3063, 2500} {
		for _, picks := range [][2]map[string]string{{nil, nil}, {pick, nil}, {nil, pick}, {pick, pick}} {
			for _, otherFirst := range []bool{true, false} {
				for other := window - 200; other <= window+200; other++ {
					a, b := dvRow("other", srv.URL, 2, picks[0]), dvRow("sizing", srv.URL, 1, picks[1])
					a.NumCtx, b.NumCtx = other, window
					if !otherFirst {
						b.Priority = 3
					}
					bpool := backends.NewPool(nil, nil)
					bpool.SeedSnapshotForTest([]backends.Backend{a, b})
					s := &Scheduler{backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
					tick := distillTick{opts: distillCallOpts{numPredict: 512, timeout: 5 * time.Second, rowsPerCall: 5, breakerFailures: 3, breakerCooldown: time.Minute}}
					mu.Lock()
					sent.Reset()
					mu.Unlock()
					res := s.distillExtract(context.Background(), tick, items)
					mu.Lock()
					wire := sent.String()
					mu.Unlock()
					for i := range items[:res.processed] {
						if !strings.Contains(wire, items[i].Text) {
							t.Fatalf("other row of %d (first %v, picks %v): chunk %d is booked and stood whole in no prompt (%d calls)", other, otherFirst, picks, i, res.calls)
						}
					}
					if res.processed < len(items) && res.stop != distillSkipBudget {
						t.Fatalf("other row of %d (first %v, picks %v): %d of %d chunks booked and the tick goes on (stop %q)", other, otherFirst, picks, res.processed, len(items), res.stop)
					}
					if res.processed == len(items) {
						booked++
					} else {
						waited++
					}
				}
			}
		}
	}
	if booked == 0 || waited == 0 {
		t.Errorf("%d cases booked every chunk, %d wait: the bands measure one side alone", booked, waited)
	}
	t.Logf("%d cases booked every chunk, %d wait", booked, waited)
}

// TestDistillCallBooksWhatItSent (#745): what a call books is read off the
// rendering it sent, whatever group it was handed (the rows can change after
// the group is sized): the answering row's, and where the call failed and
// nobody says which one went out, the least of those a row could be sent.
func TestDistillCallBooksWhatItSent(t *testing.T) {
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	items := dvItems(3, 600)
	variant := distillVariants["source-language"]
	// The budget that holds two chunks beside the body and one beside the
	// longer variant.
	budget := promptguard.BudgetDistill
	for !distillCuts(items[:2], distillSystemPrompt, budget-1) {
		budget--
	}
	if !distillCuts(items[:2], variant, budget) || distillCuts(items[:1], variant, budget) {
		t.Fatal("premise: the variant shows one chunk whole")
	}
	for name, tc := range map[string]struct {
		picks  map[string]string // of the answering row; the other picks none
		status int
		want   int
	}{
		"the body":                 {nil, http.StatusOK, 2},
		"the variant":              {map[string]string{promptDistill.ID: "source-language"}, http.StatusOK, 1},
		"a failed call, one picks": {map[string]string{promptDistill.ID: "source-language"}, http.StatusInternalServerError, 1},
		"a failed call, none does": {nil, http.StatusInternalServerError, 2},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"insights\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}))
		t.Cleanup(srv.Close)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{dvRow("first", srv.URL, 2, tc.picks), dvRow("second", srv.URL, 1, nil)})
		s := &Scheduler{backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
		tick := distillTick{opts: distillCallOpts{numPredict: 512, timeout: 5 * time.Second, rowsPerCall: 5, breakerFailures: 3, breakerCooldown: time.Minute}}
		var res distillExtractResult
		res.rejects, res.g3 = map[string]int{}, map[string]int{}
		if s.distillOneCall(context.Background(), tick, items, budget, &res, &distillRuneMeter{}); res.books != tc.want {
			t.Errorf("%s: %d of 3 chunks booked, want %d", name, res.books, tc.want)
		}
	}
}

// TestDistillBooksAChunkTheCeilingCutsBesideTheVariant (#745): a chunk the
// ceiling holds beside the body and not beside the longer variant of the only
// row has no larger prompt to wait for. It is asked cut and booked, as at the
// ceiling of the body; read as the window's fault, the range would pay a call
// a tick and never move.
func TestDistillBooksAChunkTheCeilingCutsBesideTheVariant(t *testing.T) {
	n := promptguard.BudgetDistill
	for distillCuts(dvItems(1, n), distillSystemPrompt, promptguard.BudgetDistill) {
		n--
	}
	items := dvItems(1, n)
	if !distillCuts(items, distillVariants["source-language"], promptguard.BudgetDistill) {
		t.Fatal("premise: the variant holds the chunk whole as well")
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"insights\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	for _, window := range []int{393216, promptguard.TokenEstimate(promptguard.BudgetDistill) - 1} {
		row := dvRow("row", srv.URL, 1, map[string]string{promptDistill.ID: "source-language"})
		row.NumCtx = window
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		s := &Scheduler{backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
		calls = 0
		res := s.distillExtract(context.Background(), distillTick{opts: distillCallOpts{numPredict: 512, timeout: 5 * time.Second, rowsPerCall: 5,
			breakerFailures: 3, breakerCooldown: time.Minute}}, items)
		if res.processed != 1 || calls != 1 || res.stop != "" {
			t.Errorf("window %d: %d booked with %d calls, stop %q; want the chunk booked cut with one call", window, res.processed, calls, res.stop)
		}
	}
}

// TestDistillWaitsForTheVariantItsRowsPick (#745): a chunk the body shows
// whole and the longer variant of the row does not lacks a window like one no
// rendering holds; where no row that is sent it picks the variant it does not
// count, and at the ceiling nothing waits.
func TestDistillWaitsForTheVariantItsRowsPick(t *testing.T) {
	const window = 2700
	budget := promptguard.RuneBudget(window)
	body, variant := utf8.RuneCountInString(distillSystemPrompt), utf8.RuneCountInString(distillVariants["source-language"])
	if variant <= body {
		t.Fatalf("premise: the variant (%d runes) is longer than the body (%d)", variant, body)
	}
	// The longest chunk the body still shows whole.
	n := budget
	for distillCuts(dvItems(1, n), distillSystemPrompt, budget) {
		n--
	}
	group := dvItems(1, n)
	rows := func(small bool, picks map[string]string) llm.PromptRows {
		large := dvRow("large", "http://unused", 1, picks)
		large.NumCtx = window
		list := []backends.Backend{large}
		if small {
			b := dvRow("small", "http://unused", 2, map[string]string{promptDistill.ID: "source-language"})
			b.NumCtx = window / 2
			list = append(list, b)
		}
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotForTest(list)
		return distillRows(p, 0)
	}
	pick := map[string]string{promptDistill.ID: "source-language"}
	if !distillLacksWindow(group, rows(false, pick), budget) {
		t.Error("the row that picks the variant gets the chunk cut, want it to wait")
	}
	if distillLacksWindow(group, rows(false, nil), budget) {
		t.Error("the row without the variant waits, want the call")
	}
	if distillLacksWindow(group, rows(true, nil), budget) {
		t.Error("the variant of a small row that is never sent the prompt makes the chunk wait")
	}
	if distillLacksWindow(group, rows(false, pick), promptguard.BudgetDistill) {
		t.Error("the ceiling holds the group, and it waits")
	}
}

// TestDistillBooksNothingWhereNoRowHoldsThePrompt (#745): the pool changed
// between the budget and the call, and no row holds the prompt that was built.
// No call goes out, and the tick ends without a call counted, a group booked
// or a fault of the breaker.
func TestDistillBooksNothingWhereNoRowHoldsThePrompt(t *testing.T) {
	e := newDVEngine(t, http.StatusOK, `{"insights":[]}`)
	row := dvRow("row", e.srv.URL, 1, nil)
	row.NumCtx = 2048
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{row})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	s := &Scheduler{backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
	res := &distillExtractResult{rejects: map[string]int{}, g3: map[string]int{}}
	tick := distillTick{opts: distillCallOpts{numPredict: 512, timeout: 5 * time.Second, breakerFailures: 1, breakerCooldown: time.Minute}}
	stop := s.distillOneCall(context.Background(), tick, dvItems(3, 3000), promptguard.BudgetDistill, res, &distillRuneMeter{})
	if stop != distillSkipBudget || res.calls != 0 || s.distillBreak.open(time.Now()) {
		t.Errorf("stop %q, %d calls, breaker open %v; want %q, none, closed", stop, res.calls, s.distillBreak.open(time.Now()), distillSkipBudget)
	}
}

// distillTestHangUp stands for a server that takes the request and closes the
// connection without an answer.
const distillTestHangUp = -1

// TestDistillBooksNothingNoModelWasAsked (#745): a call that ends before a
// model had its prompt showed nothing, so nothing is booked, the tick ends and
// the range is asked whole once a row takes it. A failure that can come from
// the prompt itself is booked, as before: it can be the same on every retry,
// and the range would never move. Until now every failed call booked its group.
func TestDistillBooksNothingNoModelWasAsked(t *testing.T) {
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	// Bound for the whole test: the port of a server closed here would go to
	// one of the servers the loop starts, and that one answers.
	gone := testrefused.URL(t)
	for name, tc := range map[string]struct {
		status int
		row    func(b *backends.Backend, p *backends.Pool)
		booked bool
	}{
		"the row is in an active disable profile": {row: func(b *backends.Backend, p *backends.Pool) {
			p.SeedSnapshotDisabledByForTest([]backends.Backend{*b}, map[string]string{b.ID: "eject"})
		}},
		"the only row is external": {row: func(b *backends.Backend, p *backends.Pool) {
			b.Locality = backends.LocalityExternal
			p.SeedSnapshotForTest([]backends.Backend{*b})
		}},
		"no row": {row: func(_ *backends.Backend, p *backends.Pool) { p.SeedSnapshotForTest(nil) }},
		"nobody listens": {row: func(b *backends.Backend, p *backends.Pool) {
			b.Host = gone
			p.SeedSnapshotForTest([]backends.Backend{*b})
		}},
		"https to a port that speaks http": {row: func(b *backends.Backend, p *backends.Pool) {
			b.Host = strings.Replace(b.Host, "http://", "https://", 1)
			p.SeedSnapshotForTest([]backends.Backend{*b})
		}},
		"a wrong key":                {status: http.StatusUnauthorized},
		"no such model":              {status: http.StatusNotFound},
		"a rate limit":               {status: http.StatusTooManyRequests},
		"the engine is loading":      {status: http.StatusServiceUnavailable},
		"a proxy that lost its peer": {status: http.StatusBadGateway, booked: true},
		"a proxy that gave up":       {status: http.StatusGatewayTimeout, booked: true},
		"the connection breaks":      {status: distillTestHangUp, booked: true},
		"a server fault":             {status: http.StatusInternalServerError, booked: true},
		"the request itself refused": {status: http.StatusBadRequest, booked: true},
	} {
		status := tc.status
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if status == distillTestHangUp {
				panic(http.ErrAbortHandler)
			}
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"insights\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}))
		t.Cleanup(srv.Close)
		row := dvRow("row", srv.URL, 1, nil)
		bpool := backends.NewPool(nil, nil)
		if tc.row != nil {
			b := row
			tc.row(&b, bpool)
		} else {
			bpool.SeedSnapshotForTest([]backends.Backend{row})
		}
		s := &Scheduler{backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
		tick := distillTick{opts: distillCallOpts{numPredict: 512, timeout: 5 * time.Second, rowsPerCall: 1, breakerFailures: 9, breakerCooldown: time.Minute}}
		res := s.distillExtract(context.Background(), tick, dvItems(3, 600))
		if want := map[bool]int{true: 3}[tc.booked]; res.processed != want || (res.stop == distillSkipBreaker) == tc.booked {
			t.Errorf("%s: %d of 3 chunks booked, stop %q; want %d", name, res.processed, res.stop, want)
		}
		if tc.booked {
			continue
		}
		if res.calls > 1 {
			t.Errorf("%s: %d calls in the tick, want it to end with the first", name, res.calls)
		}
		status = 0
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		if res := s.distillExtract(context.Background(), tick, dvItems(3, 600)); res.processed != 3 || res.stop != "" {
			t.Errorf("%s, once the row is back: %d of 3 chunks booked, stop %q", name, res.processed, res.stop)
		}
	}
}

// TestDistillBooksWhatOneOfItsRowsRead: a call that failed on every row is
// booked when one of them can have shown its prompt to a model, and is not when
// each row ended before that, whatever ended the others. Judged by the call as a
// whole, one row that answered 401 made the refused connection of the next one
// look like a prompt that broke the engine, and a 503 counted on the last row
// only.
func TestDistillBooksWhatOneOfItsRowsRead(t *testing.T) {
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	// Its port stays taken: the port of a server closed here would go to one of
	// the servers below, and that one answers what should be refused.
	host := map[string]string{"refused": testrefused.URL(t)}
	// A server the prompt takes down: it hangs up, and answers the next request
	// that it is loading.
	var asked atomic.Int64
	crash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if asked.Add(1)%2 == 1 {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(crash.Close)
	host["crash"] = crash.URL
	for _, status := range []int{307, 401, 404, 429, 503, 500, 502, distillTestHangUp} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if status == distillTestHangUp {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(status)
		}))
		t.Cleanup(srv.Close)
		host[strconv.Itoa(status)] = srv.URL
	}
	read := map[string]bool{"500": true, "502": true, strconv.Itoa(distillTestHangUp): true, "crash": true}
	for first := range host {
		for second := range host {
			p := backends.NewPool(nil, nil)
			p.SeedSnapshotForTest([]backends.Backend{dvRow("a", host[first], 2, nil), dvRow("b", host[second], 1, nil)})
			s := &Scheduler{backendPool: p, distillBreak: &distillBreaker{}, dispatcher: d}
			tick := distillTick{opts: distillCallOpts{numPredict: 512, timeout: 5 * time.Second, rowsPerCall: 1, breakerFailures: 9, breakerCooldown: time.Minute}}
			res := s.distillExtract(context.Background(), tick, dvItems(2, 600))
			want := 0
			if read[first] || read[second] {
				want = 2
			}
			if res.processed != want {
				t.Errorf("%s, then %s: %d of 2 chunks booked, want %d", first, second, res.processed, want)
			}
		}
	}
}

// TestDistillBooksNoChunkWithoutAPrompt: a chunk the ceiling cuts is booked with
// the part a prompt showed of it. A window that has no room for any of it shows
// none, and the chunk waits for a larger one.
func TestDistillBooksNoChunkWithoutAPrompt(t *testing.T) {
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	shown := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		shown = strings.Contains(string(b), "chunk0")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"insights\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	items := dvItems(1, promptguard.BudgetDistill+100)
	booked := map[bool]int{}
	for window := 900; window <= 2700; window += 20 {
		row := dvRow("row", srv.URL, 1, nil)
		row.NumCtx = window
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotForTest([]backends.Backend{row})
		s := &Scheduler{backendPool: p, distillBreak: &distillBreaker{}, dispatcher: d}
		tick := distillTick{opts: distillCallOpts{numPredict: 512, timeout: 5 * time.Second, rowsPerCall: 5, breakerFailures: 3, breakerCooldown: time.Minute}}
		shown = false
		res := s.distillExtract(context.Background(), tick, items)
		booked[res.processed == 1]++
		if (res.processed == 1) != shown || (res.stop == distillSkipBudget) == shown {
			t.Errorf("window %d: %d booked, stop %q, %d calls; the prompt showed the chunk: %t", window, res.processed, res.stop, res.calls, shown)
		}
	}
	if booked[true] == 0 || booked[false] == 0 {
		t.Fatalf("premise: the band has windows that hold a part and windows that do not: %v", booked)
	}
}
