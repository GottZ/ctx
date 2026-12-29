package chat

// Issue #785 on the web chat's walk. It reports no failure to the pool, so a
// row only the web chat asks would stand without its key until the next
// write: its 401 starts the pool reload through the provider (KeyHinter), and
// nothing else — the row gets no cooldown from the chat walk.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
)

// refusingRows is a row source out of reach; it says that a reload asked it.
type refusingRows chan struct{}

func (q refusingRows) Query(context.Context, string, ...any) (pgx.Rows, error) {
	q <- struct{}{}
	return nil, errors.New("the database is away")
}

func TestRunStreamReloadsThePoolForAMissingKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	asked := make(refusingRows, 16)
	pool := backends.NewPool(asked, func(context.Context, string, string, string) (string, error) { return "k", nil })
	keyless := streamBackend("cloud", srv.URL)
	keyless.ID, keyless.Scope, keyless.APIKeyRef = "cloud", backends.GlobalScope, "cloud-key"
	pool.SeedSnapshotForTest([]backends.Backend{keyless})
	provider := NewPoolProvider(pool, nil)
	e := streamEngine()
	e.provider = provider
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := interactiveStreamAdmission(t, d)

	chain, err := provider.ChatChain(context.Background(), backends.SensPublic, "")
	if err != nil {
		t.Fatal(err)
	}
	so := e.runStream(context.Background(), chain, []llm.ChatMsg{{Role: "user", Content: "hi"}},
		false, false, 0, 1, "sess", "key-s", backends.SensPublic, adm, newEventSink())
	if so.served || so.err == nil {
		t.Fatalf("served %v, err %v — want the 401", so.served, so.err)
	}
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("no pool reload 5 s after the 401 of a row without its key")
	}
	if ev := launderError(so.err, chain[0]); ev["code"] != "auth" {
		t.Errorf("error event %v, want code auth: the missing key is the operator's to know", ev)
	}
	if st := pool.Status()[0]; st.EffectiveState != "active" || st.ConsecutiveFails != 0 || st.KeyReloads != 1 {
		t.Errorf("status %+v, want one reload and no failure booked by the chat walk", st)
	}
}
