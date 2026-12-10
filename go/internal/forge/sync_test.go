package forge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// newGateManager builds a store-free manager for the gate probes that return
// BEFORE any store call (running / suspended / policy). newForge is a spy so the
// tests can assert "0 wire calls" when a gate refuses.
func newGateManager(ts TenantStatusFn, ip IssuePolicyFn, wireCalls *int) *SyncManager {
	return &SyncManager{
		runs:         map[string]*SyncStatus{},
		clock:        time.Now,
		tenantStatus: ts,
		issuePolicy:  ip,
		newForge: func(string) Forge {
			*wireCalls++
			return nil
		},
	}
}

var okTenant = func(context.Context, string) (string, bool, error) { return "active", true, nil }
var okPolicy = func(context.Context, string) (bool, string) { return true, "" }

// TestStartSync_DoubleStart409 is the S7 single-flight gate: a second start of the
// SAME running project ⇒ ErrSyncRunning (409). RED without run-state: both starts
// would launch. 0 wire calls (returns before the client factory).
func TestStartSync_DoubleStart409(t *testing.T) {
	wire := 0
	m := newGateManager(okTenant, okPolicy, &wire)
	m.runs["p1"] = &SyncStatus{ProjectID: "p1", Running: true} // a run is in flight
	_, err := m.StartSync(context.Background(), store.ProjectRow{ID: "p1", Scope: "t:main"}, false)
	if !errors.Is(err, ErrSyncRunning) {
		t.Fatalf("want ErrSyncRunning, got %v", err)
	}
	if wire != 0 {
		t.Fatalf("double-start made %d wire calls, want 0", wire)
	}
}

// TestStartSync_TenantSuspended: a suspended owning tenant ⇒ skip (ErrTenantSuspended),
// never proceed. 0 wire calls.
func TestStartSync_TenantSuspended(t *testing.T) {
	wire := 0
	ts := func(context.Context, string) (string, bool, error) { return "suspended", true, nil }
	m := newGateManager(ts, okPolicy, &wire)
	_, err := m.StartSync(context.Background(), store.ProjectRow{ID: "p1", Scope: "t:main"}, false)
	if !errors.Is(err, ErrTenantSuspended) {
		t.Fatalf("want ErrTenantSuspended, got %v", err)
	}
	if wire != 0 {
		t.Fatalf("suspended gate made %d wire calls, want 0", wire)
	}
}

// TestStartSync_IssuePolicyRefused is the §6.4 digest-flood gate: no resolvable
// issue policy ⇒ ErrIssuePolicy with a clear reason. RED without the gate: the run
// would proceed and (post-I-G) flood the topic map. 0 wire calls.
func TestStartSync_IssuePolicyRefused(t *testing.T) {
	wire := 0
	ip := func(context.Context, string) (bool, string) { return false, "issue type not registered" }
	m := newGateManager(okTenant, ip, &wire)
	_, err := m.StartSync(context.Background(), store.ProjectRow{ID: "p1", Scope: "t:main"}, false)
	if !errors.Is(err, ErrIssuePolicy) {
		t.Fatalf("want ErrIssuePolicy, got %v", err)
	}
	if !strings.Contains(err.Error(), "issue type not registered") {
		t.Fatalf("policy refusal should carry the reason, got %v", err)
	}
	if wire != 0 {
		t.Fatalf("policy gate made %d wire calls, want 0", wire)
	}
}

// TestExpBackoff verifies the exponential offline-first schedule capped at 1h.
func TestExpBackoff(t *testing.T) {
	cases := []struct {
		n    int
		want time.Duration
	}{
		{0, time.Minute}, {1, 2 * time.Minute}, {2, 4 * time.Minute},
		{5, 32 * time.Minute}, {6, time.Hour}, {10, time.Hour}, {100, time.Hour},
	}
	for _, c := range cases {
		if got := expBackoff(c.n); got != c.want {
			t.Errorf("expBackoff(%d) = %s, want %s", c.n, got, c.want)
		}
	}
}

// TestSanitizeErr_NoLeak is the leak-scan unit line (§5.4): a wire error carrying
// a URL/token in its message is reduced to a fixed class string — the token/URL
// never reaches last_error / the response.
func TestSanitizeErr_NoLeak(t *testing.T) {
	leaky := errors.New("Get https://api.github.com/repos/o/r/issues: Bearer ghp_supersecret failed")
	if got := sanitizeErr(leaky); strings.Contains(got, "ghp_supersecret") || strings.Contains(got, "api.github.com") {
		t.Fatalf("sanitizeErr leaked material: %q", got)
	}
	if got := sanitizeErr(&RateLimitError{RetryAfter: time.Minute}); got != "rate limited" {
		t.Fatalf("rate-limit sanitize = %q", got)
	}
}

// TestRepoRefFromForge validates the forge-config parse + the github-only guard.
func TestRepoRefFromForge(t *testing.T) {
	if _, err := repoRefFromForge([]byte(`{"kind":"gitlab","owner":"o","repo":"r"}`)); !errors.Is(err, ErrForgeKind) {
		t.Fatalf("gitlab should be ErrForgeKind, got %v", err)
	}
	if _, err := repoRefFromForge([]byte(`{"kind":"github"}`)); err == nil {
		t.Fatal("missing owner/repo should error")
	}
	ref, err := repoRefFromForge([]byte(`{"kind":"github","owner":"o","repo":"r","api_base":"https://ghe.example/api/v3"}`))
	if err != nil || ref.Owner != "o" || ref.APIBase != "https://ghe.example/api/v3" {
		t.Fatalf("parse: %+v err=%v", ref, err)
	}
	// Credentials in the api_base end the run before its first request (#474).
	for _, ab := range []string{"https://u:p@ghe.example/api/v3", "https://u@ghe.example/api/v3"} {
		if _, err := repoRefFromForge([]byte(`{"kind":"github","owner":"o","repo":"r","api_base":"` + ab + `"}`)); !errors.Is(err, errAPIBaseCredentials) || sanitizeErr(err) != errAPIBaseCredentials.msg {
			t.Errorf("api_base %q: %v — want errAPIBaseCredentials as last_error", ab, err)
		}
	}
	// A query or a fragment in the api_base (a row written before the API refused it) ends the run before its
	// first request: the client appends the API path to the string, so every request, a push PATCH with its
	// token included, would go to the host's root (#509).
	for _, ab := range []string{"https://ghe.example/api/v3#x", "https://ghe.example?x=", "https://ghe.example/api/v3?"} {
		if _, err := repoRefFromForge([]byte(`{"kind":"github","owner":"o","repo":"r","api_base":"` + ab + `"}`)); !errors.Is(err, errAPIBaseQueryFragment) || sanitizeErr(err) != errAPIBaseQueryFragment.msg {
			t.Errorf("api_base %q: %v — want errAPIBaseQueryFragment as last_error", ab, err)
		}
	}
	// An owner or a repo that is no plain name (a row written before the API refused it) ends the run before
	// its first request: the client puts both into the request path, where '/', '?', '#' or a dot segment
	// would move the request, the token with it, to another path of the forge or into its query (PR #610).
	for _, c := range [][2]string{{"o#", "r"}, {"o", "r?x="}, {"o", ".."}, {"o/x", "r"}, {"..", "r"}} {
		raw, _ := json.Marshal(map[string]string{"kind": "github", "owner": c[0], "repo": c[1]})
		if _, err := repoRefFromForge(raw); !errors.Is(err, errForgeOwnerRepo) || sanitizeErr(err) != errForgeOwnerRepo.msg {
			t.Errorf("owner %q, repo %q: %v — want errForgeOwnerRepo as last_error", c[0], c[1], err)
		}
	}
	// Every other rule of the API's check holds for a stored row as well (store.CheckForgeConfig);
	// last_error names the rule in the API's words, without the value.
	const notRun = "; the sync does not run: set forge again with PATCH /api/project/{id}"
	for _, c := range []struct{ apiBase, rule string }{
		{"http://ghe.example/api/v3", "forge.api_base must be https"},
		{"https:ghe.example", "forge.api_base must name a host (https://host[:port]/path)"},
		{"https://169.254.169.254/", "forge.api_base must not target a private, loopback or link-local address"},
		{"https://127.1/api/v3", "forge.api_base host must be a plain ASCII DNS name or a canonical IP literal (an internationalised name in its xn-- form)"},
		{"https://ghe.example/api\u0085", "forge.api_base must not contain control characters"},
	} {
		raw, _ := json.Marshal(map[string]string{"kind": "github", "owner": "o", "repo": "r", "api_base": c.apiBase})
		if _, err := repoRefFromForge(raw); sanitizeErr(err) != "forge: "+c.rule+notRun {
			t.Errorf("api_base %q: %v — want %q as last_error", c.apiBase, err, "forge: "+c.rule+notRun)
		}
	}
}

// TestRepoRefFromForgeReadsTheSharedForgeTable holds the run's reading of a
// stored row to the table the API's check is held to as well
// (handler.TestValidateForgeReadsTheSharedForgeTable,
// store.TestCheckForgeConfigTable): a row the API refuses does not sync, a
// row it takes does — row for row (PR #610).
func TestRepoRefFromForgeReadsTheSharedForgeTable(t *testing.T) {
	b, err := os.ReadFile("../store/testdata/forge_values.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Why     string `json:"why"`
		Owner   string `json:"owner"`
		Repo    string `json:"repo"`
		APIBase string `json:"api_base"`
		Accept  bool   `json:"accept"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) < 100 {
		t.Fatalf("the forge value table holds %d rows, want the full table", len(rows))
	}
	for _, r := range rows {
		raw, err := json.Marshal(map[string]string{"kind": "github", "owner": r.Owner, "repo": r.Repo, "api_base": r.APIBase})
		if err != nil {
			t.Fatal(err)
		}
		_, err = repoRefFromForge(raw)
		if got := err == nil; got != r.Accept {
			t.Errorf("%s (owner %q, repo %q, api_base %q): %v, want accept=%v", r.Why, r.Owner, r.Repo, r.APIBase, err, r.Accept)
		}
		var ce *configError
		if err != nil && !errors.As(err, &ce) {
			t.Errorf("%s: %v, want a configError — the one kind of run error last_error names", r.Why, err)
		}
	}
}
