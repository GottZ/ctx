package handler

// The cross-encoder rerank books its call on the pool's health only when a
// row was asked (review of #646, T7): with fewer results than
// rrf.RerankMinResults the chain returns without contacting a backend
// (served nil, no error), and a success booked on the chain head then
// cleared a failed row's state — the next full query could pick the row
// again before its sit-out ran out.

import (
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
)

func TestRerankOutcomeBooksOnlyAnAskedRow(t *testing.T) {
	head := backends.Backend{ID: "ce", Name: "ce", Host: "http://ce:1", Roles: []string{backends.RoleRerank}, Enabled: true, Trust: backends.TrustFull, Scope: backends.GlobalScope}
	pool := backends.NewPool(nil, nil)
	pool.SeedSnapshotForTest([]backends.Backend{head})
	pool.ReportFailure("ce", backends.ClassServerFault, 0)
	fails := func() int {
		for _, s := range pool.Status() {
			if s.ID == "ce" {
				return s.ConsecutiveFails
			}
		}
		return -1
	}

	if _, booked := reportRerankOutcome(pool, []backends.Backend{head}, nil, nil); booked || fails() != 1 {
		t.Fatalf("no row asked (too few results): booked %v, consecutive fails %d — want nothing booked and the failure kept", booked, fails())
	}
	// An asked row: a success clears, a failure counts.
	if _, booked := reportRerankOutcome(pool, []backends.Backend{head}, &head, nil); !booked || fails() != 0 {
		t.Fatalf("asked row served: booked %v, fails %d — want booked and cleared", booked, fails())
	}
	if _, booked := reportRerankOutcome(pool, []backends.Backend{head}, &head, errors.Join(&httpx.StatusError{Code: 500})); !booked || fails() != 1 {
		t.Fatalf("asked row failed: booked %v, fails %d — want booked and counted", booked, fails())
	}
}

// A rerank row refused for want of its key is booked as such (issue #785):
// that class is what starts the pool reload (backends.ReportFailure).
func TestRerankOutcomeOfARowWithoutItsKey(t *testing.T) {
	head := backends.Backend{ID: "ce", Name: "ce", Host: "http://ce:1", Roles: []string{backends.RoleRerank}, Enabled: true, Trust: backends.TrustFull, Scope: backends.GlobalScope, APIKeyRef: "ce-key"}
	pool := backends.NewPool(nil, nil)
	pool.SeedSnapshotForTest([]backends.Backend{head})
	reportRerankOutcome(pool, []backends.Backend{head}, &head, errors.Join(&httpx.StatusError{Code: 401}))
	if got := pool.Status()[0].LastErrorClass; got != "key_unresolved" {
		t.Errorf("last error class %q, want key_unresolved", got)
	}
}
