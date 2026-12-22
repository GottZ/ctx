package llm

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/prompts"
)

// countedInputs counts how often the archive marshals a call's inputs.
type countedInputs struct{ n *int }

func (c countedInputs) MarshalJSON() ([]byte, error) {
	*c.n++
	return []byte(`{"q":"x"}`), nil
}

// TestArchiveCallAsksBeforeItMarshals (#698 point F): a chain call the
// recorder would refuse marshals no input, carries its refusal for the
// recorder to count and gives its llmlog row no call id; an admitted one is
// marshalled once.
func TestArchiveCallAsksBeforeItMarshals(t *testing.T) {
	t.Cleanup(func() {
		callarchive.SetEnabled(nil)
		callarchive.SetSiteCheck(nil)
	})
	callarchive.SetEnabled(func() bool { return true })
	n := 0
	answer := callarchive.RefusedTenant
	callarchive.SetSiteCheck(func(string, string, string, []string, bool) callarchive.Refusal { return answer })
	ctx := callarchive.WithOwner(context.Background(), callarchive.Owner{Tenant: "t-1", HomeScope: "home"})
	do := func() (context.Context, string) {
		return archiveCall(ctx, &Archive{Inputs: countedInputs{&n}}, "query-translate", prompts.Identity{}, nil, backends.SensInternal, "key-1")
	}
	got, id := do()
	if id != "" || callarchive.CallFrom(got) != nil || callarchive.RefusalFrom(got) != callarchive.RefusedTenant || n != 0 {
		t.Errorf("refused: id %q, call %v, refusal %d, %d marshals; want none, none, the reason, none",
			id, callarchive.CallFrom(got), callarchive.RefusalFrom(got), n)
	}
	answer = 0
	got, id = do()
	if c := callarchive.CallFrom(got); c == nil || c.ID != id || string(c.Inputs) != `{"q":"x"}` || n != 1 {
		t.Errorf("admitted: call %+v id %q, %d marshals; want the call with its inputs, marshalled once", c, id, n)
	}
}
