package dream

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/prompts"
)

// archiveCall puts the call context of one dream call into ctx while the
// call archive records (issues #677, #680): a fresh call id — stamped into
// the llmlog row as metadata.call_id, the bridge from an archive row to it
// —, the group of ctx (a decide series, a verdict pair, a retry series),
// the prompt identity, the prompt builder's inputs as the bench shims take
// them, the build's nonce ("" for a builder without one), the scopes whose
// content the prompt shows and the sensitivity of the call. A call the
// recorder would refuse gets its refusal in their place. Off, it returns
// ctx as it is and costs callarchive.Enabled's check.
func archiveCall(ctx context.Context, pipeline string, prompt prompts.Identity, inputs any,
	nonce string, scopes, blockIDs []string, required backends.Sensitivity, entry *llmlog.Entry,
) context.Context {
	if !callarchive.Enabled() {
		return ctx
	}
	c := callarchive.NewCall(pipeline)
	c.Group = callarchive.GroupFrom(ctx)
	c.PromptID, c.PromptVersion, c.PromptVariant = prompt.ID, prompt.Version, prompt.Variant
	if nonce != "" {
		c.Nonces = []string{nonce}
	}
	c.Scopes = archiveScopes(scopes...)
	c.BlockIDs = sortedSet(blockIDs...)
	c.Sensitivity = string(required)
	c.Own(ctx) // a request's caller, when a request makes the call (none today)
	// The recorder's admission before the inputs are marshalled (#698 point
	// F, as llm.archiveCall): a refused call copies nothing for a row nobody
	// writes, and its llmlog row carries no call id.
	if why := c.Refused(); why != 0 {
		return callarchive.WithRefusal(ctx, why)
	}
	c.Inputs = callarchive.MarshalInputs(inputs)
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

// The inputs of every dream builder carry its budget: the runes the rows of
// the call gave its pass (Router.promptBudget, #745), without which the same
// inputs would render another prompt. A row from before it, without the key,
// was rendered at the pipeline's ceiling.

// decideEvalInputs are the inputs of buildDecideEvalPrompt
// (BenchBuildDecideEvalPromptVariant at the ceiling).
type decideEvalInputs struct {
	Source    decideBlockInput `json:"source"`
	Candidate decideBlockInput `json:"candidate"`
	Budget    int              `json:"budget"`
}

// decideRecurrenceInputs are the inputs of buildRecurrencePromptWith and
// buildDecideRecurrencePrompt (BenchBuildDecideRecurrencePrompt at the
// ceiling).
// TargetText is the text the builder takes, cut where phase 1 reads it;
// TargetContent is the target whole where that cut took something (#698 point
// 17), so that every shown block is in the inputs whole.
type decideRecurrenceInputs struct {
	Source        decideBlockInput `json:"source"`
	TargetID      string           `json:"target_id"`
	TargetTitle   string           `json:"target_title"`
	TargetText    string           `json:"target_text"`
	TargetContent string           `json:"target_content,omitempty"`
	TitleSim      float64          `json:"title_sim"`
	Budget        int              `json:"budget"`
}

// recurrenceInputs are the inputs of a recurrence confirm of source and c.
func recurrenceInputs(source BlockInfo, c recurrenceCandidate, budget int) decideRecurrenceInputs {
	return decideRecurrenceInputs{Source: decideInput(source), TargetID: c.TargetID, TargetTitle: c.TargetTitle,
		TargetText: c.TargetText, TargetContent: c.TargetWhole, TitleSim: c.TitleSim, Budget: budget}
}

// evalInputs are the inputs of buildEvalPromptWith (BenchBuildEvalPrompt).
type evalInputs struct {
	Source     decideBlockInput   `json:"source"`
	Candidates []decideBlockInput `json:"candidates"`
	Budget     int                `json:"budget"`
}

func evalInputsOf(source BlockInfo, candidates []BlockInfo, budget int) evalInputs {
	in := evalInputs{Source: decideInput(source), Candidates: make([]decideBlockInput, len(candidates)), Budget: budget}
	for i, c := range candidates {
		in.Candidates[i] = decideInput(c)
	}
	return in
}

// evalScopes are the scopes of the source and every candidate.
func evalScopes(source BlockInfo, candidates []BlockInfo) []string {
	s := []string{source.Scope}
	for _, c := range candidates {
		s = append(s, c.Scope)
	}
	return s
}

// keywordInputs are the inputs of keywordPrompt (BenchBuildKeywordPrompt at
// the ceiling).
type keywordInputs struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Budget  int    `json:"budget"`
}

// temporalReviewInputs are the fields of the block temporalReviewPrompt reads
// (BenchBuildTemporalReviewPrompt at the ceiling).
type temporalReviewInputs struct {
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
	Budget    int       `json:"budget"`
}

// dailyInputs are the inputs of buildDailyPrompt and of the system prompt:
// dailySynthesisPromptFor(Language), or the variant an attempt's row
// picked. The language is not in the prompt identity: every language but
// German sends the English body, which names the language (#716).
type dailyInputs struct {
	Language    string                    `json:"language"`
	Date        string                    `json:"date"`
	Decisions   []dailyDecisionStat       `json:"decisions,omitempty"`
	DreamLinks  []dailyDreamLinkStat      `json:"dream_links,omitempty"`
	StructLinks []dailyStructuralLinkStat `json:"structural_links,omitempty"`
	NewBlocks   []dailyNewBlock           `json:"new_blocks,omitempty"`
	GuardQueue  *dailyGuardStat           `json:"guard_queue,omitempty"`
	Budget      int                       `json:"budget"`
}

// dailyReportOwner names the report's scope and the tenant it belongs to,
// read now, as the owner of the daily report's call while the archive
// records (#680): a day whose prompt shows no new block shows only the
// scope's counts, and nothing else ties the row to its tenant
// (callarchive.Call.Anchored; the writer checks that the scope still
// belongs to that tenant). The report calls it before its first read of
// the scope's data, so a scope that changes hands during the reads writes
// no row (#716). It reads whether the archive records or not:
// archive.record is hot, and a report whose call starts after it was
// switched on must not go without its anchor (one indexed read per report).
// A scope of no tenant, or a failed read, names the scope without a tenant:
// the call is not anchored and writes no row (callarchive.Call.Anchored),
// also on a day whose prompt shows new blocks. Those blocks anchor only
// their titles; the counts beside them were read for a tenant nobody named,
// and a scope that changed hands during the reads would give them, through
// the next owner's blocks, to the next owner (#716 round 3).
func dailyReportOwner(ctx context.Context, pool *pgxpool.Pool, scope string) context.Context {
	// Bounded: a slow read costs the report at most this, and then only
	// its archive row (the call goes on as it would without the archive).
	lctx, cancel := context.WithTimeout(ctx, dailyOwnerTimeout)
	defer cancel()
	var tenant string
	if err := pool.QueryRow(lctx, `SELECT tenant_id::text FROM context_tenant_scopes WHERE scope = $1`, scope).Scan(&tenant); err != nil {
		tenant = ""
		// A scope of no tenant is a state; a failed read loses a row the
		// archive would have kept (counted as skipped_tenant), so say why.
		if !errors.Is(err, pgx.ErrNoRows) && callarchive.Enabled() {
			slog.Warn("dream: the daily report's scope tenant could not be read; its call writes no archive row",
				"scope", scope, "error", err)
		}
	}
	return callarchive.WithOwner(ctx, callarchive.Owner{Tenant: tenant, HomeScope: scope})
}

// dailyOwnerTimeout bounds dailyReportOwner's read.
const dailyOwnerTimeout = 2 * time.Second

// dailyBlockIDs are the ids of the new blocks whose titles the daily prompt
// shows.
func dailyBlockIDs(blocks []dailyNewBlock) []string {
	ids := make([]string, len(blocks))
	for i, b := range blocks {
		ids[i] = b.ID
	}
	return ids
}

// dailyArchiveSensitivity is the sensitivity of a daily report's archive
// row: the chain's internal (E6) or, above it, the most sensitive title the
// prompt shows, each with the scope's floor — a zero value counts as
// credentials (backends.MaxSensitivity).
func dailyArchiveSensitivity(r *Router, scope string, blocks []dailyNewBlock) backends.Sensitivity {
	parts := []backends.Sensitivity{r.FloorSens(backends.SensInternal, scope)}
	for _, b := range blocks {
		parts = append(parts, r.FloorSens(b.Sensitivity, scope))
	}
	return backends.MaxSensitivity(parts...)
}

// guardVerdictInputs are the inputs of guardVerdictPrompt
// (BenchBuildGuardVerdictPrompt in the measured form). Whole says that the
// call showed both contents whole (#674); a row from before it, without the
// key, showed each up to guardVerdictContentCap, as a false one does.
type guardVerdictInputs struct {
	N      *guard.VerdictBlock `json:"n"`
	C      *guard.VerdictBlock `json:"c"`
	NFirst bool                `json:"n_first"`
	Whole  bool                `json:"whole"`
	Budget int                 `json:"budget"`
}
