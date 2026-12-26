package chat

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
)

// floorStage stages every update as staged.
type floorStage struct{ staged StagedWrite }

func (s floorStage) StageWrite(context.Context, StageLevel, string, string, string, []string, map[string]any) (*StagedWrite, string, error) {
	return nil, "not here", nil
}

func (s floorStage) StageUpdate(context.Context, StageLevel, string, *string, *string, *string, []string, map[string]any) (*StagedWrite, string, error) {
	w := s.staged
	return &w, "", nil
}

// TestUpdateCardTakesTheFloorOfTheTargetsScope (issue #750): the card of a
// staged ctx_update carries the target block's title, category and scope, so
// its level is the target's stored level raised to its scope's floor
// (Executor.WithFloor), and credentials when that floor cannot be read.
// Without a floor the stored level stands, as before.
func TestUpdateCardTakesTheFloorOfTheTargetsScope(t *testing.T) {
	stage := floorStage{staged: StagedWrite{Op: "update", Scope: "t:x", Title: "card", TargetSensitivity: string(backends.SensPublic)}}
	call := llm.ToolCall{ID: "u1", Type: "function", Function: llm.ToolCallFunction{Name: "ctx_update", Arguments: json.RawMessage(`{"id":"b1","title":"new"}`)}}
	var asked []string
	raise := func(_ context.Context, scopes []string) (func(backends.Sensitivity, string) backends.Sensitivity, error) {
		asked = scopes
		return func(s backends.Sensitivity, scope string) backends.Sensitivity {
			if scope == "t:x" {
				return backends.MaxSensitivity(s, backends.SensPersonal)
			}
			return s
		}, nil
	}
	unreadable := func(context.Context, []string) (func(backends.Sensitivity, string) backends.Sensitivity, error) {
		return nil, errors.New("floor row does not build")
	}
	for _, c := range []struct {
		name  string
		floor FloorFunc
		want  backends.Sensitivity
	}{
		{"no_floor", nil, backends.SensPublic},
		{"floor_of_the_scope", raise, backends.SensPersonal},
		{"floor_unreadable", unreadable, backends.SensCredentials},
	} {
		t.Run(c.name, func(t *testing.T) {
			ex := NewExecutor(nil, nil, 0).WithStage(stage).WithFloor(c.floor)
			out := ex.Run(context.Background(), "t:a", []string{"t:a"}, "", call)
			if !out.OK {
				t.Fatalf("outcome not OK: %s", out.Content)
			}
			if out.Sensitivity != c.want {
				t.Errorf("card level %s, want %s", out.Sensitivity, c.want)
			}
		})
	}
	if len(asked) != 1 || asked[0] != "t:x" {
		t.Errorf("the floor was asked for %v, want the target's scope [t:x]", asked)
	}
}
