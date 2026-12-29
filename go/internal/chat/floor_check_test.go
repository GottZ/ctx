package chat

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
)

// Issue #750, the owner's decision of 2026-12-21: CheckFloor counts the
// stored tool results a turn sends below today's floor of their scopes.
// The handler test TestWebChatStatusLineSignals runs it on the production
// path; this one pins the reading of each result form.
func TestCheckFloorCountsTheResultsSentBelowTodaysFloor(t *testing.T) {
	const (
		idA = "01900000-0000-7000-8000-00000000000a" // scope s1
		idB = "01900000-0000-7000-8000-00000000000b" // scope s2
		idC = "01900000-0000-7000-8000-00000000000c" // gone
		idD = "01900000-0000-7000-8000-00000000000d" // scope s0, no floor
		idE = "01900000-0000-7000-8000-00000000000e" // moved since to sx, a scope the session does not read
	)
	scopeOf := map[string]string{idA: "s1", idB: "s2", idD: "s0", idE: "sx"}
	var scopesErr error
	orig := blockScopes
	blockScopes = func(_ context.Context, _ *pgxpool.Pool, ids []string) (map[string]string, error) {
		if scopesErr != nil {
			return nil, scopesErr
		}
		out := map[string]string{}
		for _, id := range ids {
			if s, ok := scopeOf[id]; ok {
				out[id] = s
			}
		}
		return out, nil
	}
	t.Cleanup(func() { blockScopes = orig })

	floor := map[string]backends.Sensitivity{"s1": backends.SensInternal, "s2": backends.SensPersonal, "s3": backends.SensCredentials,
		"sx": backends.SensCredentials}
	apply := func(s backends.Sensitivity, scope string) backends.Sensitivity {
		if f, ok := floor[scope]; ok {
			return backends.MaxSensitivity(s, f)
		}
		return s
	}
	var floorErr error
	var asked []string
	ex := NewExecutor(nil, nil, 0).WithFloor(func(_ context.Context, scopes []string) (func(backends.Sensitivity, string) backends.Sensitivity, error) {
		asked = scopes
		if floorErr != nil {
			return nil, floorErr
		}
		return apply, nil
	})
	tool := func(content string) store.ChatMessage {
		return store.ChatMessage{Role: "tool", Content: content, Sensitivity: backends.SensPublic}
	}
	history := []store.ChatMessage{
		{Role: "user", Content: "q"},
		{Role: "assistant", Content: `{"id":"` + idA + `"}`},                     // not a tool result
		tool(`{"id":"` + idA + `","scope":"s1","content":"a"}`),                  // ctx_get
		tool(`{"error":"block not found"}`),                                      // an error shows no block
		tool(`{"staged":{"scope":"s3","title":"new"},"note":"n"}`),               // a staged ctx_store shows no block
		tool(`{"count":2,"blocks":[{"id":"` + idB + `"},{"id":"` + idC + `"}]}`), // ctx_search, one block gone
		tool(`{"count":1,"blocks":[{"id":"` + idD + `"}]}`),                      // no floor on s0
	}
	readScopes := []string{"s0", "s1", "s2", "s3"}

	for _, c := range []struct {
		name    string
		msgs    []store.ChatMessage
		route   backends.Sensitivity
		want    FloorCheck
		wantAsk []string
	}{
		{"route_public", history, backends.SensPublic,
			FloorCheck{State: FloorBelow, Results: 2, Floor: backends.SensCredentials, Route: backends.SensPublic, Scopes: []string{"s1", "s2", "s3"}},
			[]string{"s0", "s1", "s2", "s3"}},
		{"route_personal_only_the_gone_block_counts", history, backends.SensPersonal,
			FloorCheck{State: FloorBelow, Results: 1, Floor: backends.SensCredentials, Route: backends.SensPersonal, Scopes: []string{"s3"}}, nil},
		{"route_credentials", history, backends.SensCredentials,
			FloorCheck{State: FloorOK, Route: backends.SensCredentials}, nil},
		{"get_only_reads_its_scope_alone", history[:3], backends.SensPublic,
			FloorCheck{State: FloorBelow, Results: 1, Floor: backends.SensInternal, Route: backends.SensPublic, Scopes: []string{"s1"}},
			[]string{"s1"}},
		{"unreadable_result_takes_the_read_scopes", []store.ChatMessage{tool(`not json`)}, backends.SensPersonal,
			FloorCheck{State: FloorBelow, Results: 1, Floor: backends.SensCredentials, Route: backends.SensPersonal, Scopes: []string{"s3"}}, nil},
		{"no_block_no_read", history[:2], backends.SensPublic,
			FloorCheck{State: FloorOK, Route: backends.SensPublic}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			asked = nil
			got := ex.CheckFloor(context.Background(), c.msgs, readScopes, c.route)
			if got.State != c.want.State || got.Results != c.want.Results || got.Floor != c.want.Floor ||
				got.Route != c.want.Route || !slices.Equal(got.Scopes, c.want.Scopes) {
				t.Errorf("CheckFloor = %+v, want %+v", got, c.want)
			}
			slices.Sort(asked)
			if c.wantAsk != nil && !slices.Equal(asked, c.wantAsk) {
				t.Errorf("floor asked for %v, want %v", asked, c.wantAsk)
			}
			if c.name == "no_block_no_read" && asked != nil {
				t.Errorf("a history without a block read the floor for %v", asked)
			}
		})
	}
	for _, s := range history {
		if s.Role == "tool" && s.Sensitivity != backends.SensPublic {
			t.Fatalf("the check changed a stored level: %+v", s)
		}
	}

	// A block a stored result showed, moved since to a scope the session does
	// not read (by a key that writes both), counts as gone: it takes every
	// read scope. The check names no scope outside readScopes, in the
	// session detail, the WARN line or metadata.history_floor, and reads no
	// floor for one.
	t.Run("moved_out_of_the_read_scopes_counts_as_gone", func(t *testing.T) {
		moved := []store.ChatMessage{tool(`{"id":"` + idE + `","scope":"s1","content":"e"}`)}
		for _, c := range []struct {
			read    []string
			want    FloorCheck
			wantAsk []string
		}{
			{[]string{"s0"}, FloorCheck{State: FloorOK, Route: backends.SensPublic}, []string{"s0"}},
			{readScopes, FloorCheck{State: FloorBelow, Results: 1, Floor: backends.SensCredentials, Route: backends.SensPublic,
				Scopes: []string{"s1", "s2", "s3"}}, []string{"s0", "s1", "s2", "s3"}},
		} {
			asked = nil
			got := ex.CheckFloor(context.Background(), moved, c.read, backends.SensPublic)
			if got.State != c.want.State || got.Results != c.want.Results || got.Floor != c.want.Floor ||
				got.Route != c.want.Route || !slices.Equal(got.Scopes, c.want.Scopes) {
				t.Errorf("read scopes %v: CheckFloor = %+v, want %+v", c.read, got, c.want)
			}
			for _, s := range got.Scopes {
				if !slices.Contains(c.read, s) {
					t.Errorf("read scopes %v: the check names %q, a scope the session does not read", c.read, s)
				}
			}
			slices.Sort(asked)
			if !slices.Equal(asked, c.wantAsk) {
				t.Errorf("read scopes %v: floor asked for %v, want %v", c.read, asked, c.wantAsk)
			}
		}
	})

	t.Run("floor_unreadable", func(t *testing.T) {
		floorErr = errors.New("injected")
		defer func() { floorErr = nil }()
		if got := ex.CheckFloor(context.Background(), history, readScopes, backends.SensPublic); got.State != FloorUnreadable {
			t.Errorf("CheckFloor with the floor unreadable = %+v, want unreadable", got)
		}
	})
	t.Run("scopes_unreadable", func(t *testing.T) {
		scopesErr = errors.New("injected")
		defer func() { scopesErr = nil }()
		if got := ex.CheckFloor(context.Background(), history, readScopes, backends.SensPublic); got.State != FloorUnreadable {
			t.Errorf("CheckFloor with the scopes unreadable = %+v, want unreadable", got)
		}
	})
	t.Run("no_floor", func(t *testing.T) {
		if got := NewExecutor(nil, nil, 0).CheckFloor(context.Background(), history, readScopes, backends.SensPublic); got.State != FloorOK {
			t.Errorf("CheckFloor without a floor = %+v, want ok", got)
		}
	})
}
