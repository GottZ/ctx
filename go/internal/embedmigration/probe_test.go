package embedmigration

// Review finding H1b: the endpoint probe embeds one text raw under the new
// name on the target and under the old name on the reference; one vector
// under both names (cosine from 0.999 on) is one model answering both.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
)

func probeVec(seed, n int) []float32 {
	v := make([]float32, n)
	for i := range v {
		v[i] = float32((i*seed*7919)%13) - 6
	}
	return v
}

func TestProbeEndpointTellsOneModelFromTwo(t *testing.T) {
	target := backends.Backend{Name: "spark-embed"}
	ref := backends.Backend{Name: "spark-embed"}
	noise := func(v []float32) []float32 { // the serving's numerical noise
		out := append([]float32(nil), v...)
		for i := range out {
			out[i] *= 1 + 0.003*float32(i%3-1)
		}
		return out
	}
	for _, c := range []struct {
		name     string
		embed    RawEmbedFunc
		distinct bool
		unknown  bool
		err      bool
	}{
		{"one model answers every name (with noise)", func(_ context.Context, _ backends.Backend, model, _ string) ([]float32, error) {
			if model == "new" {
				return noise(probeVec(1, 1024)), nil
			}
			return probeVec(1, 1024), nil
		}, false, true, false},
		{"two models, routed by name", func(_ context.Context, _ backends.Backend, model, _ string) ([]float32, error) {
			switch model {
			case "new":
				return probeVec(2, 1024), nil
			case "old":
				return probeVec(1, 1024), nil
			}
			return nil, &httpx.StatusError{Code: http.StatusNotFound}
		}, true, false, false},
		{"two lengths", func(_ context.Context, _ backends.Backend, model, _ string) ([]float32, error) {
			if model == "old" {
				return probeVec(1, 4096), nil
			}
			return probeVec(1, 1024), nil
		}, true, true, false},
		{"the old name refused with 404", func(_ context.Context, _ backends.Backend, model, _ string) ([]float32, error) {
			if model == "new" {
				return probeVec(2, 1024), nil
			}
			return nil, &httpx.StatusError{Code: http.StatusNotFound}
		}, true, false, false},
		{"the old name refused with 400 (llama.cpp router mode)", func(_ context.Context, _ backends.Backend, model, _ string) ([]float32, error) {
			if model == "new" {
				return probeVec(2, 1024), nil
			}
			return nil, &httpx.StatusError{Code: http.StatusBadRequest}
		}, true, false, false},
		// Review finding M3 (round 3): a refusal of the old name says the
		// endpoint routes by name only when it refuses a name nobody serves
		// as well; one that answers that name serves whatever is loaded, and
		// the refusal proved nothing about what it answers under the new one.
		{"the old name refused while a name nobody serves is answered", func(_ context.Context, _ backends.Backend, model, _ string) ([]float32, error) {
			if model == "old" {
				return nil, &httpx.StatusError{Code: http.StatusBadRequest}
			}
			return probeVec(1, 1024), nil
		}, false, true, false},
		{"the target does not answer", func(_ context.Context, _ backends.Backend, _, _ string) ([]float32, error) {
			return nil, errors.New("connection refused")
		}, false, false, true},
		// PR #638 review: a refused old name counts as routing only beside a
		// refusal of the name nobody serves; a 500 there shows nothing.
		{"the old name refused, the name nobody serves fails otherwise", func(_ context.Context, _ backends.Backend, model, _ string) ([]float32, error) {
			switch model {
			case "new":
				return probeVec(2, 1024), nil
			case "old":
				return nil, &httpx.StatusError{Code: http.StatusNotFound}
			}
			return nil, &httpx.StatusError{Code: http.StatusInternalServerError}
		}, false, false, true},
	} {
		p, err := ProbeEndpoint(context.Background(), target, "new", ref, "old", c.embed)
		if c.err {
			if err == nil {
				t.Errorf("%s: probe = %+v, want an error", c.name, p)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if p.Distinct != c.distinct || p.UnknownNameAnswered != c.unknown {
			t.Errorf("%s: distinct=%v unknown_name_answered=%v (%s), want %v / %v", c.name, p.Distinct, p.UnknownNameAnswered, p.Verdict, c.distinct, c.unknown)
		}
		if c.unknown && !strings.Contains(p.Warning, probeUnknownModel) {
			t.Errorf("%s: warning %q does not name the unknown model", c.name, p.Warning)
		}
	}
}

// TestProbeRefuseSameWeights: review finding M4. Without same_weights the
// target must tell the names apart; with it, one model under both names is
// required — shown by a vector comparison — and two models, or an old name
// refused, refuse. The answer records the declaration.
func TestProbeRefuseSameWeights(t *testing.T) {
	one, two := 0.9999, 0.5
	for _, c := range []struct {
		name        string
		p           EndpointProbe
		sameWeights bool
		want        error
	}{
		{"two models, plain", EndpointProbe{Cosine: &two, Distinct: true}, false, nil},
		{"one model, plain", EndpointProbe{Cosine: &one}, false, ErrEndpointServesOneModel},
		{"one model, same weights", EndpointProbe{Cosine: &one}, true, nil},
		{"two models, same weights", EndpointProbe{Cosine: &two, Distinct: true}, true, ErrEndpointNotSameWeights},
		{"two lengths, same weights", EndpointProbe{Distinct: true, ReferenceDims: 4096, TargetDims: 1024}, true, ErrEndpointNotSameWeights},
		{"old name refused, same weights", EndpointProbe{Distinct: true}, true, ErrEndpointNotSameWeights},
	} {
		p := c.p
		err := p.Refuse(c.sameWeights)
		if !errors.Is(err, c.want) || (c.want == nil && err != nil) {
			t.Errorf("%s: Refuse = %v, want %v", c.name, err, c.want)
		}
		if p.SameWeights != c.sameWeights {
			t.Errorf("%s: SameWeights = %v, want the declaration %v", c.name, p.SameWeights, c.sameWeights)
		}
	}
}

// TestProbedRowChangedResolvesEmbedNextLikeTheSelection: the rows that supply
// the migration's vectors are chosen by ModelFor(embed_next), which falls
// back to 'default'; the comparison under the lock resolved the key directly
// and called such a row changed every time (review of harrier wave 1c,
// finding 8).
func TestProbedRowChangedResolvesEmbedNextLikeTheSelection(t *testing.T) {
	row := backends.Backend{ID: "r", Name: "r", Host: "http://10.0.0.1:8081", Protocol: backends.ProtocolOpenAI,
		Roles:    []string{backends.RoleEmbed},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "new"}, "embed": {Model: "old"}}}
	p := &EndpointProbe{Target: "r", TargetID: "r", TargetHost: row.Host, TargetProtocol: string(row.Protocol),
		TargetModel: row.ModelFor(ModelMapKeyEmbedNext).Model, ReferenceModel: ProbeReferenceModel(&row, "old")}
	if why := p.ProbedRowChanged(&row, "old"); why != "" {
		t.Errorf("unchanged row resolving embed_next through default: changed = %q", why)
	}
	if why := ProbedRowsChanged(MigrationVectorRows([]backends.Backend{func() backends.Backend { b := row; b.Enabled = true; return b }()}, "new"), []*EndpointProbe{p}, "old"); why != "" {
		t.Errorf("ProbedRowsChanged = %q, want none", why)
	}
}
