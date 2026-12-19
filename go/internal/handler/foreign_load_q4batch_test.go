package handler

// The q4_batch probe kind (#721 point 1): an engine whose /metrics carries
// vLLM-style token counters and the q4_batch request family without an
// endpoint label. The bodies under testdata/ are captured verbatim from a
// running engine (2026-12-18): idle, and while ctx had one request on it.
// The chain gate runs a marked backend row through the target derivation,
// a real dispatcher holding ctx's leases and the detector round, to the
// verdict in the status row.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

func readQ4BatchFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/foreign_load_q4_batch_" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestParseForeignLoadMetricsQ4Batch pins the q4_batch profile against the
// captured bodies: running is the slot gauge, active adds the queue gauge,
// responses the completion counter — none of them carries an endpoint label,
// and the vllm: token counters around them are not requests.
func TestParseForeignLoadMetricsQ4Batch(t *testing.T) {
	prof, ok := foreignLoadProfiles["q4_batch"]
	if !ok {
		t.Fatal("no foreign load profile for the probe kind q4_batch")
	}
	for _, tc := range []struct {
		fixture                    string
		running, active, responses int64
	}{
		{"idle", 0, 0, 1018},
		{"busy", 1, 1, 1051},
	} {
		r, err := parseForeignLoadMetrics(readQ4BatchFixture(t, tc.fixture), prof)
		if err != nil {
			t.Fatalf("%s body: %v", tc.fixture, err)
		}
		if r.running != tc.running || r.active != tc.active || !r.hasActive || r.responses != tc.responses {
			t.Fatalf("%s body: running=%d active=%d/%v responses=%d, want %d %d/true %d",
				tc.fixture, r.running, r.active, r.hasActive, r.responses, tc.running, tc.active, tc.responses)
		}
	}
	// Queued requests count in active, not in running; a body without the
	// queue gauge reads active as absent, never as a sum without the queue.
	queued := []byte("q4_batch:active_requests{model_name=\"m\"} 8.0\nq4_batch:waiting_requests{model_name=\"m\"} 3.0\n" +
		"q4_batch:completed_requests_total{model_name=\"m\"} 7.0\n")
	if r, err := parseForeignLoadMetrics(queued, prof); err != nil || r.running != 8 || r.active != 11 || !r.hasActive || r.responses != 7 {
		t.Fatalf("queued body: %+v %v, want running 8, active 11, responses 7", r, err)
	}
	noQueue := []byte("q4_batch:active_requests 2\nq4_batch:completed_requests_total 7\n")
	if r, err := parseForeignLoadMetrics(noQueue, prof); err != nil || r.running != 2 || r.hasActive {
		t.Fatalf("body without the queue gauge: %+v %v, want running 2 and active absent", r, err)
	}
	if _, err := parseForeignLoadMetrics([]byte("vllm:prompt_tokens_total{model_name=\"m\"} 5.0\n"), prof); err == nil ||
		err.Error() != "metric family absent: q4_batch:active_requests, q4_batch:completed_requests_total" {
		t.Fatalf("token counters only: err %v, want both request families named absent", err)
	}
}

// TestForeignLoadProbeKindsHaveProfiles: the kinds the validation accepts —
// the list its refusal names — are exactly the kinds with a profile, so no
// accepted kind probes into "unknown probe kind" and no profile hides behind
// a refused kind.
func TestForeignLoadProbeKindsHaveProfiles(t *testing.T) {
	b := backends.Backend{Name: "r", Host: "http://engine.example:30000", Scope: backends.GlobalScope,
		Metadata: map[string]any{"foreign_load_probe": "no-such-kind"}}
	var accepted []string
	_, errs := backends.ValidateBackend(&b)
	for _, e := range errs {
		if e.Field == "metadata.foreign_load_probe" {
			list, ok := strings.CutPrefix(e.Message, "must be one of: ")
			if !ok {
				t.Fatalf("refusal %q names no kinds", e.Message)
			}
			accepted = strings.Split(list, ", ")
		}
	}
	var profiled []string
	for k := range foreignLoadProfiles {
		profiled = append(profiled, k)
	}
	slices.Sort(profiled)
	if !slices.Equal(accepted, profiled) {
		t.Fatalf("accepted probe kinds %v, profiles %v: want the same set", accepted, profiled)
	}
}

// q4Engine serves the captured busy body with the two gauges set per round.
type q4Engine struct {
	mu              sync.Mutex
	body            []byte
	active, waiting int
}

var (
	q4ActiveLine  = regexp.MustCompile(`(?m)^(q4_batch:active_requests\{[^}]*\}) [0-9.]+$`)
	q4WaitingLine = regexp.MustCompile(`(?m)^(q4_batch:waiting_requests\{[^}]*\}) [0-9.]+$`)
)

func (e *q4Engine) set(active, waiting int) {
	e.mu.Lock()
	e.active, e.waiting = active, waiting
	e.mu.Unlock()
}

func (e *q4Engine) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	e.mu.Lock()
	body := q4ActiveLine.ReplaceAll(e.body, []byte(fmt.Sprintf("${1} %d.0", e.active)))
	body = q4WaitingLine.ReplaceAll(body, []byte(fmt.Sprintf("${1} %d.0", e.waiting)))
	e.mu.Unlock()
	_, _ = w.Write(body)
}

// TestForeignLoadQ4BatchChain is the whole chain for a row marked q4_batch:
// the row's metadata makes it a target, the probe reads the captured body,
// the round pairs it with ctx's held leases on the origin, and the status row
// carries the verdict. ctx holds one lease. Its own request in a batch slot
// is clean; a foreign request queued behind it, or running beside it, is
// suspected after the hysteresis — the queued one only because active adds
// the waiting gauge (in a saturated engine the slot gauge stays at the
// engine's limit, and only the queue still shows the foreign request).
func TestForeignLoadQ4BatchChain(t *testing.T) {
	installRequestPrincipalHook(t)
	eng := &q4Engine{body: readQ4BatchFixture(t, "busy")}
	srv := httptest.NewServer(http.HandlerFunc(eng.serve))
	t.Cleanup(srv.Close)
	row := backends.Backend{ID: "engine-row", Name: "engine-chat", Host: srv.URL, Scope: backends.GlobalScope, Enabled: true,
		Roles: []string{backends.RoleChat}, Metadata: map[string]any{"foreign_load_probe": "q4_batch"}}
	if _, errs := backends.ValidateBackend(&row); len(errs) > 0 {
		for _, e := range errs {
			if e.Field == "metadata.foreign_load_probe" {
				t.Fatalf("a _global row marked q4_batch is refused: %+v", e)
			}
		}
	}
	targets := foreignLoadTargets([]backends.Backend{row}, nil)
	if len(targets) != 1 || targets[0].kind != "q4_batch" {
		t.Fatalf("targets of a row marked q4_batch = %+v, want one target of kind q4_batch", targets)
	}
	disp := dispatch.New(slog.New(slog.DiscardHandler), dispatch.DefaultSettings())
	t.Cleanup(disp.Close)
	disp.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{targets[0].origin: {Slots: 6, InternalReserved: 1}}})
	lease, _, err := disp.Acquire(withConsumerAuth(context.Background(), testConsumerAuth()),
		dispatch.Request{Target: dispatch.Target{Origin: srv.URL}, Class: dispatch.ClassExternal, Role: backends.RoleChat, Weight: 1})
	if err != nil {
		t.Fatalf("ctx's lease: %v", err)
	}
	t.Cleanup(lease.Release)

	for _, tc := range []struct {
		name            string
		active, waiting int
		suspected       bool
		delta           int64
	}{
		{"ctx's own request in a slot", 1, 0, false, 0},
		{"a foreign request queued behind ctx's", 1, 1, true, 1},
		{"a foreign request in a second slot", 2, 0, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			det := newForeignLoadDetector(nil, disp)
			det.logger = slog.New(slog.DiscardHandler)
			det.mu.Lock()
			det.syncLocked(targets)
			det.mu.Unlock()
			eng.set(tc.active, tc.waiting)
			set := foreignLoadSettings{timeout: 2 * time.Second, hysteresis: 2}
			for range 3 {
				det.round(context.Background(), targets, set)
			}
			rows := det.section()
			if rows == nil || len(*rows) != 1 {
				t.Fatalf("status section = %v, want one row", rows)
			}
			got := (*rows)[0]
			if got.ProbeError != nil {
				t.Fatalf("probe error %q", *got.ProbeError)
			}
			if got.Probe != "q4_batch" || got.Suspected != tc.suspected || got.Delta == nil || *got.Delta != tc.delta {
				t.Fatalf("probe %q, slot %d, queue %d, held 1: suspected=%v delta=%s, want q4_batch, %v / %d",
					got.Probe, tc.active, tc.waiting, got.Suspected, deref64(got.Delta), tc.suspected, tc.delta)
			}
			if got.Running == nil || *got.Running != int64(tc.active) || got.Active == nil || *got.Active != int64(tc.active+tc.waiting) {
				t.Fatalf("running %s active %s, want %d / %d", deref64(got.Running), deref64(got.Active), tc.active, tc.active+tc.waiting)
			}
		})
	}
}

// TestForeignLoadTargetsConflictingKinds: two rows on one origin that name
// different probe kinds (one engine, one vocabulary) are probed as one
// target that reports the conflict, never read with the first kind alone.
func TestForeignLoadTargetsConflictingKinds(t *testing.T) {
	row := func(id, kind string) backends.Backend {
		return backends.Backend{ID: id, Name: id, Host: "http://engine:30000", Scope: backends.GlobalScope, Enabled: true,
			Metadata: map[string]any{"foreign_load_probe": kind}}
	}
	same := foreignLoadTargets([]backends.Backend{row("a", "q4_batch"), row("b", "q4_batch")}, nil)
	if len(same) != 1 || same[0].conflict {
		t.Fatalf("two rows of one kind: %+v, want one target without a conflict", same)
	}
	got := foreignLoadTargets([]backends.Backend{row("a", "sglang"), row("b", "q4_batch")}, nil)
	if len(got) != 1 || !got[0].conflict {
		t.Fatalf("two kinds on one origin: %+v, want one target marked as a conflict", got)
	}
	if p := fetchForeignLoad(context.Background(), got[0], time.Second); p.errText != "probe kinds differ on this origin" {
		t.Fatalf("probe of a conflicting target = %q, want the conflict named and no request", p.errText)
	}
	// Both rows keyed by a reference that does not resolve: the target is a
	// conflict and its Bearer is unresolved. The conflict is named first —
	// fixing the key alone would leave a probe that cannot read the body.
	keyed := func(id, kind string) backends.Backend {
		b := row(id, kind)
		b.APIKeyRef = "secret:engine"
		return b
	}
	both := foreignLoadTargets([]backends.Backend{keyed("a", "sglang"), keyed("b", "q4_batch")}, nil)
	if len(both) != 1 || !both[0].conflict || !both[0].unresolvedRef {
		t.Fatalf("two kinds, unresolved key: %+v, want one target with both marks", both)
	}
	if p := fetchForeignLoad(context.Background(), both[0], time.Second); p.errText != "probe kinds differ on this origin" {
		t.Fatalf("probe of a conflicting target with an unresolved key = %q, want the conflict named first", p.errText)
	}
}
