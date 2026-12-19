package chat

import (
	"context"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/rrf"
)

// rerankCE is the cross-encoder call on a chain of one row b serving model
// "m".
func rerankCE(ctx context.Context, b backends.Backend, maxDocs int, blend float64, timeout time.Duration, q string, results []rrf.SearchResult, adm llm.Admission) ([]rrf.SearchResult, rrf.RerankWire, error) {
	b.ModelMap = map[string]backends.ModelSpec{"default": {Model: "m"}}
	out, tel, _, err := rrf.RerankCrossEncoderChain(ctx, []backends.Backend{b}, maxDocs, blend, timeout, q, results, adm, backends.SensInternal, "")
	return out, tel, err
}
