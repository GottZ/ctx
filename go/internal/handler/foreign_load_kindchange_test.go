package handler

// A change at a probed target (#726 review, #732 point 8): a new probe kind
// reads another counter family, so the sample of the old one is no start for
// the new one's hour — the history is dropped, the hour not compared, never
// compared falsely, and a round of the old kind that ends after the change
// writes nothing. A row that leaves the origin keeps the hour: its calls of
// the hour stay in the rollup under its keys, and the hour is read with
// every key the origin had since the hour's boundary sample. Driven through
// the production path: rows → foreignLoadTargets → kick (sync and the async
// round) → status row.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

// kindEngine is one engine on one origin whose /metrics speaks the sglang or
// the q4_batch vocabulary, with its completion counter set per round. hold,
// when set, keeps the next GET until it is closed; entered reports that GET.
type kindEngine struct {
	mu        sync.Mutex
	q4        bool
	responses int64
	running   int64
	q4body    []byte
	hold      chan struct{}
	entered   chan struct{}
}

var q4CompletedLine = regexp.MustCompile(`(?m)^(q4_batch:completed_requests_total\{[^}]*\}) [0-9.]+$`)

func (e *kindEngine) set(q4 bool, responses int64) {
	e.mu.Lock()
	e.q4, e.responses = q4, responses
	e.mu.Unlock()
}

func (e *kindEngine) serve(w http.ResponseWriter, _ *http.Request) {
	e.mu.Lock()
	q4, resp, run, hold, entered := e.q4, e.responses, e.running, e.hold, e.entered
	e.hold, e.entered = nil, nil
	e.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	if q4 {
		_, _ = w.Write(q4CompletedLine.ReplaceAll(e.q4body, []byte(fmt.Sprintf("${1} %d.0", resp))))
		return
	}
	fmt.Fprintf(w, "sglang:num_running_reqs{tp_rank=\"0\"} %d\n", run)
	fmt.Fprintf(w, "sglang:http_requests_active{endpoint=\"/v1/chat/completions\",method=\"POST\"} %d\n", run)
	fmt.Fprintf(w, "sglang:http_responses_total{endpoint=\"/v1/chat/completions\",method=\"POST\",status_code=\"200\"} %d\n", resp)
}

// kindRig is a detector over one engine, a stepped clock and an injected
// rollup that counts per rollup key.
type kindRig struct {
	t      *testing.T
	eng    *kindEngine
	srv    *httptest.Server
	d      *foreignLoadDetector
	logs   *flCapture
	clock  time.Time
	rollup map[string]int64
	reads  []string
	set    foreignLoadSettings
	mu     sync.Mutex
}

func newKindRig(t *testing.T) *kindRig {
	t.Helper()
	r := &kindRig{t: t, eng: &kindEngine{q4body: readQ4BatchFixture(t, "idle")}, logs: &flCapture{}, rollup: map[string]int64{}}
	r.srv = httptest.NewServer(http.HandlerFunc(r.eng.serve))
	t.Cleanup(r.srv.Close)
	r.d = newForeignLoadDetector(nil, nil)
	r.d.logger = slog.New(r.logs)
	r.d.now = func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.clock
	}
	r.d.hourlySum = func(_ context.Context, hour time.Time, keys []string) (int64, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.reads = append(r.reads, hour.Format("15:04"))
		var n int64
		for _, k := range keys {
			n += r.rollup[k]
		}
		return n, nil
	}
	r.set = foreignLoadSettings{timeout: 2 * time.Second, hysteresis: 2, minAbs: 5, minRatio: 0.01, grace: 7 * time.Second}
	return r
}

// row is a _global row on the engine's origin, marked with kind.
func (r *kindRig) row(name, kind string) backends.Backend {
	return backends.Backend{ID: name, Name: name, Host: r.srv.URL, Scope: backends.GlobalScope, Enabled: true,
		Metadata: map[string]any{"foreign_load_probe": kind}}
}

func (r *kindRig) at(hhmmss string) {
	r.t.Helper()
	c, err := time.Parse("2006-01-02 15:04:05", "2026-12-18 "+hhmmss)
	if err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	r.clock = c
	r.mu.Unlock()
}

// kick is one tick of the ticker over rows (kickForeignLoad's body).
func (r *kindRig) kick(rows []backends.Backend) {
	r.d.kick(context.Background(), foreignLoadTargets(rows, nil), r.set)
}

// settle waits for the round in flight to end.
func (r *kindRig) settle() {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for r.d.inflight.Load() {
		if time.Now().After(deadline) {
			r.t.Fatal("the round did not end")
		}
		time.Sleep(time.Millisecond)
	}
}

// round is one tick at hhmmss with the engine at (q4, responses), run to its end.
func (r *kindRig) round(hhmmss string, rows []backends.Backend, q4 bool, responses int64) foreignLoadRow {
	r.t.Helper()
	r.at(hhmmss)
	r.eng.set(q4, responses)
	r.kick(rows)
	r.settle()
	return (*r.d.section())[0]
}

func (r *kindRig) readHours() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.reads, ",")
}

func kindHourly(row foreignLoadRow) string {
	if row.Hourly == nil {
		return "none"
	}
	return fmt.Sprintf("%s engine=%d ctx=%d suspected=%v", row.Hourly.Hour.Format("15:04"), row.Hourly.EngineRequests, row.Hourly.CtxRequests, row.SuspectedHourly)
}

func TestForeignLoadKindChangeDropsTheHistory(t *testing.T) {
	r := newKindRig(t)
	sg := []backends.Backend{r.row("engine-chat", "sglang")}
	q4 := []backends.Backend{r.row("engine-chat", "q4_batch")}
	r.rollup["engine-chat"] = 5

	r.round("10:00:03", sg, false, 100) // the sglang counter stands for 10:00
	// The engine behind the origin is replaced and the row's marker follows
	// it within the hour: its counter has nothing to do with the old one.
	if got := r.round("11:00:02", q4, true, 10005); got.Probe != "q4_batch" || got.ProbeError != nil {
		t.Fatalf("row after the kind change: probe %q error %v", got.Probe, got.ProbeError)
	}
	got := r.round("11:00:10", q4, true, 10005)
	if got.Hourly != nil || got.SuspectedHourly || r.readHours() != "" {
		t.Fatalf("hour 10 across the kind change: %s, reads %q — want no comparison (100 of sglang against 10005 of q4_batch is no delta)",
			kindHourly(got), r.readHours())
	}
	// The new kind keeps its own history from its first boundary on.
	r.round("12:00:02", q4, true, 10010)
	got = r.round("12:00:10", q4, true, 10010)
	if kindHourly(got) != "11:00 engine=5 ctx=5 suspected=false" || r.readHours() != "11:00" {
		t.Fatalf("first hour of the new kind: %s, reads %q, want 11:00 engine=5 ctx=5", kindHourly(got), r.readHours())
	}
	// The same kind again keeps the history: a sync with an unchanged
	// target is no reset.
	r.round("13:00:02", q4, true, 10015)
	if got = r.round("13:00:10", q4, true, 10015); kindHourly(got) != "12:00 engine=5 ctx=5 suspected=false" {
		t.Fatalf("hour 12 under the same kind: %s", kindHourly(got))
	}
}

// A round of the old kind that is still reading the body when the kind
// changes ends after the change: its sample (of the old family) must not
// become the new kind's hour boundary.
func TestForeignLoadOldKindRoundEndsAfterTheChange(t *testing.T) {
	r := newKindRig(t)
	sg := []backends.Backend{r.row("engine-chat", "sglang")}
	q4 := []backends.Backend{r.row("engine-chat", "q4_batch")}
	r.rollup["engine-chat"] = 5

	r.round("10:00:03", sg, false, 100)
	// 11:00:01: a round of the sglang kind starts and its GET hangs.
	hold, entered := make(chan struct{}), make(chan struct{})
	r.eng.mu.Lock()
	r.eng.hold, r.eng.entered = hold, entered
	r.eng.mu.Unlock()
	r.at("11:00:01")
	r.eng.set(false, 150)
	r.kick(sg)
	<-entered
	// The marker changes meanwhile: the next tick syncs the target, its
	// round is skipped (one in flight).
	r.kick(q4)
	close(hold)
	r.settle()
	r.round("11:00:03", q4, true, 10000) // the q4_batch counter stands for 11:00
	r.round("12:00:02", q4, true, 10005)
	got := r.round("12:00:10", q4, true, 10005)
	if kindHourly(got) != "11:00 engine=5 ctx=5 suspected=false" {
		t.Fatalf("hour 11 after a late sglang round: %s, want 11:00 engine=5 ctx=5 (the late round wrote nothing)", kindHourly(got))
	}
	if n := r.logs.count("WARN status: foreign load hourly mismatch"); n != 0 {
		t.Fatalf("%d hourly mismatch WARNs, want 0", n)
	}
}

// A row that leaves the origin during the hour (#732 point 8): its calls of
// that hour stay in the rollup under its key, so the hour is read with the
// keys of every row the origin had since the boundary sample and compared.
// The next hour reads the keys the origin has. Rows that join the origin
// only add keys and keep the history.
func TestForeignLoadRowLeavingTheOriginKeepsTheHour(t *testing.T) {
	r := newKindRig(t)
	two := []backends.Backend{r.row("engine-a", "q4_batch"), r.row("engine-b", "q4_batch")}
	one := two[:1]
	r.rollup["engine-a"], r.rollup["engine-b"] = 50, 50
	keys := r.recordKeys()

	r.round("10:00:03", two, true, 1000)
	r.round("10:30:00", one, true, 1060) // engine-b is renamed, moved or deleted
	r.round("11:00:02", one, true, 1100)
	got := r.round("11:00:10", one, true, 1100)
	if kindHourly(got) != "10:00 engine=100 ctx=100 suspected=false" || r.readHours() != "10:00" {
		t.Fatalf("hour 10 after a row left the origin: %s, reads %q — want 10:00 engine=100 ctx=100 (engine-b's 50 under its key)",
			kindHourly(got), r.readHours())
	}
	if k := keys(); !slices.Contains(k, "engine-b") || !slices.Contains(k, "engine-a") {
		t.Fatalf("hour 10 read with keys %v, want engine-a and engine-b", k)
	}
	if n := r.logs.count("WARN status: foreign load hourly mismatch"); n != 0 {
		t.Fatalf("%d hourly mismatch WARNs, want 0", n)
	}
	r.round("12:00:02", one, true, 1150)
	if got = r.round("12:00:10", one, true, 1150); kindHourly(got) != "11:00 engine=50 ctx=50 suspected=false" {
		t.Fatalf("hour 11: %s", kindHourly(got))
	}
	if k := keys(); slices.Contains(k, "engine-b") {
		t.Fatalf("hour 11 read with keys %v: engine-b left before the hour began", k)
	}
	// A row joining the origin keeps the history.
	r.round("12:30:00", two, true, 1160)
	r.round("13:00:02", two, true, 1250)
	if got = r.round("13:00:10", two, true, 1250); kindHourly(got) != "12:00 engine=100 ctx=100 suspected=false" {
		t.Fatalf("hour 12 after a row joined: %s", kindHourly(got))
	}
}

// A suspicion the old kind held is cleared in the log when the kind
// changes, so every WARN of it has its pair.
func TestForeignLoadKindChangeClearsASuspicion(t *testing.T) {
	r := newKindRig(t)
	sg := []backends.Backend{r.row("engine-chat", "sglang")}
	q4 := []backends.Backend{r.row("engine-chat", "q4_batch")}
	r.rollup["engine-chat"] = 5
	r.round("10:00:03", sg, false, 100)
	r.round("11:00:02", sg, false, 200)
	if got := r.round("11:00:10", sg, false, 200); !got.SuspectedHourly {
		t.Fatalf("precondition: hour 10 (100 against 5) is suspected: %s", kindHourly(got))
	}
	if got := r.round("11:10:00", q4, true, 10000); got.SuspectedHourly || got.Hourly != nil {
		t.Fatalf("the new kind inherited the old verdict: %s", kindHourly(got))
	}
	if n := r.logs.count("WARN status: foreign load hourly mismatch cleared"); n != 1 {
		t.Fatalf("cleared WARNs after the kind change = %d, want 1", n)
	}
}

// A row that leaves the origin after the boundary round, while the hour
// waits for its read (grace), keeps the pending hour: the read takes the
// keys the hour had, the row's among them (#732 point 8).
func TestForeignLoadRowLeavingWhileTheHourIsPending(t *testing.T) {
	r := newKindRig(t)
	two := []backends.Backend{r.row("engine-a", "q4_batch"), r.row("engine-b", "q4_batch")}
	one := two[:1]
	r.rollup["engine-a"], r.rollup["engine-b"] = 50, 50

	r.round("10:00:03", two, true, 1000)
	r.round("11:00:02", two, true, 1100) // hour 10 pending: 100 engine requests
	r.round("11:00:04", one, true, 1100) // engine-b leaves inside the grace
	got := r.round("11:00:10", one, true, 1100)
	if kindHourly(got) != "10:00 engine=100 ctx=100 suspected=false" || r.readHours() != "10:00" {
		t.Fatalf("pending hour 10 after a row left: %s, reads %q — want it read over engine-a and engine-b",
			kindHourly(got), r.readHours())
	}
}

// A row renamed within the hour (#732 point 8): the calls before the rename
// are in the rollup under the old name, those after under the new one. The
// hour is read with both and compared; the next hour with the new name only.
func TestForeignLoadRowRenamedWithinTheHour(t *testing.T) {
	r := newKindRig(t)
	before := []backends.Backend{r.row("engine-old", "q4_batch")}
	after := []backends.Backend{r.row("engine-new", "q4_batch")}
	after[0].ID = before[0].ID // the same row, renamed
	r.rollup["engine-old"], r.rollup["engine-new"] = 60, 40
	keys := r.recordKeys()

	r.round("10:00:03", before, true, 1000)
	r.round("10:20:00", before, true, 1060)
	r.round("10:20:05", after, true, 1060) // the rename
	r.round("11:00:02", after, true, 1100)
	if got := r.round("11:00:10", after, true, 1100); kindHourly(got) != "10:00 engine=100 ctx=100 suspected=false" {
		t.Fatalf("hour 10 across the rename: %s, reads %q — want 10:00 engine=100 ctx=100", kindHourly(got), r.readHours())
	}
	r.round("12:00:02", after, true, 1140)
	if got := r.round("12:00:10", after, true, 1140); kindHourly(got) != "11:00 engine=40 ctx=40 suspected=false" {
		t.Fatalf("hour 11 under the new name: %s", kindHourly(got))
	}
	if k := keys(); slices.Contains(k, "engine-old") {
		t.Fatalf("hour 11 read with keys %v: the old name is gone before the hour began", k)
	}
}

// recordKeys wraps the rig's rollup read: the returned func gives the keys
// of the last read.
func (r *kindRig) recordKeys() func() []string {
	var last []string
	inner := r.d.hourlySum
	r.d.hourlySum = func(ctx context.Context, hour time.Time, keys []string) (int64, error) {
		r.mu.Lock()
		last = append([]string(nil), keys...)
		r.mu.Unlock()
		return inner(ctx, hour, keys)
	}
	return func() []string {
		r.mu.Lock()
		defer r.mu.Unlock()
		return last
	}
}

// The round check (a) has its suspicion cleared in the log by a kind change
// too, and the change itself is logged once: it also ends a probe failure of
// the old kind, which the fresh state does not carry.
func TestForeignLoadKindChangeClearsARoundSuspicion(t *testing.T) {
	r := newKindRig(t)
	disp := dispatch.New(slog.New(slog.DiscardHandler), dispatch.DefaultSettings())
	t.Cleanup(disp.Close)
	origin, err := dispatch.NormalizeOrigin(r.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	disp.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{origin: {Slots: 6, InternalReserved: 1}}})
	r.d.dispatch = disp
	sg := []backends.Backend{r.row("engine-chat", "sglang")}
	q4 := []backends.Backend{r.row("engine-chat", "q4_batch")}

	r.eng.mu.Lock()
	r.eng.running = 1 // one request ctx holds no lease for
	r.eng.mu.Unlock()
	r.round("10:10:00", sg, false, 100)
	if got := r.round("10:10:05", sg, false, 100); !got.Suspected {
		t.Fatalf("precondition: one foreign request for two rounds is suspected (delta %s)", deref64(got.Delta))
	}
	if got := r.round("10:10:10", q4, true, 1000); got.Suspected || got.Since != nil {
		t.Fatalf("the new kind inherited the round verdict: suspected %v since %v", got.Suspected, got.Since)
	}
	if n := r.logs.count("WARN status: foreign load cleared"); n != 1 {
		t.Fatalf("cleared WARNs after the kind change = %d, want 1", n)
	}
	if n := r.logs.count("INFO status: foreign load probe kind changed"); n != 1 {
		t.Fatalf("kind change INFO lines = %d, want 1", n)
	}
	r.round("10:10:15", q4, true, 1000)
	if n := r.logs.count("INFO status: foreign load probe kind changed"); n != 1 {
		t.Fatalf("kind change INFO lines after a sync of the same kind = %d, want still 1", n)
	}
}
