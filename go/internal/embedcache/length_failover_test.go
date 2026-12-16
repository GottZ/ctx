package embedcache

// Review finding M2 (harrier wave 1, round 3): an answer whose length the
// model's register row rules out used to stop the chain (an unclassified
// error is server_fault: STOP, no cooldown) — POST /api/query answered 500 on
// every call although a correct fallback row stood behind the head, and the
// head kept being asked first. The refusal now carries its own failover
// class, model_mismatch: the chain goes on to the next row (each row holds
// its own answer against the register, so the next one is safe), and the
// head earns the gateway class's cooldown, which sorts it behind the others
// for the calls that follow instead of paying its wire call first on each.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
)

// lengthAnswerServer answers /api/embed with one vector of n components,
// whatever model the request names, and counts its calls.
func lengthAnswerServer(t *testing.T, n int, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		vec := make([]float64, n)
		for i := range vec {
			vec[i] = float64((i%3)+1) * 0.01
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}, "prompt_eval_count": 1})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLengthRefusalFailsOverAndCoolsTheRow(t *testing.T) {
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := interactiveAdmission(t, d, "k1", "scope-m2")
	reg := backends.EmbedProfiles{"harrier-like": {NativeDims: 1024, StoredDims: 1024}}
	var badCalls, goodCalls atomic.Int32
	bad := lengthAnswerServer(t, 4096, &badCalls) // another model under the name
	good := lengthAnswerServer(t, 1024, &goodCalls)
	row := func(id string, host string, prio int) backends.Backend {
		return backends.Backend{
			ID: id, Name: id, Host: host, Protocol: backends.ProtocolOllama,
			Trust: backends.TrustFull, Roles: []string{backends.RoleEmbed}, Enabled: true,
			Priority: prio, Scope: backends.GlobalScope,
			ModelMap:      map[string]backends.ModelSpec{"default": {Model: "harrier-like"}},
			EmbedProfiles: reg,
		}
	}
	pool := backends.NewPool(nil, nil)
	pool.SeedSnapshotForTest([]backends.Backend{row("head", bad.URL, 100), row("fallback", good.URL, 10)})
	report := func(id string, class backends.ErrClass, retryAfter time.Duration) {
		if class == backends.ClassOK {
			pool.ReportSuccess(id)
			return
		}
		pool.ReportFailure(id, class, retryAfter)
	}

	chain, err := pool.Chain(backends.RoleEmbed, backends.SensPublic, "")
	if err != nil || len(chain) != 2 || chain[0].Name != "head" {
		t.Fatalf("chain = %v (%v), want head first", chain, err)
	}
	vec, served, attempts, _, err := EmbedChain(context.Background(), nil, chain, backends.RoleEmbed, "frage", embed.PrefixQuery, report, adm)
	if err != nil || len(vec) != embed.TargetDims || served == nil || served.Name != "fallback" {
		t.Fatalf("first call = (%d components, served %v, %v), want the fallback's vector", len(vec), served, err)
	}
	if len(attempts) != 2 || attempts[0].Class != "model_mismatch" || attempts[1].Class != "ok" {
		t.Fatalf("attempts = %+v, want head model_mismatch, then fallback ok", attempts)
	}

	// The head is cooled: the next chain asks the fallback first, and the
	// head's wire call is not paid again.
	chain, _ = pool.Chain(backends.RoleEmbed, backends.SensPublic, "")
	if chain[0].Name != "fallback" {
		t.Fatalf("second chain head = %s, want fallback (head in cooldown)", chain[0].Name)
	}
	if _, served, attempts, _, err = EmbedChain(context.Background(), nil, chain, backends.RoleEmbed, "frage 2", embed.PrefixQuery, report, adm); err != nil || served.Name != "fallback" || len(attempts) != 1 {
		t.Fatalf("second call = (served %v, attempts %+v, %v), want the fallback alone", served, attempts, err)
	}
	if n := badCalls.Load(); n != 1 {
		t.Errorf("head wire calls = %d, want 1", n)
	}
	for _, st := range pool.Status() {
		if st.Name == "head" && (st.EffectiveState != "cooldown" || st.LastErrorClass != "model_mismatch") {
			t.Errorf("head status = %+v, want cooldown with last error model_mismatch", st)
		}
	}
}

// TestLengthRefusalAloneStillFails: a chain of the one wrong row has no other
// answer — the call fails with the refusal (nothing is cut or stored).
func TestLengthRefusalAloneStillFails(t *testing.T) {
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := interactiveAdmission(t, d, "k1", "scope-m2")
	var calls atomic.Int32
	bad := lengthAnswerServer(t, 4096, &calls)
	chain := []backends.Backend{{
		ID: "only", Name: "only", Host: bad.URL, Protocol: backends.ProtocolOllama,
		ModelMap:      map[string]backends.ModelSpec{"default": {Model: "harrier-like"}},
		EmbedProfiles: backends.EmbedProfiles{"harrier-like": {NativeDims: 1024, StoredDims: 1024}},
	}}
	vec, _, _, _, err := EmbedChain(context.Background(), nil, chain, backends.RoleEmbed, "frage", embed.PrefixQuery, nil, adm)
	if vec != nil || !errors.Is(err, embed.ErrRegisterDimensions) {
		t.Fatalf("one wrong row = (%v, %v), want ErrRegisterDimensions and no vector", vec, err)
	}
}
