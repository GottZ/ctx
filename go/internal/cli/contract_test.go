// Evokoa-Clean-Room design/03 §7 W03-4 Gate 5: `ctx contract` exit codes.
//
// G-ROT-1 companion (captured before ExitCodeError/contractCmd existed):
// a naive RunE that just returned `err` (or nothing) for a non-200 status
// would let cobra collapse a 403/dead-daemon response to the SAME exit 1 a
// real "drift" result produces — exactly the fail-open state.sh/test.sh
// must never see. This file's Test...TransportOrAuth cases are the direct
// rot-evidence: they assert exit 3, not exit 1, for those cases.
package cli

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/GottZ/ctx/internal/testrefused"
)

// newContractRoot builds a minimal `ctx contract` cobra tree whose client
// points at srv (mirrors newKanbanRoot, kanban_test.go).
func newContractRoot(srv *httptest.Server) *cobra.Command {
	getClient := func() (*Client, error) {
		return &Client{BaseURL: srv.URL, Key: "test-key", HTTPClient: srv.Client()}, nil
	}
	root := &cobra.Command{Use: "ctx", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(contractCmd(getClient))
	return root
}

// contractExitCode runs `ctx contract` against root and extracts the
// process exit code an ExitCodeError would produce (cmd/ctx/main.go's own
// unwrap logic, duplicated here in test form so the assertion is on the
// SAME contract main.go relies on) — nil error ⇒ exit 0, any other error
// (should never happen for this command) fails the test loudly rather than
// silently reporting 1.
func contractExitCode(t *testing.T, root *cobra.Command, args ...string) int {
	t.Helper()
	root.SetArgs(args)
	err := root.Execute()
	if err == nil {
		return 0
	}
	var ece *ExitCodeError
	if errors.As(err, &ece) {
		return ece.Code
	}
	t.Fatalf("root.Execute() returned a non-ExitCodeError: %v (%T) — contractCmd must always return *ExitCodeError or nil", err, err)
	return -1
}

func TestContractCLI_OK_Exit0(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("refresh") != "1" {
			t.Errorf("request without --cached must default to ?refresh=1, got query=%q", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"status":"ok","mode":"warn","mode_source":"default","manifest_max":112,"live_max":112,"excluded_snapshot_tables":0,"drifts":[]}`))
	}))
	defer srv.Close()

	code := contractExitCode(t, newContractRoot(srv), "contract")
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

// TestContractCLI_RollbackAnchor (issue #693): the rollback anchor of a
// confirmed re-embed migration is printed with its objects beside "no drift
// findings", and the exit code stays 0.
func TestContractCLI_RollbackAnchor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"status":"ok","mode":"warn","mode_source":"default","drifts":null,` +
			`"rollback_anchor":{"migration_id":"m-1","detail":"rollback anchor of migration m-1: not drift","objects":["index:idx_embedding_hnsw_old","table:context_blocks.embedding_old"]}}`))
	}))
	defer srv.Close()

	root := newContractRoot(srv)
	var out strings.Builder
	root.SetOut(&out)
	if code := contractExitCode(t, root, "contract"); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	for _, want := range []string{"rollback anchor of migration m-1: not drift", "index:idx_embedding_hnsw_old", "table:context_blocks.embedding_old", "no drift findings"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output without %q:\n%s", want, out.String())
		}
	}
}

// TestContractCLI_RollbackAnchorAfterTheDrifts: state.sh and test.sh show the
// first five lines of a drift; the ten objects of an anchor must not push the
// drift out of them.
func TestContractCLI_RollbackAnchorAfterTheDrifts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"status":"drift","mode":"warn","mode_source":"default",` +
			`"drifts":[{"class":"missing_object","severity":"breaking","object":"index:idx_gone","detail":"index missing"}],` +
			`"rollback_anchor":{"migration_id":"m-1","detail":"rollback anchor of migration m-1: not drift","objects":["index:idx_embedding_hnsw_old"]}}`))
	}))
	defer srv.Close()

	root := newContractRoot(srv)
	var out strings.Builder
	root.SetOut(&out)
	if code := contractExitCode(t, root, "contract"); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	drift, anchor := strings.Index(out.String(), "index:idx_gone"), strings.Index(out.String(), "index:idx_embedding_hnsw_old")
	if drift < 0 || anchor < drift {
		t.Errorf("drift at %d, anchor at %d; want both, the drift first:\n%s", drift, anchor, out.String())
	}
}

// TestContractCLI_Notes: a finding that is no drift is printed with its object
// and detail, and the exit code stays 0.
func TestContractCLI_Notes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"status":"ok","mode":"warn","mode_source":"default","drifts":null,` +
			`"notes":[{"class":"undeclared_extension","object":"extension:pageinspect","detail":"version 1.13 installed, not declared by ctx"}]}`))
	}))
	defer srv.Close()

	root := newContractRoot(srv)
	var out strings.Builder
	root.SetOut(&out)
	if code := contractExitCode(t, root, "contract"); code != 0 {
		t.Errorf("exit code = %d, want 0: a note is no drift", code)
	}
	for _, want := range []string{"no drift findings", "undeclared_extension", "extension:pageinspect", "version 1.13 installed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestContractCLI_Drift_Exit1(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"status":"drift","mode":"warn","mode_source":"default","manifest_max":112,"live_max":112,"excluded_snapshot_tables":0,` +
			`"drifts":[{"class":"definition_drift","severity":"param","object":"index:idx_embedding_hnsw","detail":"reloptions ef_construction: manifest=128 live=64"}]}`))
	}))
	defer srv.Close()

	code := contractExitCode(t, newContractRoot(srv), "contract")
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
}

func TestContractCLI_Unchecked_Exit2(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"status":"unchecked","mode":"warn","mode_source":"default","manifest_max":0,"live_max":0,"excluded_snapshot_tables":0,"drifts":[]}`))
	}))
	defer srv.Close()

	code := contractExitCode(t, newContractRoot(srv), "contract")
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
}

// TestContractCLI_Forbidden_Exit3NeverZeroOrOne is the 403 rot-evidence: a
// non-admin key (or an admin-gate misconfiguration) must NEVER read as
// "drift" (1) or, worse, silently succeed (0) — state.sh/test.sh gate on
// this exit code and must not fail-open on an auth failure.
func TestContractCLI_Forbidden_Exit3NeverZeroOrOne(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"success":false,"error":"admin key required"}`))
	}))
	defer srv.Close()

	code := contractExitCode(t, newContractRoot(srv), "contract")
	if code != 3 {
		t.Errorf("exit code = %d, want 3 (403 must never be 0 or 1)", code)
	}
}

// TestContractCLI_DeadServer_Exit3NeverZero is the dead-daemon rot-evidence:
// a transport failure (connection refused) must never read as 0 — the exact
// failure mode design/03 §7 W03-4 Gate 5 names explicitly ("test.sh/state.sh
// konsumieren sonst fail-open").
func TestContractCLI_DeadServer_Exit3NeverZero(t *testing.T) {
	addr := testrefused.URL(t)

	root := &cobra.Command{Use: "ctx", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(contractCmd(func() (*Client, error) {
		return &Client{BaseURL: addr, Key: "test-key", HTTPClient: http.DefaultClient}, nil
	}))

	code := contractExitCode(t, root, "contract")
	if code != 3 {
		t.Errorf("exit code = %d, want 3 (a dead daemon must never read as 0)", code)
	}
}

// TestContractCLI_GetClientError_Exit3 covers the "no config" path
// (getClient itself fails, e.g. no CTX_BASE_URL/CTX_KEY) — same fail-closed
// requirement as the transport/auth cases above.
func TestContractCLI_GetClientError_Exit3(t *testing.T) {
	root := &cobra.Command{Use: "ctx", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(contractCmd(func() (*Client, error) {
		return nil, errBoom
	}))

	code := contractExitCode(t, root, "contract")
	if code != 3 {
		t.Errorf("exit code = %d, want 3", code)
	}
}

var errBoom = errors.New("no config found")

// TestContractCLI_CachedFlag_NoRefreshQueryParam proves --cached opts out
// of the refresh-by-default (design/03 §4.6 Revision: "ein CI-Gate darf nie
// einen gecachten Boot-Report bestätigen" — refresh IS the default, --cached
// is the deliberate opt-out).
func TestContractCLI_CachedFlag_NoRefreshQueryParam(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("refresh") == "1" {
			t.Errorf("--cached must NOT send ?refresh=1, got query=%q", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"status":"ok","mode":"warn","mode_source":"default","manifest_max":112,"live_max":112,"excluded_snapshot_tables":0,"drifts":[]}`))
	}))
	defer srv.Close()

	code := contractExitCode(t, newContractRoot(srv), "contract", "--cached")
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}
