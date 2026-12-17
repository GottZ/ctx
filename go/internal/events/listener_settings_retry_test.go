package events

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
)

// TestSettingsReloadAfterARegisterWriteIsRetried (issue #651, point 14): a
// register write can move the serving pointer, and the settings reload it
// starts rebinds the cosine-scale values to the model that serves now. When
// that reload fails, the instance kept the old model's semantic floor and
// epsilon until the next settings write or reconnect. It is tried again with
// a growing pause until one succeeds.
func TestSettingsReloadAfterARegisterWriteIsRetried(t *testing.T) {
	var calls atomic.Int32
	defer func(prev func(context.Context, *pgxpool.Pool, *config.Store) error, base time.Duration) {
		settingsReload, settingsRetryBase = prev, base
	}(settingsReload, settingsRetryBase)
	settingsRetryBase = 10 * time.Millisecond
	// Only this handler's reloads count: a listener another test of the
	// package left running calls the same seam.
	st := config.NewStore(&config.Config{})
	settingsReload = func(_ context.Context, _ *pgxpool.Pool, got *config.Store) error {
		if got != st {
			return nil
		}
		if calls.Add(1) <= 2 {
			return errors.New("database hiccup")
		}
		return nil
	}
	h := NewSettingsWriteHandler(nil, st, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.HandleNotification(ctx, &pgconn.Notification{Payload: `{"entity":"context_embed_models","op":"UPDATE"}`}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("settings reloads after a failed one: %d, want 3 (the failed one, a failed retry, a successful retry)", n)
	}
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load(); n != 3 {
		t.Errorf("reloads after the successful retry: %d, want none past 3", n)
	}
}

// TestBlocktypesReloadAfterARestampIsRetried (issue #651, review L1 of point
// 11): the guard decides nothing on a block-type snapshot older than the
// rows' stamps, so a registry reload that failed held the guard until the
// next type NOTIFY. It is tried again like the settings reload.
func TestBlocktypesReloadAfterARestampIsRetried(t *testing.T) {
	var calls atomic.Int32
	defer func(prev func(context.Context, *blocktype.Registry, *pgxpool.Pool) error, base time.Duration) {
		blocktypesReload, settingsRetryBase = prev, base
	}(blocktypesReload, settingsRetryBase)
	settingsRetryBase = 10 * time.Millisecond
	reg := blocktype.NewRegistry()
	blocktypesReload = func(_ context.Context, got *blocktype.Registry, _ *pgxpool.Pool) error {
		if got != reg {
			return nil // another test's listener
		}
		if calls.Add(1) <= 2 {
			return errors.New("database hiccup")
		}
		return nil
	}
	h := NewSettingsWriteHandler(nil, config.NewStore(&config.Config{}), nil, reg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.HandleNotification(ctx, &pgconn.Notification{Payload: `{"entity":"context_block_types","op":"UPDATE","scope":"_global"}`}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("registry reloads after a failed one: %d, want 3", n)
	}
}
