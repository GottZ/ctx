package goldbench

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

// Issue #750: the bench sends a case only to an endpoint whose trust admits
// its level, by the rule of every other call. The operator names both, and
// what is not named is the closed side: an endpoint without a trust gets
// nothing, a case without a level counts as credentials. Up to 5.103.123 the
// bench sent every case to any endpoint.
func TestGoldbenchSendsNothingAboveTheEndpointsTrust(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"x"}}]}`))
	}))
	t.Cleanup(srv.Close)
	const n = 3
	for _, c := range []struct {
		name  string
		trust backends.Trust
		set   backends.Sensitivity // of the cases that carry none
		own   backends.Sensitivity // of the last case
		sent  bool
	}{
		{"no_trust", "", backends.SensPublic, "", false},
		{"no_level_is_credentials", backends.TrustNoCredentials, "", "", false},
		{"no_level_full_trust", backends.TrustFull, "", "", true},
		{"the_sets_level", backends.TrustPublic, backends.SensPublic, "", true},
		{"the_sets_level_above", backends.TrustPublic, backends.SensInternal, "", false},
		{"one_case_above", backends.TrustPublic, backends.SensPublic, backends.SensPersonal, false},
		{"the_cases_own_level_below_the_sets", backends.TrustNoCredentials, backends.SensPersonal, backends.SensPublic, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls.Store(0)
			jobs, runs := refusalJobs(n, false, 0)
			runs["refusal"][n-1].c.Sensitivity = c.own
			cfg := Config{Endpoint: srv.URL, Model: "m", Trust: c.trust, Sensitivity: c.set, Concurrency: 1, Seed: 1, TimeoutSec: 5, TempOverride: -1}
			err := executeJobs(context.Background(), cfg, jobs, runs, nil)
			switch got := calls.Load(); {
			case c.sent && (err != nil || got != n):
				t.Errorf("err %v after %d calls, want %d calls", err, got, n)
			case !c.sent && (!errors.Is(err, ErrAboveTrust) || got != 0):
				t.Errorf("err %v after %d calls, want ErrAboveTrust and none", err, got)
			}
			if c.name == "one_case_above" && !strings.Contains(err.Error(), "1 von 3 Fällen (zuerst c2), bis personal") {
				t.Errorf("err %q does not name the case", err)
			}
		})
	}
}
