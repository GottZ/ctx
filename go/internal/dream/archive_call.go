package dream

import (
	"context"
	"slices"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/prompts"
)

// archiveCall puts the call context of one decide-family call into ctx
// while the call archive records (issue #677): a fresh call id — stamped
// into the llmlog row as metadata.call_id, the bridge from an archive row to
// it —, the group of ctx (a decide series, a verdict pair), the prompt
// identity, the prompt builder's inputs as the bench shims take them, the
// build's nonce, the scopes whose content the prompt shows and the
// sensitivity the chain resolves at. Off, it returns ctx as it is and costs
// one atomic load.
func archiveCall(ctx context.Context, pipeline string, prompt prompts.Identity, inputs any,
	nonce string, scopes, blockIDs []string, required backends.Sensitivity, entry *llmlog.Entry,
) context.Context {
	if !callarchive.Enabled() {
		return ctx
	}
	c := callarchive.NewCall(pipeline)
	c.Group = callarchive.GroupFrom(ctx)
	c.PromptID, c.PromptVersion, c.PromptVariant = prompt.ID, prompt.Version, prompt.Variant
	c.Inputs = callarchive.MarshalInputs(inputs)
	c.Nonces = []string{nonce}
	c.Scopes = archiveScopes(scopes...)
	c.BlockIDs = sortedSet(blockIDs...)
	c.Sensitivity = string(required)
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["call_id"] = c.ID
	return callarchive.WithCall(ctx, c)
}

// archiveSeries opens a group (a decide series, a verdict pair) for the
// calls made under the returned context while the archive records.
func archiveSeries(ctx context.Context) context.Context {
	if !callarchive.Enabled() {
		return ctx
	}
	return callarchive.WithGroup(ctx, callarchive.NewID())
}

// archiveScopes is the sorted set of the non-empty scopes.
func archiveScopes(scopes ...string) []string { return sortedSet(scopes...) }

// sortedSet is the sorted set of the non-empty strings.
func sortedSet(xs ...string) []string {
	out := make([]string, 0, len(xs))
	for _, s := range xs {
		if s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// verdictBlockIDs are the ids of every block a verdict prompt shows text or
// a title of: N, C, their neighbours and their linked blocks.
func verdictBlockIDs(n, c *guard.VerdictBlock) []string {
	var ids []string
	for _, b := range []*guard.VerdictBlock{n, c} {
		ids = append(ids, b.ID)
		for _, nb := range b.Neighbours {
			ids = append(ids, nb.ID)
		}
		for _, l := range b.Links {
			ids = append(ids, l.OtherID)
		}
	}
	return ids
}

// verdictScopes are the scopes of every block a verdict prompt shows text or
// a title of: N, C, their neighbours, and the linked blocks (in the block's
// own scope: the verdict reads links within it only, guard.LoadVerdictBlocks).
func verdictScopes(n, c *guard.VerdictBlock) []string {
	var s []string
	for _, b := range []*guard.VerdictBlock{n, c} {
		s = append(s, b.Scope)
		for _, nb := range b.Neighbours {
			s = append(s, nb.Scope)
		}
	}
	return s
}

// decideBlockInput is a BlockInfo as the decide builders read it
// (buildDecideEvalPrompt, buildDecideRecurrencePrompt), without the vector
// and the dream state they do not read.
type decideBlockInput struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Category    string    `json:"category"`
	Content     string    `json:"content"`
	Scope       string    `json:"scope"`
	Sensitivity string    `json:"sensitivity"`
	UpdatedAt   time.Time `json:"updated_at"`
	CreatedAt   time.Time `json:"created_at"`
}

func decideInput(b BlockInfo) decideBlockInput {
	return decideBlockInput{ID: b.ID, Title: b.Title, Category: b.Category, Content: b.Content,
		Scope: b.Scope, Sensitivity: string(b.Sensitivity), UpdatedAt: b.UpdatedAt, CreatedAt: b.CreatedAt}
}

// decideEvalInputs are the inputs of BenchBuildDecideEvalPromptVariant.
type decideEvalInputs struct {
	Source    decideBlockInput `json:"source"`
	Candidate decideBlockInput `json:"candidate"`
}

// decideRecurrenceInputs are the inputs of BenchBuildDecideRecurrencePrompt.
type decideRecurrenceInputs struct {
	Source      decideBlockInput `json:"source"`
	TargetID    string           `json:"target_id"`
	TargetTitle string           `json:"target_title"`
	TargetText  string           `json:"target_text"`
	TitleSim    float64          `json:"title_sim"`
}

// guardVerdictInputs are the inputs of BenchBuildGuardVerdictUser.
type guardVerdictInputs struct {
	N      *guard.VerdictBlock `json:"n"`
	C      *guard.VerdictBlock `json:"c"`
	NFirst bool                `json:"n_first"`
}
