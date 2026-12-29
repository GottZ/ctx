package llm

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/dispatch"
)

// TestAChainAttemptCarriesTheSentModel (#708): the attempt a row whose
// extra_body sets model gets, and what the call archive keeps of it, name the
// model the request asks for, not the model_map's.
func TestAChainAttemptCarriesTheSentModel(t *testing.T) {
	row := func(extra map[string]any) []backends.Backend {
		return []backends.Backend{{ID: "b", Name: "b", Host: "http://h", Protocol: backends.ProtocolOpenAI, Enabled: true,
			Trust: backends.TrustFull, ModelMap: map[string]backends.ModelSpec{"default": {Model: "mapped"}}, ExtraBody: extra}}
	}
	for want, chain := range map[string][]backends.Backend{"sent": row(map[string]any{"model": "sent"}), "mapped": row(nil)} {
		var called, archived string
		ctx := callarchive.WithCall(testPrincipalCtx(), &callarchive.Call{})
		_, _, _, err := ChatChainVia(ctx, func(ctx context.Context, b backends.Backend, _, _ string, _ Options, _ time.Duration) (*ChatResponse, error) {
			called = b.Model
			if att := callarchive.AttemptFrom(ctx); att != nil {
				archived = att.Model
			}
			return &ChatResponse{}, nil
		}, chain, backends.RoleChat, "s", "u", Options{}, time.Minute, nil, testAdmission(t, dispatch.ClassInteractive))
		if err != nil {
			t.Fatal(err)
		}
		if called != want || archived != want {
			t.Errorf("the attempt asks for %q and is archived as %q, want %q", called, archived, want)
		}
	}
}
