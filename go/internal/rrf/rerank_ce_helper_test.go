package rrf

import (
	"context"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
)

// rerankCE is the cross-encoder call on a chain of one row b serving model
// "m" — the shape of the tests written against the one-row entry point.
func rerankCE(ctx context.Context, b backends.Backend, maxDocs int, blend float64, timeout time.Duration, q string, results []SearchResult, adm llm.Admission) ([]SearchResult, RerankWire, error) {
	b.ModelMap = map[string]backends.ModelSpec{"default": {Model: "m"}}
	out, tel, _, err := RerankCrossEncoderChain(ctx, []backends.Backend{b}, maxDocs, blend, timeout, q, results, adm, backends.SensInternal, "")
	return out, tel, err
}
