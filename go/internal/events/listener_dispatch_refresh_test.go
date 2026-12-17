package events

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
)

// dispatchRefreshConfigs returns two valid configs that differ in
// dispatch.enabled only (on, off): the value refreshDispatchSettings carries
// into the dispatcher and Dispatcher.Snapshot shows.
func dispatchRefreshConfigs(t *testing.T) (on, off *config.Config) {
	t.Helper()
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password-123")
	cc, issues := config.FromEnv()
	if config.HasErrors(issues) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	a, b := *cc, *cc
	a.Dispatch.Enabled, b.Dispatch.Enabled = true, false
	return &a, &b
}

// waitRetryStopped waits until the retry loop of r has ended (after its
// context ended or its last try), so the test's seams are restored after the
// loop's last read of them.
func waitRetryStopped(t *testing.T, r *settingsRetry) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		running := r.running
		r.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the retry loop did not end")
}

const globalSettingsWrite = `{"entity":"context_settings","op":"UPDATE","scope":"_global"}`

// TestADispatchRefreshOfARetryStoresNoOlderSnapshotLast (issue #660, point
// 1): since #658 the retry loop of a failed settings reload refreshes the
// dispatch settings beside the NOTIFY handler. A retry that read the
// snapshot, then lost the CPU while the handler published a newer one and
// pushed it, stored the older dispatch.* values last — dispatch.enabled off
// while the snapshot said on, until the next settings write. One refresh runs
// at a time from its read to its store, so the one that stores last read the
// newest snapshot.
func TestADispatchRefreshOfARetryStoresNoOlderSnapshotLast(t *testing.T) {
	on, off := dispatchRefreshConfigs(t)
	st := config.NewStore(on)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	h := NewSettingsWriteHandler(nil, st, nil, nil)
	h.dispatcher = d

	defer func(prev func(context.Context, *pgxpool.Pool, *config.Store) error, base time.Duration, hook func(*SettingsWriteHandler)) {
		settingsReload, settingsRetryBase, dispatchRefreshReadHook = prev, base, hook
	}(settingsReload, settingsRetryBase, dispatchRefreshReadHook)
	settingsRetryBase = 10 * time.Millisecond
	newer := *on // the second write's snapshot: on again, as a new generation
	// The retry's try waits until the first write's handler returned, so its
	// own refresh (of the old snapshot) is the first one and the retry's the
	// second, however the goroutines are scheduled.
	firstHandled := make(chan struct{})
	var calls atomic.Int32
	settingsReload = func(_ context.Context, _ *pgxpool.Pool, got *config.Store) error {
		if got != st {
			return nil // another test's listener
		}
		switch calls.Add(1) {
		case 1:
			return errors.New("database hiccup") // the first write's reload
		case 2:
			<-firstHandled
			return st.Replace(off) // the retry: dispatch.enabled off
		default:
			return st.Replace(&newer) // the second write: on again
		}
	}
	read, release := make(chan struct{}), make(chan struct{})
	var refreshes atomic.Int32
	dispatchRefreshReadHook = func(got *SettingsWriteHandler) {
		if got != h {
			return
		}
		// The first refresh is the first write's own (old snapshot); the
		// second is the retry's: it read "off" and stops before its store.
		if refreshes.Add(1) == 2 {
			close(read)
			<-release
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer waitRetryStopped(t, &h.settingsRetry)
	defer cancel()

	if err := h.HandleNotification(ctx, &pgconn.Notification{Payload: globalSettingsWrite}, nil); err != nil {
		t.Fatal(err)
	}
	close(firstHandled)
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("the retry did not refresh the dispatch settings")
	}
	// The second write publishes "on" and refreshes while the retry holds
	// its read of "off".
	second := make(chan error, 1)
	go func() {
		second <- h.HandleNotification(ctx, &pgconn.Notification{Payload: globalSettingsWrite}, nil)
	}()
	select {
	case err := <-second: // not serialized: it stored "on" before the retry's store
		second <- err
	case <-time.After(300 * time.Millisecond): // serialized: it waits for the retry's store
	}
	close(release)
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second write's refresh did not end")
	}
	for end := time.Now().Add(200 * time.Millisecond); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if !d.Snapshot().Enabled {
			t.Fatal("dispatch.enabled is off in the dispatcher while the snapshot says on: the retry's refresh stored the older snapshot last")
		}
	}
	if !st.Snapshot().Dispatch.Enabled { //nolint:forbidigo // test reads the base generation it built
		t.Fatal("fixture: the newest snapshot should say on")
	}
}

// TestARetryThatSucceedsWhileAFailureIsPendingRefreshes (issue #660, point
// 2): a retry clears its pending mark and reloads; another write's reload
// fails meanwhile, marks a further round and refreshes the dispatch settings
// from the snapshot still active then. The retry's reload succeeds and
// publishes — and before, ran its refresh only on a later try that succeeded
// with nothing pending: a pause later, or never while the later tries fail.
// The dispatcher kept dispatch.enabled on while the published snapshot said
// off. A successful try refreshes; the pending mark only decides another
// round.
func TestARetryThatSucceedsWhileAFailureIsPendingRefreshes(t *testing.T) {
	on, off := dispatchRefreshConfigs(t)
	st := config.NewStore(on)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	h := NewSettingsWriteHandler(nil, st, nil, nil)
	h.dispatcher = d

	defer func(prev func(context.Context, *pgxpool.Pool, *config.Store) error, base time.Duration) {
		settingsReload, settingsRetryBase = prev, base
	}(settingsReload, settingsRetryBase)
	settingsRetryBase = 10 * time.Millisecond
	inTry, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	settingsReload = func(_ context.Context, _ *pgxpool.Pool, got *config.Store) error {
		if got != st {
			return nil // another test's listener
		}
		switch calls.Add(1) {
		case 1:
			return errors.New("database hiccup") // the first write's reload
		case 2: // the retry's first try: reads, waits, publishes "off"
			close(inTry)
			<-release
			return st.Replace(off)
		default: // the second write's reload, and every later try
			return errors.New("database still down")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer waitRetryStopped(t, &h.settingsRetry)
	defer cancel()

	if err := h.HandleNotification(ctx, &pgconn.Notification{Payload: globalSettingsWrite}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inTry:
	case <-time.After(5 * time.Second):
		t.Fatal("the retry did not start")
	}
	// The second write's reload fails while the try runs: a further round.
	if err := h.HandleNotification(ctx, &pgconn.Notification{Payload: globalSettingsWrite}, nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for d.Snapshot().Enabled && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if d.Snapshot().Enabled {
		t.Fatalf("dispatch.enabled still on in the dispatcher 2 s after the retry published off (%d reloads): its refresh waited for a try with nothing pending", calls.Load())
	}
}
