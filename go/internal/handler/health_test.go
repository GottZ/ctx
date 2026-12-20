// F1-W7 health-shape invariant: GET /health is unauthenticated and proxied
// to the public internet. Its body must NEVER contain a host string or model
// name from the config — only role names mapped to ok|error. The tests pin
// the invariant against BOTH ping outcomes (the error path is the dangerous
// one: a careless refactor rendering ping errors into the body would embed
// `dial tcp <host>` topology), plus the W7 property itself: the ping targets
// come from the CURRENT snapshot, not a boot copy.
//
// Fixture hygiene: ping targets are loopback httptest servers / closed
// loopback ports (deterministic reachability — RFC-2606 .example hosts would
// make the error path depend on the resolver: NXDOMAIN is fast, a DNS
// blackhole eats the full 5s budget). Loopback URLs carry no real topology;
// every other config string stays synthetic.
package handler

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/provenance"
)

// swapStore is a minimal ConfigStore whose generation can be swapped without
// config.Store's Validate gate (the synthetic test configs are deliberately
// sparse and would not pass V-class validation).
type swapStore struct {
	p atomic.Pointer[config.Config]
}

func (s *swapStore) Snapshot() *config.Config                                 { return s.p.Load() }
func (s *swapStore) SnapshotForRequest(context.Context) *config.Config        { return s.p.Load() }
func (s *swapStore) SnapshotForTenant(context.Context, string) *config.Config { return s.p.Load() }
func (s *swapStore) SnapshotForTenantResolved(context.Context, string) (*config.Config, bool) {
	return s.p.Load(), false // no overlay: the base answers every scope
}

// healthTestConfig is the config side of the fixture. It has one field left:
// the dream master switch, which decides whether the dream role is aggregated
// at all.
//
// It used to carry a host, a model and an api_key per ping role, and the leak
// scan took its needles from there. Every one of those fields left with its
// registry tuple — dream in β6, embed in β7, chat in β8 — and none of them was
// ever read by health.go: the handler resolves each role out of the POOL
// (roleReachable over the snapshot). The needles followed the data (A04-W9,
// design/04 §4.6 D): they come from the seeded pool rows now, which is the
// surface that actually serves, so the invariant is pinned on the live data
// flow instead of on a config echo nothing consumed.
func healthTestConfig() *config.Config {
	return &config.Config{
		Dream: config.DreamConfig{Enabled: true},
	}
}

// healthTestPool builds the F3 pool snapshot the health aggregation reads: one
// backend per ping role, each carrying a distinctive name, host, model and
// api_key. Those four strings per row ARE the leak-scan needle set — see
// healthNeedles.
func healthTestPool(embedHost, chatHost, dreamHost string) *backends.Pool {
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{
		{ID: "e", Name: "needle-backend-embed", Host: embedHost, Enabled: true,
			Model: "needle-embed-model-g14", APIKey: "sk-needle-embed-0123456789abcdef",
			Trust: backends.TrustFull, Roles: []string{backends.RoleEmbed}},
		{ID: "c", Name: "needle-backend-chat", Host: chatHost, Enabled: true,
			Model: "needle-chat-model-g14", APIKey: "sk-needle-chat-0123456789abcdefg",
			Trust: backends.TrustFull, Roles: []string{backends.RoleSynthesis}},
		{ID: "d", Name: "needle-backend-dream", Host: dreamHost, Enabled: true,
			Model: "needle-dream-model-g14", APIKey: "sk-needle-dream-0123456789abcdef",
			Trust: backends.TrustFull, Roles: []string{backends.RoleDream}},
	})
	return bp
}

// healthNeedles derives, from the pool snapshot the handler is about to read,
// every backend string that must stay out of the public /health body: the row
// NAME, the full host URL, its bare host:port form, the model name and the api
// key. Deriving instead of transcribing is the point — a row gaining another
// name-carrying field, or a fixture host changing, extends the scan by itself,
// where a hand-written list would silently keep asserting the old strings.
//
// The bare host:port form matters on its own: the ping error path renders
// `dial tcp <host:port>`, so a body that leaked an error string would carry the
// topology WITHOUT the scheme and slip past a full-URL-only scan.
//
// Empty fields are skipped: a needle of "" matches every body and would turn
// the scan into a tautology.
func healthNeedles(bp *backends.Pool) []string {
	var out []string
	for _, b := range bp.Snapshot() {
		for _, n := range []string{
			b.Name,
			b.Host,
			strings.TrimPrefix(b.Host, "http://"),
			b.Model,
			b.APIKey,
		} {
			if n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// closedPortHost reserves a loopback port and closes it again: connecting
// fails with an immediate refusal — the deterministic ping-error fixture.
func closedPortHost(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return "http://" + addr
}

// assertHealthBody enforces the full shape contract on a raw body: exactly
// the two fields {status, services}, status from the fixed vocabulary,
// service keys from the fixed role set, service values only ok|error — and
// no config-derived needle anywhere in the raw bytes. Because every field is
// vocabulary-checked AND the raw body is needle-scanned, the invariant holds
// for each response field, present and future.
func assertHealthBody(t *testing.T, body []byte, needles []string) {
	t.Helper()

	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	var resp struct {
		Status            string            `json:"status"`
		Services          map[string]string `json:"services"`
		BlocktypeRegistry string            `json:"blocktype_registry"`
		SchemaContract    string            `json:"schema_contract"`
		SensitivityFloor  string            `json:"sensitivity_floor"`
		Version           string            `json:"version"`
	}
	if err := dec.Decode(&resp); err != nil {
		t.Fatalf("health body has unknown fields or bad shape: %v\nbody: %s", err, body)
	}

	switch resp.Status {
	case "ok", "degraded", "unhealthy":
	default:
		t.Errorf("status %q outside the fixed vocabulary", resp.Status)
	}
	// WF T3: the blocktype_registry field carries process-internal
	// degradation state, name-free by construction ("ok"|"builtin-fallback").
	switch resp.BlocktypeRegistry {
	case "ok", "builtin-fallback":
	default:
		t.Errorf("blocktype_registry %q outside the fixed vocabulary", resp.BlocktypeRegistry)
	}
	// Evokoa design/03 §4.6/E-03-4 (D03): public schema_contract collapses
	// drift|unchecked into ONE value "attention" (Timing-Orakel-Argument) —
	// ok|attention|off is the full public vocabulary, name-free, never an
	// object name or hash.
	switch resp.SchemaContract {
	case "ok", "attention", "off":
	default:
		t.Errorf("schema_contract %q outside the fixed vocabulary", resp.SchemaContract)
	}
	// Issue #750: sensitivity_floor is name-free, ok|unreadable.
	switch resp.SensitivityFloor {
	case "ok", "unreadable":
	default:
		t.Errorf("sensitivity_floor %q outside the fixed vocabulary", resp.SensitivityFloor)
	}
	// FOLGE-X (LOOP Queue 72): version names the build — a release tag, a
	// module version, a VCS revision or "dev" (provenance.BuildVersion),
	// never empty and never free text a config string could reach.
	if !healthVersionForm.MatchString(resp.Version) {
		t.Errorf("FOLGE-X gate (health version): version %q is empty or outside the build-version form", resp.Version)
	}
	roles := map[string]bool{"database": true, "embed": true, "chat": true, "dream": true}
	for k, v := range resp.Services {
		if !roles[k] {
			t.Errorf("service key %q outside the fixed role set", k)
		}
		if v != "ok" && v != "error" {
			t.Errorf("service %s value %q is not ok|error", k, v)
		}
	}

	raw := string(body)
	for _, n := range needles {
		if strings.Contains(raw, n) {
			t.Errorf("health body leaks config string %q:\n%s", n, raw)
		}
	}
}

// healthVersionForm is the vocabulary of /health version: a semantic version
// with an optional v, pre-release and build part (a release tag, a Go
// pseudo-version), git-<commit> (the stamp CI gives the ghcr image of a root
// commit, .github/workflows/ci.yml), a VCS revision with an optional -dirty,
// or "dev".
var healthVersionForm = regexp.MustCompile(`^(v?[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?|git-[0-9a-f]{7,64}|[0-9a-f]{7,64}(-dirty)?|dev)$`)

// TestHealthVersionFormAcceptsEveryStamp pins healthVersionForm against the
// values the builds actually stamp (#187 point 2): the gate is the /health
// version vocabulary, so a stamp a shipped artefact carries must pass it —
// CI's ghcr image of a root commit says git-<commit> (ci.yml, docker job), and
// a test binary built with that -ldflags stamp failed every health shape test.
func TestHealthVersionFormAcceptsEveryStamp(t *testing.T) {
	sha1 := strings.Repeat("0123456789abcdef", 3)[:40]
	sha256 := strings.Repeat("0123456789abcdef", 4)
	for _, v := range []string{
		"v5.36.0",                            // release tag (CTX_VERSION on a tag build)
		"git-" + sha1,                        // CI image of a root commit
		"git-" + sha256,                      // the same in a SHA-256 repository
		"v0.0.0-20261113120000-abcdef123456", // Go pseudo-version (module version of a go install)
		sha1,                                 // VCS revision of a plain go build
		sha1 + "-dirty",                      // ... of a modified tree
		"dev",                                // unstamped
	} {
		if !healthVersionForm.MatchString(v) {
			t.Errorf("healthVersionForm rejects the stamped version %q", v)
		}
	}
	for _, v := range []string{"", "git-", "git-0123", "git-" + strings.ToUpper(sha1), "git-" + sha1 + "-dirty", "release", "dev-dirty"} {
		if healthVersionForm.MatchString(v) {
			t.Errorf("healthVersionForm accepts %q, which no build stamps", v)
		}
	}
}

// TestHealthCarriesBuildVersion is the FOLGE-X pin: GET /health names the
// build it runs — the same value as provenance.BuildVersion (the release
// stamp the Docker build-arg CTX_VERSION sets, the source the boot line
// "starting HTTP server" logs) — on a healthy and on an unhealthy answer.
func TestHealthCarriesBuildVersion(t *testing.T) {
	st := &swapStore{}
	st.p.Store(healthTestConfig())
	rec := httptest.NewRecorder()
	NewHealthHandler(brokenPool(t), st, healthTestPool(closedPortHost(t), closedPortHost(t), closedPortHost(t)), nil).
		Health(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	var resp struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v — %s", err, rec.Body.Bytes())
	}
	if resp.Version == "" || resp.Version != provenance.BuildVersion() {
		t.Errorf("FOLGE-X gate (health version): /health version %q, want the build version %q (never empty) — body %s",
			resp.Version, provenance.BuildVersion(), rec.Body.Bytes())
	}
}

// TestHealthStatusCarriesBuildVersion (Fremd-Review F3): the version is set
// in the shared HealthStatus, not only in the public handler — the health
// block of /api/status (StatusCollector.buildCheap) and the SSE frame carry
// the same value, one shape for both (G33).
func TestHealthStatusCarriesBuildVersion(t *testing.T) {
	if got := HealthStatus(context.Background(), brokenPool(t), nil, false, "ok").Version; got == "" || got != provenance.BuildVersion() {
		t.Errorf("FOLGE-X gate (shared shape): HealthStatus(...).Version = %q, want %q — the status health block would lack what /health shows", got, provenance.BuildVersion())
	}
}

// TestHealthShapeInvariant pins the public-surface property: whatever the
// ping outcome, the body stays free of every host/model/key string from the
// config snapshot. The DB ping runs against a fast-failing pool (no DB in
// unit tests), so overall status is "unhealthy"/503 in both cases — the
// per-role results still split the backend ping success and error paths.
func TestHealthShapeInvariant(t *testing.T) {
	pool := brokenPool(t)

	t.Run("backends up", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(backend.Close)

		st := &swapStore{}
		st.p.Store(healthTestConfig())

		bp := healthTestPool(backend.URL, backend.URL, backend.URL)
		rec := httptest.NewRecorder()
		NewHealthHandler(pool, st, bp, nil).Health(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503 (DB down in unit test)", rec.Code)
		}
		assertHealthBody(t, rec.Body.Bytes(), healthNeedles(bp))

		var resp struct {
			Services map[string]string `json:"services"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		for _, role := range []string{"embed", "chat", "dream"} {
			if resp.Services[role] != "ok" {
				t.Errorf("service %s = %q, want ok", role, resp.Services[role])
			}
		}
	})

	t.Run("backends down", func(t *testing.T) {
		down := closedPortHost(t)
		st := &swapStore{}
		st.p.Store(healthTestConfig())

		bp := healthTestPool(down, down, down)
		rec := httptest.NewRecorder()
		NewHealthHandler(pool, st, bp, nil).Health(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", rec.Code)
		}
		assertHealthBody(t, rec.Body.Bytes(), healthNeedles(bp))

		var resp struct {
			Status   string            `json:"status"`
			Services map[string]string `json:"services"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.Status != "unhealthy" {
			t.Errorf("status = %q, want unhealthy", resp.Status)
		}
		for _, role := range []string{"database", "embed", "chat", "dream"} {
			if resp.Services[role] != "error" {
				t.Errorf("service %s = %q, want error", role, resp.Services[role])
			}
		}
	})
}

// TestHealthBodyOmitsPoolAdvisory is the A02-W4 NEEDLE (design/02 §4.1c, §7 W4):
// the empty-pool state gets a NAME on the admin surface (`backend_pool: empty`,
// TestStatusAdvisoryEmptyPool) and MUST NOT get one on the public /health body.
//
// Why this is its own test and not a line in the shape invariant: /health is
// unauthenticated, uncached and public (pingHost's doctrine, health.go), and
// after the β-Schnitt a fresh install stands with an empty pool for as long as
// nobody seeds it. A body that names that state hands an anonymous caller a
// "freshly provisioned, not yet configured" fingerprint in exactly the window
// of weakest supervision. The public body keeps its generic `unhealthy`.
//
// Mutation probe for this test: return the advisory subject or state as part
// of the /health body (a field, or folded into an existing value) and this
// goes red — twice over, since assertHealthBody's DisallowUnknownFields
// catches the field and the needle scan catches the string.
func TestHealthBodyOmitsPoolAdvisory(t *testing.T) {
	pool := brokenPool(t)

	// The state under test: a pool with NO rows at all — the fresh-install
	// state the advisory names. roleReachable sees zero candidates for every
	// role, so the aggregate is unhealthy/503, exactly as design/02 §5.1 says.
	st := &swapStore{}
	st.p.Store(healthTestConfig())
	empty := backends.NewPool(nil, nil)
	empty.SeedSnapshotForTest(nil)

	rec := httptest.NewRecorder()
	NewHealthHandler(pool, st, empty, nil).Health(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 — an empty pool is unhealthy by design (design/02 §5.1)", rec.Code)
	}

	// The advisory vocabulary is the needle set: neither the subject nor the
	// composed `backend_pool: empty` form may appear anywhere in the raw body.
	// The bare state word is deliberately NOT a needle — "empty" is too common
	// a token to assert on, and the subject is what makes the signal readable.
	needles := []string{
		backends.AdvisorySubjectPool,
		backends.AdvisorySubjectPool + ": " + backends.AdvisoryStateEmpty,
	}
	assertHealthBody(t, rec.Body.Bytes(), needles)

	// And the generic label still stands: the state IS reported publicly, just
	// without a name — removing the advisory must not have made /health silent.
	var resp struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal health body: %v", err)
	}
	if resp.Status != "unhealthy" {
		t.Errorf("status = %q, want the generic unhealthy label", resp.Status)
	}
}

// TestHealthPingsSnapshotTargets pins the per-request snapshot property in
// its F3-P2 form: the ping targets come from the POOL snapshot taken per
// request. After a pool reload (here: a seeded swap — exactly what Reload
// publishes), the next health check probes the new backends; a boot copy
// would keep hitting generation A and fail this test.
func TestHealthPingsSnapshotTargets(t *testing.T) {
	pool := brokenPool(t)

	var hitsA, hitsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsA.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsB.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srvB.Close)

	st := &swapStore{}
	st.p.Store(healthTestConfig())
	bp := healthTestPool(srvA.URL, srvA.URL, srvA.URL)
	h := NewHealthHandler(pool, st, bp, nil)

	// embed, chat and dream share one base URL per generation, and a shared
	// base URL is one probe per call (#265): one request per generation. A
	// role reading a boot copy would still request generation A after the
	// swap, which the last check catches.
	h.Health(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", nil))
	if got := hitsA.Load(); got != 1 {
		t.Errorf("generation A: %d pings, want 1 (embed+chat+dream share it)", got)
	}
	if got := hitsB.Load(); got != 0 {
		t.Errorf("generation B pinged before the swap: %d", got)
	}

	bp.SeedSnapshotForTest(healthTestPool(srvB.URL, srvB.URL, srvB.URL).Snapshot())

	h.Health(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", nil))
	if got := hitsB.Load(); got != 1 {
		t.Errorf("generation B: %d pings after swap, want 1", got)
	}
	if got := hitsA.Load(); got != 1 {
		t.Errorf("generation A pinged after the swap: %d (boot copy?)", got-1)
	}
}
