package backends

// Review finding N2: Pool.Reload is serialized. A reload that read the rows
// before a cutover's commit must not store after the cutover's synchronous
// reload: the later read is the one that stays.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v5"
)

// orderQuerier answers the reload's four reads; the first read of the rows
// is held until release is closed and returns model "old", every later one
// returns "new".
type orderQuerier struct {
	mu        sync.Mutex
	rowsReads int
	started   chan struct{}
	release   chan struct{}
}

func (q *orderQuerier) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "FROM context_backends"):
		q.mu.Lock()
		q.rowsReads++
		first := q.rowsReads == 1
		q.mu.Unlock()
		model := "new"
		if first {
			close(q.started)
			<-q.release
			model = "old"
		}
		cols := []string{"id", "name", "base_url", "protocol", "provider_class", "api_key_ref", "trust", "locality", "roles",
			"model_map", "timeouts", "num_ctx", "priority", "enabled", "extra_headers", "extra_body", "limits", "metadata", "scope"}
		return pgxmock.NewRows(cols).AddRow("e", "e", "http://h", "openai", ProviderLlamaCpp, nil, string(TrustFull), LocalityLAN,
			[]string{RoleEmbed}, []byte(`{"embed":"`+model+`"}`), []byte(`{}`), nil, 10, true, []byte(`{}`), []byte(`{}`), []byte(`{}`), []byte(`{}`), GlobalScope).Kind(), nil
	case strings.Contains(sql, "FROM context_disable_profile_backends"):
		return pgxmock.NewRows([]string{"profile_id", "backend_id"}).Kind(), nil
	case strings.Contains(sql, "FROM context_disable_profiles"):
		return pgxmock.NewRows([]string{"id", "name", "label", "description", "active", "reserved", "scope"}).Kind(), nil
	default:
		return pgxmock.NewRows([]string{"model_key", "query_prefix", "document_prefix", "native_dims", "stored_dims", "matryoshka"}).Kind(), nil
	}
}

func TestReloadAnEarlierReadNeverOverwritesALaterOne(t *testing.T) {
	q := &orderQuerier{started: make(chan struct{}), release: make(chan struct{})}
	p := NewPool(q, nil)
	first := make(chan error, 1)
	go func() { first <- p.Reload(context.Background()) }()
	<-q.started // the first reload holds its read of the rows ("old")
	second := make(chan error, 1)
	go func() { second <- p.Reload(context.Background()) }() // reads "new"
	// Unserialized, the second reload stores "new" here and the first one
	// stores "old" after it; serialized, the second waits for the first.
	var secondErr error
	secondDone := false
	select {
	case secondErr = <-second:
		secondDone = true
	case <-time.After(300 * time.Millisecond):
	}
	close(q.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if !secondDone {
		secondErr = <-second
	}
	if secondErr != nil {
		t.Fatal(secondErr)
	}
	if got := p.Snapshot()[0].ModelFor(RoleEmbed).Model; got != "new" {
		t.Errorf("snapshot after both reloads names %q, want the later read \"new\" — the earlier read overwrote it", got)
	}
}

// TestReloadWaitsForTheSlotOnlyAsLongAsItsContext: PR #638 review. A reload
// waits for the one before it to finish, but not longer than its own
// context: a reload stalled in its database read held the mutex, and a
// follow-up reload of an admin write with its 10-s bound waited at Lock()
// past that bound (and through a shutdown's drain).
func TestReloadWaitsForTheSlotOnlyAsLongAsItsContext(t *testing.T) {
	q := &orderQuerier{started: make(chan struct{}), release: make(chan struct{})}
	p := NewPool(q, nil)
	first := make(chan error, 1)
	go func() { first <- p.Reload(context.Background()) }()
	<-q.started // the first reload is stalled in its read
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { second <- p.Reload(ctx) }()
	ended := false
	select {
	case err := <-second:
		ended = true
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the waiting reload = %v, want its context's deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the waiting reload outlived its context by 1.9 s: it waits for the slot without its context")
	}
	close(q.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if !ended {
		<-second
	}
}
