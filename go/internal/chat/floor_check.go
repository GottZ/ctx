package chat

import (
	"context"
	"log/slog"
	"slices"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
)

// The states of a FloorCheck.
const (
	FloorOK         = "ok"
	FloorBelow      = "below"
	FloorUnreadable = "unreadable"
)

// FloorCheck reads a session's stored tool results against today's
// sensitivity floor (issue #750, the owner's decision of 2026-12-21: the
// user may go on, a status line at the input warns, no dialog, no block).
// A tool result keeps the level it was stored with, and the session sends
// its history at max(request, session high-water mark); a floor set later
// does not reach that history. The check counts the results whose blocks'
// scopes have a floor today above that level, Route: the results the next
// turn sends to a backend below their floor. It changes nothing stored.
type FloorCheck struct {
	State string `json:"state"`
	// Results is the number of stored tool results the next turn sends
	// below today's floor of their scopes, Floor the highest such floor,
	// Scopes the scopes whose floor is above Route (only scopes the session
	// reads, CheckFloor).
	Results int                  `json:"results,omitempty"`
	Floor   backends.Sensitivity `json:"floor,omitempty"`
	Route   backends.Sensitivity `json:"route"`
	Scopes  []string             `json:"scopes,omitempty"`
}

// blockScopes is the read of the scopes of a check's blocks (a seam for
// the unit tests; store.BlockScopes).
var blockScopes = store.BlockScopes

// CheckFloor is the FloorCheck of msgs, a session's stored messages, for a
// turn that sends them at route. The scopes of a result are those the
// blocks it shows (toolResultBlocks, the call archive's reading) are in
// today; a block that is gone, a block that is today in a scope outside
// readScopes (moved since), or a result whose blocks cannot be read from
// it, takes every one of readScopes, the session's, from which every tool
// reads. So the check names no scope and reads no floor outside readScopes.
// The floor is the executor's (WithFloor), the one a new tool result is
// raised to; without one the check is ok. A floor or a scope that cannot
// be read is FloorUnreadable.
func (ex *Executor) CheckFloor(ctx context.Context, msgs []store.ChatMessage, readScopes []string, route backends.Sensitivity) FloorCheck {
	check := FloorCheck{State: FloorOK, Route: route}
	if ex.floor == nil {
		return check
	}
	results, ids := showingBlocks(msgs)
	if len(results) == 0 {
		return check
	}
	scopeOf, err := blockScopes(ctx, ex.pool, ids)
	if err != nil {
		slog.Warn("chat: the scopes of a session's stored tool results could not be read", "error", err)
		return FloorCheck{State: FloorUnreadable, Route: route}
	}
	// A block is placed only in a scope the session reads. One moved since
	// to a scope the session does not read counts as gone and takes every
	// read scope, so neither that scope's name nor its floor reaches the
	// check, its log line or a turn's llmlog rows (finding L1 of the check
	// of #789).
	read := make(map[string]bool, len(readScopes))
	for _, s := range readScopes {
		read[s] = true
	}
	for id, s := range scopeOf {
		if !read[s] {
			delete(scopeOf, id)
		}
	}
	// The floor is read for the scopes the results show, and for the read
	// scopes only when a result names a block it cannot place.
	var scopes []string
	seen := map[string]bool{}
	for _, r := range results {
		for _, s := range r.scopes(scopeOf, readScopes) {
			if !seen[s] {
				seen[s] = true
				scopes = append(scopes, s)
			}
		}
	}
	apply, err := ex.floor(ctx, scopes)
	if err != nil {
		return FloorCheck{State: FloorUnreadable, Route: route}
	}
	for _, r := range results {
		if check.count(r.scopes(scopeOf, readScopes), apply) {
			check.Results++
		}
	}
	if check.Results > 0 {
		check.State = FloorBelow
		slices.Sort(check.Scopes)
	}
	return check
}

// MayBeBelow reports whether a history of a session that reads readScopes can
// hold a result CheckFloor finds below its floor, or finds the floor
// unreadable: one of readScopes has a floor above route, or their floor cannot
// be read. False means that CheckFloor is ok over every history (a result takes
// a scope of readScopes and no other), so a caller that has not read the
// history need not.
func (ex *Executor) MayBeBelow(ctx context.Context, readScopes []string, route backends.Sensitivity) bool {
	if ex.floor == nil {
		return false
	}
	apply, err := ex.floor(ctx, readScopes)
	if err != nil {
		return true
	}
	check := FloorCheck{Route: route}
	return check.count(readScopes, apply)
}

// count notes the scopes among of whose floor (apply) is above the check's
// Route, and reports whether there is one.
func (c *FloorCheck) count(of []string, apply func(backends.Sensitivity, string) backends.Sensitivity) bool {
	hit := false
	for _, s := range of {
		f := apply(backends.SensPublic, s)
		if f.Rank() <= c.Route.Rank() {
			continue
		}
		hit = true
		if c.Floor == "" || f.Rank() > c.Floor.Rank() {
			c.Floor = f
		}
		if !slices.Contains(c.Scopes, s) {
			c.Scopes = append(c.Scopes, s)
		}
	}
	return hit
}

// floorResult is a stored tool result that shows blocks: their ids, or
// unknown when the result does not say which.
type floorResult struct {
	ids     []string
	unknown bool
}

// showingBlocks are the tool results among msgs that show blocks (an error
// and a staged ctx_store show none), and the ids of those blocks, each once.
func showingBlocks(msgs []store.ChatMessage) ([]floorResult, []string) {
	var results []floorResult
	var ids []string
	seen := map[string]bool{}
	for _, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		got, known := toolResultBlocks(m.Content)
		if known && len(got) == 0 {
			continue
		}
		results = append(results, floorResult{ids: got, unknown: !known})
		for _, id := range got {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return results, ids
}

// scopes are the scopes of r: those its blocks are in today (scopeOf, the
// blocks placed in readScopes), and every one of readScopes when one of
// them is not placed.
func (r floorResult) scopes(scopeOf map[string]string, readScopes []string) []string {
	var of []string
	missing := r.unknown
	for _, id := range r.ids {
		if s, found := scopeOf[id]; found {
			of = append(of, s)
		} else {
			missing = true
		}
	}
	if missing {
		of = append(of, readScopes...)
	}
	return of
}

// historyFloorKey carries a turn's FloorCheck that is not ok to its stream
// runs, for their llmlog rows (recordLLM).
type historyFloorKey struct{}

func withHistoryFloor(ctx context.Context, fc *FloorCheck) context.Context {
	return context.WithValue(ctx, historyFloorKey{}, fc)
}

func historyFloorFrom(ctx context.Context) *FloorCheck {
	fc, _ := ctx.Value(historyFloorKey{}).(*FloorCheck)
	return fc
}
