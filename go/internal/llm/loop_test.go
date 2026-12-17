package llm

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/httpx"
)

// A row that answers 508 (the request is circular there) is passed by: the
// walk goes on to the next row, and the row is not reported.
func TestChatChainViaGoesOnAfterALoop(t *testing.T) {
	chain := []backends.Backend{
		chatRow("peer", 80, backends.ProviderCtx, backends.LocalityLAN),
		chatRow("own", 70, backends.ProviderLlamaCpp, backends.LocalityLocal),
	}
	reported := map[string]backends.ErrClass{}
	report := func(id string, c backends.ErrClass, _ time.Duration) { reported[id] = c }
	call := func(_ context.Context, b backends.Backend, _, _ string, _ Options, _ time.Duration) (*ChatResponse, error) {
		if b.Name == "peer" {
			return nil, &httpx.StatusError{Code: 508, Body: `{"error":{"type":"server_error","code":"federation_loop","message":"m"}}`}
		}
		return &ChatResponse{}, nil
	}
	adm := Admission{Admitter: passThrough(t), Class: dispatch.ClassInteractive}
	_, served, attempts, err := ChatChainVia(context.Background(), call, chain, "chat", "s", "u", Options{}, time.Minute, report, adm)
	if err != nil || served == nil || served.Name != "own" {
		t.Fatalf("served %v, err %v — want own after the loop", served, err)
	}
	if len(attempts) != 2 || attempts[0].Class != "loop" {
		t.Fatalf("attempts %+v, want [loop, ok]", attempts)
	}
	if c, ok := reported["peer"]; ok {
		t.Fatalf("the looping row was reported as %s", c)
	}
}

// A 508 of a row that is no ctx row and names no federation code is no
// loop: an unknown 5xx (gateway) as before F-W10 — the walk goes on, and the
// row is reported, so the pool cools it.
func TestChatChainViaReportsAForeign508(t *testing.T) {
	chain := []backends.Backend{
		chatRow("engine", 80, backends.ProviderLlamaCpp, backends.LocalityLAN),
		chatRow("own", 70, backends.ProviderLlamaCpp, backends.LocalityLocal),
	}
	reported := map[string]backends.ErrClass{}
	report := func(id string, c backends.ErrClass, _ time.Duration) { reported[id] = c }
	call := func(_ context.Context, b backends.Backend, _, _ string, _ Options, _ time.Duration) (*ChatResponse, error) {
		if b.Name == "engine" {
			return nil, &httpx.StatusError{Code: 508, Body: "<html>508 Resource Limit Is Reached</html>"}
		}
		return &ChatResponse{}, nil
	}
	adm := Admission{Admitter: passThrough(t), Class: dispatch.ClassInteractive}
	_, served, attempts, err := ChatChainVia(context.Background(), call, chain, "chat", "s", "u", Options{}, time.Minute, report, adm)
	if err != nil || served == nil || served.Name != "own" {
		t.Fatalf("served %v, err %v — want own after the engine's 508", served, err)
	}
	if len(attempts) != 2 || attempts[0].Class != backends.ClassGateway.String() {
		t.Fatalf("attempts %+v, want [gateway, ok]", attempts)
	}
	if c, ok := reported["engine"]; !ok || c != backends.ClassGateway {
		t.Fatalf("the engine answering 508 was reported as %v (reported %v), want gateway", c, ok)
	}
}
