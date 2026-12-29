package dream

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/prompts"
)

// countedInputs counts how often the archive marshals a call's inputs.
type countedInputs struct{ n *int }

func (c countedInputs) MarshalJSON() ([]byte, error) {
	*c.n++
	return []byte(`{"title":"x"}`), nil
}

// TestDreamArchiveCallAsksBeforeItMarshals (#698 point F): as llm's
// TestArchiveCallAsksBeforeItMarshals, for the dream sites.
func TestDreamArchiveCallAsksBeforeItMarshals(t *testing.T) {
	archiveOn(t)
	t.Cleanup(func() { callarchive.SetSiteCheck(nil) })
	n := 0
	answer := callarchive.RefusedBudget
	callarchive.SetSiteCheck(func(string, string, string, []string, bool) callarchive.Refusal { return answer })
	do := func() (context.Context, *llmlog.Entry) {
		e := &llmlog.Entry{}
		return archiveCall(context.Background(), "dream-eval", prompts.Identity{}, countedInputs{&n}, "",
			[]string{"s1"}, []string{uuidA}, backends.SensInternal, e), e
	}
	ctx, e := do()
	if callarchive.CallFrom(ctx) != nil || callarchive.RefusalFrom(ctx) != callarchive.RefusedBudget || n != 0 || e.Metadata["call_id"] != nil {
		t.Errorf("refused: call %v, refusal %d, %d marshals, call_id %v; want none, the reason, none, none",
			callarchive.CallFrom(ctx), callarchive.RefusalFrom(ctx), n, e.Metadata["call_id"])
	}
	answer = 0
	ctx, e = do()
	if c := callarchive.CallFrom(ctx); c == nil || string(c.Inputs) != `{"title":"x"}` || n != 1 || e.Metadata["call_id"] != c.ID {
		t.Errorf("admitted: call %+v, %d marshals, call_id %v; want the call with its inputs, marshalled once", c, n, e.Metadata["call_id"])
	}
}
