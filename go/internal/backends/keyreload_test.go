package backends

// Issue #785: a row whose api_key_ref did not resolve at the last reload is
// called without its key; the backend's refusal starts one reload. Pool side,
// without a database: what starts a reload, how many a burst starts, what
// paces them, and what the reload that brings the key ends.
// keyreload_integration_test.go runs the path from the sealed secret to the
// wire.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v5"

	"github.com/GottZ/ctx/internal/httpx"
)

// keyRows answers a reload's reads with one row per name; a name is also the
// row's id and its api_key_ref ("" ref for a name that starts with "open").
// hold, when set, is asked for before the read of the rows returns.
type keyRows struct {
	names []string
	host  map[string]string // of a row that moved; "http://<name>" for the others
	ref   map[string]string // of a row that names another secret now
	reads atomic.Int64
	hold  func(ctx context.Context) error
}

func (q *keyRows) Query(ctx context.Context, sql string, _ ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "FROM context_backends"):
		q.reads.Add(1)
		if q.hold != nil {
			if err := q.hold(ctx); err != nil {
				return nil, err
			}
		}
		rows := pgxmock.NewRows([]string{"id", "name", "base_url", "protocol", "provider_class", "api_key_ref", "trust", "locality", "roles",
			"model_map", "timeouts", "num_ctx", "priority", "enabled", "extra_headers", "extra_body", "limits", "metadata", "scope"})
		for i, n := range q.names {
			ref := &n
			if strings.HasPrefix(n, "open") {
				ref = nil
			}
			host := "http://" + n
			if h, ok := q.host[n]; ok {
				host = h
			}
			if r, ok := q.ref[n]; ok {
				ref = &r
			}
			rows.AddRow(n, n, host, "openai", ProviderGeneric, ref, string(TrustFull), LocalityLAN,
				[]string{RoleChat}, []byte(`{"chat":"m"}`), []byte(`{}`), nil, 100-i, true, []byte(`{}`), []byte(`{}`), []byte(`{}`), []byte(`{}`), GlobalScope)
		}
		return rows.Kind(), nil
	case strings.Contains(sql, "FROM context_disable_profile_backends"):
		return pgxmock.NewRows([]string{"profile_id", "backend_id"}).Kind(), nil
	case strings.Contains(sql, "FROM context_disable_profiles"):
		return pgxmock.NewRows([]string{"id", "name", "label", "description", "active", "reserved", "scope"}).Kind(), nil
	default:
		return pgxmock.NewRows([]string{"model_key", "query_prefix", "document_prefix", "native_dims", "stored_dims", "matryoshka"}).Kind(), nil
	}
}

// keyStore is the secret store of the tests: a ref resolves to "key of
// <ref>" unless it is in missing.
type keyStore struct {
	mu      sync.Mutex
	missing map[string]bool
}

func (s *keyStore) set(ref string, missing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.missing[ref] = missing
}

func (s *keyStore) resolve(_ context.Context, name, _, _ string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.missing[name] {
		return "", errors.New("secrets: load sealed row: a passing error")
	}
	return "key of " + name, nil
}

// keyPool is a pool over names whose first reload did not resolve the refs
// in missing.
func keyPool(t *testing.T, names []string, missing ...string) (*Pool, *keyRows, *keyStore) {
	t.Helper()
	q, s := &keyRows{names: names}, &keyStore{missing: map[string]bool{}}
	for _, m := range missing {
		s.missing[m] = true
	}
	p := NewPool(q, s.resolve)
	if err := p.Reload(context.Background()); err != nil {
		t.Fatalf("first reload: %v", err)
	}
	return p, q, s
}

// keyReloadsDone waits until no reload started for a key runs.
func keyReloadsDone(t *testing.T, p *Pool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		p.healthM.Lock()
		running := p.keyReloading
		p.healthM.Unlock()
		if !running {
			return
		}
	}
	t.Fatal("a reload started for a key still runs after 10 s")
}

func statusOf(t *testing.T, p *Pool, name string) BackendStatus {
	t.Helper()
	for _, s := range p.Status() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no row %s in the status", name)
	return BackendStatus{}
}

// refuse is one refused attempt on the chain's row name as a walker reports
// it: classified over the row the attempt went out with.
func refuse(p *Pool, b *Backend) ErrClass {
	class := b.Classify(fmt.Errorf("llm: %w", &httpx.StatusError{Code: 401, Body: "no key"}))
	p.ReportFailure(b.ID, class, 0)
	return class
}

func chainOf(t *testing.T, p *Pool) []Backend {
	t.Helper()
	chain, err := p.Chain(RoleChat, SensPublic, "")
	if err != nil {
		t.Fatal(err)
	}
	return chain
}

// A burst of refusals starts one reload; the reload brings the key, and the
// refusals of the burst that come in after it leave no trace on the row.
func TestAKeylessRowsRefusalsStartOneReload(t *testing.T) {
	p, q, s := keyPool(t, []string{"cloud", "other"}, "cloud")
	chain := chainOf(t, p)
	if chain[0].Name != "cloud" || !chain[0].KeyUnresolved() || chain[1].KeyUnresolved() {
		t.Fatalf("fixture: chain %v, want cloud without its key first", names(chain))
	}
	s.set("cloud", false) // the passing error is over

	// The reload holds its read until every refusal of the burst is in.
	release := make(chan struct{})
	q.hold = func(context.Context) error { <-release; return nil }
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if c := refuse(p, &chain[0]); c != ClassKeyUnresolved {
				t.Errorf("class %s, want key_unresolved", c)
			}
		})
	}
	wg.Wait()
	if st := statusOf(t, p, "cloud"); st.EffectiveState != "cooldown" || st.LastErrorClass != "key_unresolved" ||
		!slices.Contains(st.Hints, HintKeyUnresolved) || st.KeyReloads != 1 {
		t.Errorf("status while the reload runs %+v, want cooldown, key_unresolved, the hint and one reload", st)
	}
	close(release)
	keyReloadsDone(t, p)
	if n := q.reads.Load(); n != 2 {
		t.Fatalf("%d reads of the rows after 40 refusals, want 2: the first reload and one more", n)
	}

	// Late refusals of the same burst: the attempts went out without the key.
	for range 5 {
		refuse(p, &chain[0])
	}
	keyReloadsDone(t, p)
	if n := q.reads.Load(); n != 2 {
		t.Errorf("%d reads of the rows after late refusals, want 2: the snapshot has the key", n)
	}
	st := statusOf(t, p, "cloud")
	if st.EffectiveState != "active" || st.ConsecutiveFails != 0 || slices.Contains(st.Hints, HintKeyUnresolved) || st.KeyReloads != 1 {
		t.Errorf("status after the reload %+v, want active, no failure and no hint: the cooldown was about the key", st)
	}
	after := chainOf(t, p)
	if after[0].Name != "cloud" || after[0].APIKey != "key of cloud" || after[0].Route.SitsOut {
		t.Errorf("chain after the reload %v (key %t, sits out %t), want cloud first, with its key",
			names(after), after[0].APIKey != "", after[0].Route.SitsOut)
	}
}

// A key that stays missing: one reload per window, whatever the number of
// refusals, and the window doubles. The row's cooldown is the window: when it
// is over, the row stands at its place again, beside rows that serve too, and
// its next refusal can start the next reload.
func TestAKeyThatStaysMissingReloadsOncePerWindow(t *testing.T) {
	p, q, _ := keyPool(t, []string{"cloud", "gone"}, "cloud", "gone")
	chain := chainOf(t, p)
	for round, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		before := time.Now()
		// The end of the reload sets the row's cooldown to its window, also
		// when no other refusal follows.
		refuse(p, &chain[0])
		keyReloadsDone(t, p)
		p.healthM.Lock()
		if h := p.health["cloud"]; !h.cooldownUntil.Equal(h.keyRetryAt) {
			t.Errorf("round %d: the row cools until %s after the reload, want the end of its window %s", round, h.cooldownUntil, h.keyRetryAt)
		}
		p.healthM.Unlock()
		for range 20 {
			refuse(p, &chain[0])
			keyReloadsDone(t, p)
			refuse(p, &chain[1]) // the same reload looked for this row's key too
			keyReloadsDone(t, p)
		}
		if n, w := q.reads.Load(), int64(round+2); n != w {
			t.Fatalf("round %d: %d reads of the rows, want %d: one reload per window", round, n, w)
		}
		p.healthM.Lock()
		for _, id := range []string{"cloud", "gone"} {
			h := p.health[id]
			if left := h.keyRetryAt.Sub(before); left < want || left > want+10*time.Second {
				t.Errorf("round %d: row %s's next reload is due in %s, want %s", round, id, left, want)
			}
			if !h.cooldownUntil.Equal(h.keyRetryAt) {
				t.Errorf("round %d: row %s cools until %s, want the end of its window %s", round, id, h.cooldownUntil, h.keyRetryAt)
			}
			h.keyRetryAt = time.Now() // the window passes
			h.cooldownUntil = h.keyRetryAt
		}
		p.healthM.Unlock()
		if after := chainOf(t, p); after[0].Name != "cloud" || after[0].Route.Cooled || after[0].Route.SitsOut {
			t.Fatalf("round %d: chain %v (%+v) after the window, want cloud first again", round, names(after), after[0].Route)
		}
	}
	if st := statusOf(t, p, "cloud"); st.KeyReloads != 7 || !slices.Contains(st.Hints, HintKeyUnresolved) {
		t.Errorf("status %+v, want 7 reloads and the hint", st)
	}
}

// KeyAbsent tells a lookup that answered from one that got no answer.
func TestKeyAbsentIsAnAnswerOfTheLookup(t *testing.T) {
	q := &keyRows{names: []string{"absent", "keyed", "unread"}}
	p := NewPool(q, func(_ context.Context, name, _, _ string) (string, error) {
		switch name {
		case "absent":
			return "", fmt.Errorf("%w: secrets: no such secret", ErrNoKey)
		case "unread":
			return "", errors.New("secrets: load sealed row: a passing error")
		}
		return "k", nil
	})
	if err := p.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, b := range p.Snapshot() {
		if b.KeyUnresolved() != (b.Name != "keyed") || b.KeyAbsent != (b.Name == "absent") {
			t.Errorf("row %s: unresolved %t, absent %t", b.Name, b.KeyUnresolved(), b.KeyAbsent)
		}
	}
}

// What other reloads publish right after the key reload is not in its books: a
// row that lost its key there, whether the key reload brought it or one after
// it did, reloads at once at its first refusal.
func TestALossAfterTheKeyReloadIsNotBookedOnIt(t *testing.T) {
	for _, broughtIt := range []bool{true, false} {
		p, q, s := keyPool(t, []string{"cloud"}, "cloud")
		s.set("cloud", !broughtIt)
		put := func(key string) {
			snap := *p.snap.Load()
			snap.backends = slices.Clone(snap.backends)
			snap.backends[0].APIKey = key
			p.publish(&snap, false)
		}
		// The hook runs right after the key reload's publish.
		ran := false
		p.OnChange(func() {
			if ran {
				return
			}
			ran = true
			if p.Snapshot()[0].KeyUnresolved() == broughtIt {
				t.Errorf("fixture: brought %t, want %t", !broughtIt, broughtIt)
			}
			s.set("cloud", true)
			put("key of cloud")
			put("")
		})
		p.runKeyReload("cloud", "cloud", time.Minute)
		n := q.reads.Load()
		refuse(p, &chainOf(t, p)[0])
		keyReloadsDone(t, p)
		if got := q.reads.Load() - n; got != 1 {
			t.Errorf("the key reload brought the key %t: %d reloads for the first refusal after the loss, want 1", broughtIt, got)
		}
	}
}

// A reload one row's missing key started changes nothing for a row whose
// lookup gets no answer at that moment: neither its key, nor what is known of
// it, nor its cooldown and its books. Before, one tenant's refusal took the
// key of another row, and that row's own next refusal started no reload for
// the window it had been booked with.
func TestAKeyReloadTakesNoOtherRowsKey(t *testing.T) {
	const absent = "absent"
	noAnswer, noKey := map[string]bool{}, map[string]bool{absent: true}
	q := &keyRows{names: []string{"mine", "theirs", "moved", "renamed", absent}}
	p := NewPool(q, func(_ context.Context, name, _, _ string) (string, error) {
		switch {
		case noKey[name]:
			return "", fmt.Errorf("%w: secrets: no such secret", ErrNoKey)
		case name == "mine" || noAnswer[name]:
			return "", errors.New("secrets: load sealed row: a passing error")
		}
		return "key of " + name, nil
	})
	if err := p.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	byName := func() map[string]Backend {
		m := map[string]Backend{}
		for _, b := range p.Snapshot() {
			m[b.Name] = b
		}
		return m
	}
	mine := byName()["mine"]
	for _, n := range []string{"theirs", "moved", "another secret", absent} {
		noAnswer[n] = true
	}
	noKey[absent] = false
	q.host, q.ref = map[string]string{"moved": "http://elsewhere"}, map[string]string{"renamed": "another secret"}
	refuse(p, &mine)
	keyReloadsDone(t, p)

	rows := byName()
	if b := rows["theirs"]; b.APIKey != "key of theirs" || b.KeyUnresolved() {
		t.Errorf("the other row has key %t after the reload, want the key it had", b.APIKey != "")
	}
	if b := rows[absent]; !b.KeyAbsent {
		t.Error("a row known to have no key reads as one whose lookup got no answer")
	}
	for _, n := range []string{"moved", "renamed"} {
		if b := rows[n]; b.APIKey != "" || b.KeyAbsent {
			t.Errorf("the %s row: key %t, absent %t — want none: the key it had was looked up for another host or ref", n, b.APIKey != "", b.KeyAbsent)
		}
	}
	if st := statusOf(t, p, "theirs"); st.EffectiveState != "active" || len(st.Hints) != 0 || st.KeyReloads != 0 {
		t.Errorf("status of the other row %+v, want it untouched", st)
	}
	p.healthM.Lock()
	h := p.health["theirs"]
	p.healthM.Unlock()
	if h != nil {
		t.Errorf("the other row's health %+v, want none: nothing happened to it", h)
	}

	// An answer takes the key: there is none any more.
	noAnswer["theirs"], noKey["theirs"] = false, true
	p.healthM.Lock()
	p.health["mine"].keyRetryAt = time.Now()
	p.healthM.Unlock()
	refuse(p, &mine)
	keyReloadsDone(t, p)
	if b := byName()["theirs"]; !b.KeyUnresolved() || !b.KeyAbsent {
		t.Errorf("after the answer that there is no key: unresolved %t, absent %t, want both", b.KeyUnresolved(), b.KeyAbsent)
	}
}

// A reload after a write keeps no key a lookup did not confirm: the write may
// be the one that revoked it. The row's first refusal looks again at once.
func TestAWritesReloadKeepsNoUnconfirmedKey(t *testing.T) {
	p, q, s := keyPool(t, []string{"cloud"})
	s.set("cloud", true)
	if err := p.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := p.Snapshot()[0]; !b.KeyUnresolved() {
		t.Fatal("the row kept a key the reload after a write could not confirm")
	}
	s.set("cloud", false)
	n := q.reads.Load()
	refuse(p, &chainOf(t, p)[0])
	keyReloadsDone(t, p)
	if got := q.reads.Load() - n; got != 1 || p.Snapshot()[0].KeyUnresolved() {
		t.Errorf("%d reloads after the refusal, key missing %t — want one that brings it", got, p.Snapshot()[0].KeyUnresolved())
	}
}

// A write's reload that gets no answer for a row ends the pause the row's
// reloads in vain left: the write may be the one that brought its secret. The
// answer that there is none keeps it.
func TestAWritesReloadWithoutAnAnswerEndsThePause(t *testing.T) {
	p, q, _ := keyPool(t, []string{"cloud"}, "cloud")
	refuse(p, &chainOf(t, p)[0])
	keyReloadsDone(t, p) // in vain
	if !chainOf(t, p)[0].Route.Cooled {
		t.Fatal("fixture: the row does not wait after a reload in vain")
	}
	if err := p.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := q.reads.Load()
	b := chainOf(t, p)[0]
	if b.Route.Cooled {
		t.Error("the row still waits after a write's reload that got no answer")
	}
	refuse(p, &b)
	keyReloadsDone(t, p)
	if got := q.reads.Load() - n; got != 1 {
		t.Errorf("%d reloads for the first refusal after the write, want 1", got)
	}

	p.secrets = func(context.Context, string, string, string) (string, error) { return "", ErrNoKey }
	if err := p.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !chainOf(t, p)[0].Route.Cooled {
		t.Error("the answer that there is no key ended the row's pause")
	}
}

// A key reload that waits behind another one: what the other publishes is not
// in its books when it never gets the slot, for it looked for no key; when it
// gets the slot and its read fails, the rows as they stand then are.
func TestAKeyReloadThatWaitedBooksWhatItRead(t *testing.T) {
	for _, gotTheSlot := range []bool{false, true} {
		p, q, s := keyPool(t, []string{"cloud", "later"}, "cloud")
		q.hold = func(context.Context) error { return errors.New("the database refuses") }
		p.reloadSlot <- struct{}{} // the other reload runs
		bound := 20 * time.Millisecond
		if gotTheSlot {
			bound = time.Minute
		}
		done := make(chan struct{})
		go func() { p.runKeyReload("cloud", "cloud", bound); close(done) }()
		if gotTheSlot {
			time.Sleep(20 * time.Millisecond) // it waits at the slot by now
		} else {
			<-done
		}
		s.set("later", true)
		snap := *p.snap.Load()
		snap.backends = slices.Clone(snap.backends)
		snap.backends[1].APIKey = ""
		p.publish(&snap, false) // the other reload lost the key of later
		<-p.reloadSlot
		<-done
		n := q.reads.Load()
		for _, b := range chainOf(t, p) {
			if b.Name == "later" {
				refuse(p, &b)
			}
		}
		keyReloadsDone(t, p)
		if got, want := q.reads.Load()-n, map[bool]int64{false: 1, true: 0}[gotTheSlot]; got != want {
			t.Errorf("the key reload got the slot %t: %d reloads for the first refusal after it, want %d", gotTheSlot, got, want)
		}
	}
}

// The books of a key start over when it is there: the next time it is
// missing, the first refusal reloads at once.
func TestAKeyThatCameBackStartsOver(t *testing.T) {
	p, q, s := keyPool(t, []string{"cloud"}, "cloud")
	keyless := chainOf(t, p)
	refuse(p, &keyless[0])
	keyReloadsDone(t, p) // in vain
	s.set("cloud", false)
	if err := p.Reload(context.Background()); err != nil { // a write's reload
		t.Fatal(err)
	}
	if b := chainOf(t, p)[0]; b.KeyUnresolved() || b.Route.Cooled {
		t.Fatalf("after a reload with the key: unresolved %t, cooled %t — want neither", b.KeyUnresolved(), b.Route.Cooled)
	}
	s.set("cloud", true)
	if err := p.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := q.reads.Load()
	refuse(p, &chainOf(t, p)[0])
	keyReloadsDone(t, p)
	if got := q.reads.Load(); got != n+1 {
		t.Errorf("%d reloads for the refusal of a key that was missing anew, want 1", got-n)
	}
}

// A row with its key, and a row that names none, start no reload: their
// refusal is ClassAuth, as before.
func TestARefusedKeyStartsNoReload(t *testing.T) {
	p, q, _ := keyPool(t, []string{"cloud", "open"})
	for _, b := range chainOf(t, p) {
		if c := refuse(p, &b); c != ClassAuth {
			t.Errorf("row %s: class %s, want auth", b.Name, c)
		}
		p.ReloadForKey(b.ID)
	}
	p.ReloadForKey("no such row")
	keyReloadsDone(t, p)
	if n := q.reads.Load(); n != 1 {
		t.Errorf("%d reads of the rows, want the first reload's only", n)
	}
	if st := statusOf(t, p, "cloud"); st.LastErrorClass != "auth" || st.EffectiveState != "cooldown" || st.KeyReloads != 0 {
		t.Errorf("status %+v, want auth in cooldown and no reload", st)
	}
}

// A reload that fails gives its slot back at its bound and opens the window
// for the next one, like one in vain.
func TestAFailedKeyReloadGivesTheSlotBack(t *testing.T) {
	p, q, _ := keyPool(t, []string{"cloud"}, "cloud")
	q.hold = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() } // a read that blocks
	p.healthM.Lock()
	p.keyReloading = true
	p.healthM.Unlock()
	p.runKeyReload("cloud", "cloud", 20*time.Millisecond) // the bound ends it
	refuse(p, &chainOf(t, p)[0])
	keyReloadsDone(t, p)
	if n := q.reads.Load(); n != 2 {
		t.Errorf("%d reads of the rows, want 2: the window after the failed reload has not passed", n)
	}
	// The slot is free again: another reload goes through.
	q.hold = nil
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Reload(ctx); err != nil {
		t.Errorf("a reload after the failed one: %v", err)
	}
}

// The reload that brings the key ends the cooldown the missing key set, and
// no other.
func TestTheKeyEndsOnlyItsOwnCooldown(t *testing.T) {
	p, q, s := keyPool(t, []string{"cloud"}, "cloud")
	q.hold = func(ctx context.Context) error { return errors.New("the database refuses") }
	refuse(p, &chainOf(t, p)[0])
	keyReloadsDone(t, p)
	p.ReportFailure("cloud", ClassTransport, 0) // later, and about the row
	q.hold = nil
	s.set("cloud", false)
	if err := p.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := statusOf(t, p, "cloud"); st.EffectiveState != "cooldown" || st.LastErrorClass != "transport" {
		t.Errorf("status %+v, want the transport failure's cooldown untouched", st)
	}
}
