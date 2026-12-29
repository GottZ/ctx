package dream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
)

// The guard verdict (guard.verdict=llm, user decision 2026-12-16: "die
// entscheidung sollte also final ein llm treffen"): a block the guard batch
// flagged is compared with its nearest candidates by a language model that
// sees what a person would have to look up — type, category, tags, time,
// origin, links and the near blocks of the circle — and the verdict is final.
//
// Measured before it was built (.project/plan-harrier-2026-12-16/GUARD-LLM.md):
// Qwen4-35B-A3B with this prompt, thinking on, both orders, on 638 held-out
// read pairs. The rule here is the one fixed before that run:
//   - the shortcut (guard.VerdictShortcut) archives what the text alone proves;
//   - the model is asked with N first; only when it would archive (A or B) is
//     it asked again with C first, and N is archived only when both orders
//     say so — the second order is the pass that resolves doubt, and a doubt
//     it does not resolve keeps both blocks;
//   - otherwise the class decides the link (update, conflict) or nothing
//     (overlap, distinct). Marking C as superseded is NOT done: on the
//     development set the model called three unmarked contradictions an
//     update (1.5 % of the pairs where C holds something N lacks), above the
//     1 % fixed in advance, so an update is linked and both stay.
//
// The answer is read at the letter after the thinking (llm.DecideThinkingOptions).
// Only an answer in the measured form archives: after thinking, from logprobs,
// both orders from one row and model (eligible, archiveDecision). A row that
// does not think, or a wire without logprobs, can link and keep but never
// archive; measured, such a row found half the duplicates anyway.
//
// The measurement showed at most guardVerdictContentCap runes of a content.
// Until issue #674 that was a limit: a longer N was cut, and a cut N is never
// archived, so long duplicates stayed for good. Now the window of the row
// that answers is the limit: a longer N is shown whole, with C whole, on a row
// whose declared window holds the pair (verdictWholeRows), and archived only
// when, besides both orders, every value of N stands in C
// (guard.VerdictValuesMissing). For an N within the measured length nothing
// of this applies.

// guardVerdictSystemPrompt is the measured prompt (GUARD-LLM.md §1.2, "P6"),
// byte for byte, with the thinking instruction the measurement appended.
const guardVerdictSystemPrompt = `Du bist der Dubletten-Prüfer einer Wissensdatenbank. Ein NEUER Block (N) wurde geschrieben; ein vorhandener Block, der KANDIDAT (C), ist ihm inhaltlich ähnlich. Entscheide, wie N sich zu C verhält.

Zu jedem Block siehst du Bezüge: Typ, Kategorie, Tags, Anlagezeitpunkt, Herkunft (Quelle, Art, Sitzung, Belegdatum), Verknüpfungen zu anderen Blöcken und weitere ähnliche Blöcke im Bestand. Nutze sie. Zwei Protokolle verschiedener Sitzungen, Tage, Releases oder Messungen sind verschieden, auch wenn sie gleich gebaut sind; eine Serie gleichartiger Blöcke spricht für verschieden; dieselbe Sitzung und ein späterer Zeitpunkt können für eine Fortschreibung sprechen.

Klassen, aus Sicht von N:
A = gleich: N und C enthalten im Wesentlichen dieselbe Information (Umformulierung, Kürzung ohne Verlust, Übersetzung, andere Formatierung, belanglose Abweichungen).
B = enthalten: N fügt C nichts Wesentliches hinzu; C enthält alles Wesentliche von N und darüber hinaus mehr.
C = fortschreibung: N ist erkennbar die neuere oder umfassendere Fassung desselben Gegenstands; N übernimmt, was aus C weiter gilt, und ergänzt Neues oder aktualisiert Werte.
D = überschneidend: derselbe Gegenstand, aber BEIDE enthalten Wesentliches, das dem anderen fehlt.
E = widersprüchlich: dieselbe Sache, aber eine wesentliche Aussage widerspricht sich (Zahl, Entscheidung, Status, Ursache), ohne dass sich einer erkennbar als neuere Fassung des anderen ausweist.
F = verschieden: eigenständige Inhalte, auch bei gleichem Thema, Projekt oder Aufbau.

Bei A und B wird N archiviert. Wähle A oder B nur, wenn JEDE wesentliche Aussage von N — jeder Wert, jede Entscheidung, jeder Name, jedes bedeutsame Datum — auch in C steht. Eine einzige zusätzliche oder abweichende Tatsache in N schließt A und B aus. Ist der Inhalt von N gekürzt dargestellt, wähle weder A noch B.

Antworte mit genau einem Buchstaben: A, B, C, D, E oder F.

Überlege zuerst im Denkteil: Liste knapp die wesentlichen Aussagen von N, die in C fehlen oder dort anders stehen, und umgekehrt; prüfe die Bezüge. Deine sichtbare Antwort besteht danach ausschließlich aus dem einen Buchstaben.`

// promptGuardVerdict is the identity of the verdict prompt.
var promptGuardVerdict = prompts.Register("dream.guardVerdictSystemPrompt", "2026-12-16", "github.com/GottZ/ctx/internal/dream")

// GuardVerdictPipeline is the llmlog pipeline and thinking caller of the verdict.
const GuardVerdictPipeline = "guard-verdict"

// guardVerdictLabels are the answer letters in prompt order; the map names them.
var (
	guardVerdictLabels = []string{"A", "B", "C", "D", "E", "F"}
	guardVerdictCodes  = map[string]string{
		"A": guard.VerdictSame, "B": guard.VerdictContained, "C": guard.VerdictUpdate,
		"D": guard.VerdictOverlap, "E": guard.VerdictConflict, "F": guard.VerdictDistinct,
	}
)

const (
	// guardVerdictArchive is the archive threshold on P(A)+P(B) of an answer
	// after thinking: the model's majority. Thinking answers put ≥ 0.99 on one
	// letter in all 592 development calls, so the value only decides ties.
	guardVerdictArchive = 0.5
	// guardVerdictContentCap is the most runes of a content the measurement
	// showed (6 000 characters), and what the prompt shows of each unless it
	// is asked for the pair whole; a cut N is never archived (the prompt says
	// so, and eligible refuses it). It is no limit on the archive: an N over
	// it is shown whole where a row's window holds the pair, and then needs
	// the values check as well (verdictCallOf, judgePair).
	guardVerdictContentCap = 6000
	// guardVerdictMaxTokens bounds the thinking and the letter (measured
	// maximum 4 955 tokens; up to 6 000 runes a side it does not grow with
	// the pair's length).
	guardVerdictMaxTokens = 6000
	// guardVerdictNeighbours is how many near blocks per side the prompt shows.
	guardVerdictNeighbours = 3
	// guardVerdictRetryPause is the base pause of a block without a readable
	// verdict, doubled with every attempt (guard.DeferVerdict).
	guardVerdictRetryPause = 15 * time.Minute
	// guardVerdictStalePause is the base pause after a stale write (the pair
	// changed while it was judged): short, but counted like any attempt, so a
	// pair that keeps changing waits longer each time and is left alone after
	// guard.VerdictAttemptsMax attempts (review B6 of #635, round 2).
	guardVerdictStalePause = 2 * time.Minute
	// guardVerdictTimeout bounds one call.
	guardVerdictTimeout = 5 * time.Minute
	// guardVerdictWholeTries is after how many tries of its block, counted
	// attempts and waits together, a long pair is no longer held for the rows
	// that can show it whole, and is asked in the measured form: half of what
	// a block gets, about three days with the doubling pause. The wait for a
	// row that holds the measured form has no such end (errVerdictNoWindow)
	// and is none of these tries.
	guardVerdictWholeTries = guard.VerdictAttemptsMax / 2
	// guardVerdictPreemptPause is the fixed pause after a call the
	// dispatcher preempted for interactive work (guard.PreemptVerdict, issue
	// #673): two passes, so a block that keeps being preempted lets the
	// blocks behind it go first, never longer — the block is not at fault.
	guardVerdictPreemptPause = 2 * time.Minute
)

// GuardVerdictOptions are the pass's settings (guard.verdict_*,
// guard.ef_search, guard.exact_max_candidates: a scope of at most that many
// live blocks is searched exactly for candidates).
type GuardVerdictOptions struct {
	Batch, Candidates, EfSearch, ExactMaxCandidates int
	// Gap, when set, is asked before each block whether the pass may go on
	// (issue #673): the scheduler waits there for a gap in interactive demand
	// where the dispatcher does not hold background calls at their targets.
	// false ends the pass; the blocks it did not reach stay as they were. The
	// pick answers its deferred blocks last (#675), so a Gap that ends passes
	// under load leaves them out: the scheduler's answers false only for the
	// key switched off and for a shutdown.
	Gap func(context.Context) bool
}

// GuardVerdictStats count one pass. Preempted counts the blocks whose call
// the dispatcher took for interactive work; they are among Deferred. Kept
// counts every block written without an archive, a block none of whose
// pairs could be asked included (guard.ApplyVerdict leaves it to a person,
// a WARN line names it).
type GuardVerdictStats struct {
	Picked, Archived, Kept, Deferred, Stale, Preempted int
}

// RunGuardVerdicts gives the verdict on up to opts.Batch waiting blocks within
// scopes (the tenant's window). Each block is compared with its candidates;
// the verdict is written by guard.ApplyVerdict. A block without a verdict —
// the model gave none, the pair changed while it was judged, the database
// failed to read the pair or to write the verdict — stays waiting and
// visible, counted and paused with its reason (guard.DeferVerdict, review B5
// of #635, round 2: every one of these ways out pauses, so no pass after it
// asks the model about the block at once). A call the dispatcher preempted
// for interactive work is neither an attempt nor a wait (issue #673,
// guard.PreemptVerdict): the block keeps its counts and waits a fixed two
// minutes. Only a shutdown (ctx done) leaves a block as it was,
// and so do the blocks after opts.Gap ended the pass. Errors of one block
// never stop the pass; the error return is for the pick and the shutdown
// only.
func RunGuardVerdicts(ctx context.Context, pool *pgxpool.Pool, r *Router, set *blocktype.Set, scopes []string, opts GuardVerdictOptions) (GuardVerdictStats, error) {
	var st GuardVerdictStats
	if set == nil || r == nil {
		return st, fmt.Errorf("dream: guard verdict: nil policy set or router")
	}
	// The candidate floor is a cosine of the serving embedding model
	// (migration 202): a model without calibration judges nothing, its
	// blocks wait. Read again before each block — a swap during the pass
	// moves the space the block's neighbours are read from.
	bound, err := bindVerdictSet(ctx, pool, set)
	if err != nil || !bound.GuardCalibrated() || !bound.GuardTypesCurrent() {
		return st, err
	}
	ids, err := guard.PickVerdictPending(ctx, pool, scopes, bound, opts.Batch)
	if err != nil {
		return st, err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if opts.Gap != nil && !opts.Gap(ctx) {
			return st, ctx.Err()
		}
		if bound, err = bindVerdictSet(ctx, pool, set); err != nil || !bound.GuardCalibrated() || !bound.GuardTypesCurrent() {
			return st, err
		}
		st.Picked++
		var asked verdictAsked
		err := judgeWaitingBlock(ctx, pool, r, bound, id, opts, &asked)
		// Only an attempt that asked a model counts (review C3, round 3), and
		// waiting for a row that can show a pair is none, whatever an earlier
		// candidate asked.
		counted := bool(asked) && !errors.Is(err, errVerdictAwaitsRow)
		switch {
		case err == nil:
			st.Kept++
		case errors.Is(err, errVerdictArchived):
			st.Archived++
		case ctx.Err() != nil:
			return st, ctx.Err() // shutdown: no attempt is counted against the block
		case errors.Is(err, errVerdictPreempted):
			// Interactive work took the call's unit (issue #673): neither an
			// attempt nor a wait, whatever an earlier call of the block asked;
			// a fixed short pause (guard.PreemptVerdict).
			st.Deferred++
			st.Preempted++
			slog.Info("dream: guard verdict preempted for interactive work", "block_id", id)
			if err := guard.PreemptVerdict(ctx, pool, id, guardVerdictPreemptPause); err != nil {
				slog.Error("dream: guard verdict: reason not written", "block_id", id, "reason", string(guard.VerdictDeferPreempted), "error", err)
			}
		case errors.Is(err, guard.ErrVerdictStale):
			st.Stale++
			deferVerdict(ctx, pool, id, guardVerdictStalePause, guard.VerdictDeferStale, counted, err)
		case errors.Is(err, errVerdictDeferred):
			st.Deferred++
			reason := verdictDeferReason(err)
			if !counted {
				reason = guard.VerdictDeferNoBackend // no model was asked: no eligible backend, no row for a pair, or admission refused
			}
			if errors.Is(err, errVerdictNoWindow) {
				awaitWindow(ctx, pool, id, err)
				continue
			}
			deferVerdict(ctx, pool, id, guardVerdictRetryPause, reason, counted, err)
		default:
			// Reading the pair or writing the verdict failed in the database
			// (review B5 of #635, round 2: such a block was asked again on
			// every pass, uncounted).
			st.Deferred++
			deferVerdict(ctx, pool, id, guardVerdictRetryPause, guard.VerdictDeferStore, counted, err)
		}
	}
	return st, nil
}

// verdictBindingLog is the verdict pass's (guard.BindingLog).
var verdictBindingLog guard.BindingLog

// bindVerdictSet binds set to the serving embedding model and logs a change
// of the binding (guard.BindServing).
func bindVerdictSet(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set) (*blocktype.Set, error) {
	bound, err := guard.BindServing(ctx, pool, set)
	if err != nil {
		return nil, err
	}
	verdictBindingLog.Note("guard verdict", bound)
	return bound, nil
}

// deferVerdict pauses a block without a verdict (guard.DeferVerdict) and logs
// why; a pause that could not be written is logged as an error. The error
// carries no backend text: the walk's errors are sealed (chatSealed).
func deferVerdict(ctx context.Context, pool *pgxpool.Pool, id string, base time.Duration, reason guard.VerdictDeferReason, counted bool, cause error) {
	slog.Warn("dream: guard verdict deferred", "block_id", id, "reason", string(reason), "error", cause)
	if err := guard.DeferVerdict(ctx, pool, id, base, reason, counted); err != nil {
		slog.Error("dream: guard verdict: pause not written", "block_id", id, "reason", string(reason), "error", err)
	}
}

// awaitWindow is deferVerdict for a block that waits for a row whose window
// holds a pair (errVerdictNoWindow): a wait like the others, counted apart as
// well, so that it takes nothing from the tries a long pair gets on the rows
// that show it whole (guard.VerdictBlock.Tries).
func awaitWindow(ctx context.Context, pool *pgxpool.Pool, id string, cause error) {
	slog.Warn("dream: guard verdict waits for a row whose window holds a pair", "block_id", id, "reason", string(guard.VerdictDeferNoBackend), "error", cause)
	if err := guard.AwaitVerdictWindow(ctx, pool, id, guardVerdictRetryPause); err != nil {
		slog.Error("dream: guard verdict: pause not written", "block_id", id, "reason", string(guard.VerdictDeferNoBackend), "error", err)
	}
}

var (
	errVerdictArchived = errors.New("dream: guard verdict archived the block")
	errVerdictDeferred = errors.New("dream: guard verdict deferred")
)

// judgeWaitingBlock judges one block and writes the verdict.
func judgeWaitingBlock(ctx context.Context, pool *pgxpool.Pool, r *Router, set *blocktype.Set, id string, opts GuardVerdictOptions, asked *verdictAsked) error {
	blocks, err := guard.LoadVerdictBlocks(ctx, pool, []string{id})
	if err != nil {
		return err
	}
	n := blocks[id]
	if n == nil {
		return guard.ErrVerdictStale
	}
	// The prompt shows guardVerdictNeighbours neighbours without the pair's
	// candidate: one row more is all a pair can need (the form of #642).
	near, err := guard.VerdictNeighbours(ctx, pool, set, id, guardVerdictNeighbours+1, opts.EfSearch)
	if err != nil {
		return err
	}
	_, floor := set.GuardThresholds(n.TypeName)
	family, err := guard.VerdictSupersedesFamily(ctx, pool, id)
	if err != nil {
		return err
	}
	// A candidate is a block of N's own scope (an archive or a link across
	// scopes would hide N from, or show a link to, readers who cannot read
	// the other side — review H3/N5) that no supersedes chain joins to N
	// (review H2) and that does not count as replaced (review C1, round 3,
	// and F1: N saying what a replaced C said is a return to that
	// statement, not a duplicate — archived against C, it would be gone,
	// since only the replacing block stands). The query selects them before
	// its limit (guard.VerdictCandidates): filtered after the limit of the
	// neighbour list, a circle of ineligible neighbours hid an eligible one.
	cands, err := guard.VerdictCandidates(ctx, pool, set, id, opts.Candidates, opts.EfSearch, opts.ExactMaxCandidates, floor, slices.Collect(maps.Keys(family)))
	if err != nil {
		return err
	}
	plan := guard.VerdictPlan{BlockID: id, Block: n.State(), ContentHash: n.ContentHash, Archive: -1, Model: set.GuardServingModel()}
	if len(cands) > 0 {
		if err := judgeCandidates(ctx, pool, r, set, n, near, cands, opts, asked, &plan); err != nil {
			return err
		}
	}
	archived, err := guard.ApplyVerdict(ctx, pool, set, plan)
	if err != nil {
		return err
	}
	if archived {
		return errVerdictArchived
	}
	if len(plan.Pairs) > 0 && !slices.ContainsFunc(plan.Pairs, func(p guard.PairVerdict) bool { return !p.NotAsked() }) {
		// No pair could be asked: ApplyVerdict left the block needs_review
		// for a person (no_room), not clean. Once per block: the pass does
		// not take it again.
		slog.Warn("dream: guard verdict: no pair of the block fits its prompt budget; the block is left to a person",
			"block_id", id, "pairs", len(plan.Pairs), "reason", string(guard.VerdictDeferNoRoom))
	}
	return nil
}

// judgeCandidates judges n against its candidates, in their order, and adds the
// pairs to plan; near are n's neighbours. An error defers the block.
func judgeCandidates(ctx context.Context, pool *pgxpool.Pool, r *Router, set *blocktype.Set, n *guard.VerdictBlock,
	near, cands []guard.VerdictNeighbour, opts GuardVerdictOptions, asked *verdictAsked, plan *guard.VerdictPlan,
) error {
	cids := make([]string, len(cands))
	for i, c := range cands {
		cids[i] = c.ID
	}
	cblocks, err := guard.LoadVerdictBlocks(ctx, pool, cids)
	if err != nil {
		return err
	}
	lacks, err := candidateWithoutWindow(ctx, pool, r, set, n, near, cands, cblocks, opts.EfSearch)
	if err != nil {
		return err
	}
	if lacks != "" {
		// The windows of the rows are the reason, not the pair: the block
		// waits (errVerdictNoWindow) and is judged against ALL its
		// candidates once a row holds them. Judged without this one, or on
		// the part of it a window shows, it would be written clean although
		// it may be the duplicate; and no model is asked first, or every
		// retry would ask about the others again.
		return fmt.Errorf("%w: candidate %s: %w", errVerdictDeferred, lacks, errVerdictNoWindow)
	}
	bars := "" // why the archive verdict that stands does not end N, "" while none does
	for i, c := range cands {
		cb := cblocks[c.ID]
		if cb == nil {
			continue
		}
		cb.Similarity = c.Similarity
		cnear, err := guard.VerdictNeighbours(ctx, pool, set, c.ID, guardVerdictNeighbours+1, opts.EfSearch)
		if err != nil {
			return err
		}
		cb.Neighbours = without(cnear, n.ID)
		n.Neighbours = without(near, c.ID)
		linked, err := guard.VerdictPairLinked(ctx, pool, n.ID, c.ID)
		if err != nil {
			return err
		}
		p, err := judgePair(ctx, pool, r, n, cb, linked, bars, asked)
		if err != nil && bars == guard.VerdictNotArchivedKept && ctx.Err() == nil && !errors.Is(err, errVerdictPreempted) {
			// N is one a person kept, and what it is put up for stands
			// already: this candidate could only have added a link.
			slog.Warn("dream: guard verdict: a kept block goes to its person without a verdict on this candidate",
				"block_id", n.ID, "candidate_id", c.ID, "error", err)
			p.Verdict, p.Action, p.Detail["failed"] = guard.VerdictUnsure, guard.VerdictActionNone, string(verdictDeferReason(err))
			plan.Pairs = append(plan.Pairs, p)
			continue
		}
		if err != nil {
			// The caller pauses the block with the reason
			// (verdictDeferReason reads it through the wrap).
			return fmt.Errorf("%w: candidate %s: %w", errVerdictDeferred, c.ID, err)
		}
		plan.Pairs = append(plan.Pairs, p)
		if p.Action != guard.VerdictActionArchive {
			continue
		}
		plan.Archive = len(plan.Pairs) - 1
		// An archived N needs no word on its other candidates. One a
		// person kept is not archived but put up for that person, and one
		// that replaces another block is not archived at all
		// (guard.ApplyVerdict), so it stays live and the others are
		// judged: an update among them gets its link (#674, point 5).
		if n.Kept {
			bars = guard.VerdictNotArchivedKept
			continue
		}
		barred, err := guard.VerdictArchiveBarred(ctx, pool, set, n)
		if err != nil {
			return err
		}
		if !barred {
			plan.Unasked = i < len(cands)-1
			break
		}
		bars = guard.VerdictNotArchivedSupersedes
	}
	if (plan.Archive < 0 || bars == guard.VerdictNotArchivedSupersedes) && slices.ContainsFunc(plan.Pairs, func(p guard.PairVerdict) bool {
		return p.Detail[guard.VerdictDetailNotAsked] == notAskedWindow
	}) {
		// The same where the rows changed since the look above, or a shortcut
		// it counted on did not archive.
		return fmt.Errorf("%w: %w", errVerdictDeferred, errVerdictNoWindow)
	}
	return nil
}

// candidateWithoutWindow is the first candidate of n whose pair no row's window
// holds as the verdict's ceiling shows it (errVerdictNoWindow), "" without one.
// It builds the pairs' prompts only where the windows are smaller than the
// ceiling at some sensitivity: a neighbour can raise the pair's. Where a
// shortcut settles n without a model no window matters: n is archived, or, if
// a person kept it, put up for that person, whom the wait would keep it from
// for a link at most (judgeCandidates). It does not settle an n that replaces
// another block, which stays and is judged against the others.
func candidateWithoutWindow(ctx context.Context, pool *pgxpool.Pool, r *Router, set *blocktype.Set, n *guard.VerdictBlock,
	near []guard.VerdictNeighbour, cands []guard.VerdictNeighbour, blocks map[string]*guard.VerdictBlock, efSearch int,
) (candidate string, err error) {
	if !slices.ContainsFunc(backends.SensitivityLevels[:], func(s backends.Sensitivity) bool {
		return r.promptBudget(backends.RoleDream, s, promptguard.BudgetGuardVerdict) < promptguard.BudgetGuardVerdict
	}) {
		return "", nil
	}
	for _, c := range cands {
		cb := blocks[c.ID]
		if cb == nil {
			continue
		}
		if guard.VerdictShortcut(n, cb) != "" {
			linked, err := guard.VerdictPairLinked(ctx, pool, n.ID, c.ID)
			if err != nil {
				return "", err
			}
			barred := false
			if !linked && !n.Kept {
				if barred, err = guard.VerdictArchiveBarred(ctx, pool, set, n); err != nil {
					return "", err
				}
			}
			if barred {
				continue
			}
			if !linked {
				return "", nil
			}
		}
		cnear, err := guard.VerdictNeighbours(ctx, pool, set, c.ID, guardVerdictNeighbours+1, efSearch)
		if err != nil {
			return "", err
		}
		cb.Neighbours, n.Neighbours = without(cnear, n.ID), without(near, c.ID)
		if candidate != "" {
			continue
		}
		if _, _, err := r.verdictCallOf(n, cb, true, false, verdictSensitivity(r, n, cb), verdictSizingNonce); errors.Is(err, errVerdictNoWindow) {
			candidate = c.ID
		}
	}
	return candidate, nil
}

// verdictSizingNonce stands in for a nonce where a prompt is measured and
// never sent: every nonce has its width.
const verdictSizingNonce = "0000000000000000"

// without drops id from a neighbour list and keeps the first
// guardVerdictNeighbours.
func without(list []guard.VerdictNeighbour, id string) []guard.VerdictNeighbour {
	out := make([]guard.VerdictNeighbour, 0, guardVerdictNeighbours)
	for _, v := range list {
		if v.ID != id && len(out) < guardVerdictNeighbours {
			out = append(out, v)
		}
	}
	return out
}

// verdictAsked records whether a block's attempt asked a model: only such
// an attempt counts against guard.VerdictAttemptsMax (review C3 of #635,
// round 3).
type verdictAsked bool

// modelAsked reports whether a model may have got the call: an attempt
// that ended in an answer (ok), a timeout, a server fault (the server ran
// the request, the failover doctrine's own reading of a 500), or a lease the
// reaper ended past the call's own timeout and grace (reaped: the model had
// the call for longer than any answer may take, a timeout by another
// hand). A call the dispatcher preempted for interactive work is no attempt
// (issue #673, errVerdictPreempted): the block is not at fault — on an
// instance that answers queries all the time it would be used up by load
// alone. A refused connection, an answer 401,
// 403, 404 or 400, a rate limit, a gateway error or a busy backend reached
// no model (review F2 of the C1–C6 wave: they counted, and nine days of a
// wrong key used a block up); nor did a row skipped for want of a model, a
// chain that came up empty (no backend the sensitivity admits) or an
// admission that refused the call — those record no attempt at all.
func modelAsked(attempts []llm.ChainAttempt) bool {
	for _, a := range attempts {
		if verdictAskedClasses[a.Class] {
			return true
		}
	}
	return false
}

// verdictAskedClasses are the attempt classes after which a model may have
// got the call (modelAsked).
var verdictAskedClasses = map[string]bool{
	backends.ClassOK.String():          true,
	backends.ClassTimeout.String():     true,
	backends.ClassServerFault.String(): true,
	llmlog.AbortReaped:                 true,
}

// errVerdictPreempted: the dispatcher took the call's unit for interactive
// work while the model answered (the walk's last attempt is preempted).
var errVerdictPreempted = errors.New("dream: guard verdict: the call was preempted for interactive work")

// preemptedWalk reports whether a failed walk ended with the dispatcher
// preempting its attempt (llm.ChatChainVia makes such an attempt terminal).
func preemptedWalk(attempts []llm.ChainAttempt) bool {
	return len(attempts) > 0 && attempts[len(attempts)-1].Class == llmlog.AbortPreempted
}

// chainSent reports whether a chain walk tried a backend at all (an attempt
// other than a row skipped for want of a model): only then does the call get
// an llmlog row. A chain that came up empty or an admission that refused it
// writes none (review F3 of the C1–C6 wave: a block no backend may see wrote
// a row on every pass).
func chainSent(attempts []llm.ChainAttempt) bool {
	for _, a := range attempts {
		if a.Class != "no_model" {
			return true
		}
	}
	return false
}

// verdictDeferReason is the code a failed pair leaves on the block
// (guard.VerdictDeferReason): never the error's text.
func verdictDeferReason(err error) guard.VerdictDeferReason {
	switch {
	case errors.Is(err, errVerdictRejected):
		return guard.VerdictDeferRejected
	case errors.Is(err, errVerdictCut):
		return guard.VerdictDeferCut
	case errors.Is(err, errVerdictNoAnswer):
		return guard.VerdictDeferNoLetter
	default:
		return guard.VerdictDeferBackend
	}
}

// errVerdictRejected: the backend refused the request itself (blockRejected).
var errVerdictRejected = errors.New("dream: guard verdict: the backend refused the request")

// blockRejected reports whether the call failed because of what it sent: an
// HTTP 400, 413 or 422 — a malformed or too long request, the same on every
// retry of this pair. The failover class does not tell it apart from a
// misconfigured backend (bad_request covers 404 as well), so the status
// decides; the sealed error keeps it (llm.SealedChatFunc). Such an attempt
// counts — the block is given up visibly after guard.VerdictAttemptsMax —
// while a refusal of the backend's own (401, 403, 404, a refused
// connection, 429) only waits (review of #642's comparison).
func blockRejected(err error) bool {
	var se *httpx.StatusError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// errVerdictCut: the answer stopped at the token cap — no verdict.
var errVerdictCut = errors.New("dream: guard verdict: answer cut at the token cap")

// errVerdictNoRoom: the pair's prompt does not fit its ceiling
// (guardVerdictPrompt), so no call is made. It belongs to the PAIR, not to
// the block: judgePair records the pair as not asked (unsure, no action, the
// reason in its detail) and the block's other candidates are still judged;
// a pair too long for the ceiling is the same on every retry, and deferring
// the whole block on it would keep N from every other candidate until it is
// given up. A pair not asked never names the block's verdict beside a judged
// one; a block none of whose pairs could be asked is not written clean but
// left needs_review for a person (guard.ApplyVerdict, review of #743).
var errVerdictNoRoom = errors.New("dream: guard verdict: the pair's prompt does not fit its budget")

// errVerdictAwaitsRow: a pair waits for a row, and its block with it: one more
// wait of the block (guard_verdict_waits) and never an attempt, whatever an
// earlier candidate asked, so a wait does not use a block up. Two reasons, and
// what ends each:
//   - errVerdictParked: a row that would show a long pair whole is in an
//     active disable profile (#674). There is a second form to ask the pair
//     in, the measured one, which never archives a cut N: the wait ends after
//     guardVerdictWholeTries tries of the block, whatever they were spent on;
//   - errVerdictNoWindow: no row's window holds the measured form as the
//     verdict's ceiling builds it (#745). There is no third form: a verdict on
//     the part a window shows would write N clean for good although the cut
//     part of C can be what N repeats. So this wait ends only with a row that
//     holds the pair. The pair is not asked (errVerdictNoRoom) where its block
//     is settled without it: a kept N that already goes to its person.
var (
	errVerdictAwaitsRow = errors.New("dream: guard verdict: a row that can show the pair is awaited")
	errVerdictParked    = fmt.Errorf("%w: it is in an active disable profile", errVerdictAwaitsRow)
	errVerdictNoWindow  = fmt.Errorf("%w: no window holds what the ceiling shows: %w", errVerdictAwaitsRow, errVerdictNoRoom)
)

// The reasons a pair was not asked, in its audit detail.
const (
	notAskedBudget = "the pair's prompt does not fit its budget"
	notAskedWindow = "the pair's prompt fits the window of no row that serves it"
)

// errVerdictNoAnswer: the call answered, but with no letter to read.
var errVerdictNoAnswer = errors.New("dream: guard verdict: no readable letter")

// judgePair judges one pair: the shortcut (never for a linked pair), else the
// model in the order N, C — and, when that answer would archive, again in the
// order C, N.
//
// bars says why the pair may not archive N, "" where it may. It is set for the
// candidates after the one whose verdict would archive an N that is not to be
// archived, because a person kept it or it replaces another block
// (judgeCandidates): they are judged for their link, and an answer that would
// archive is recorded without the second order, which could change nothing
// (not_archived "kept" or "supersedes").
//
// An N longer than the measured ones (guardVerdictContentCap) is asked about
// whole where a row holds the pair, and archived on the two answers only if
// every value of N stands in C (#674). What the measurement says about the
// model's word ends at that length; the values — the numbers, dates, versions
// and ids a reader of a long text passes over — can be compared without it.
// Of the 222 measured pairs with such an N that must not be archived the
// comparison alone stops every one, and it stops the five that may be as well
// (guard.VerdictValuesMissing).
func judgePair(ctx context.Context, pool *pgxpool.Pool, r *Router, n, c *guard.VerdictBlock, linked bool, bars string, asked *verdictAsked) (guard.PairVerdict, error) {
	p := guard.PairVerdict{CandidateID: c.ID, Candidate: c.State(), Similarity: c.Similarity, Detail: map[string]any{}}
	if kind := guard.VerdictShortcut(n, c); kind != "" && !linked {
		p.Verdict, p.Action, p.Source = kind, guard.VerdictActionArchive, guard.VerdictSourceShortcut
		p.Detail["shortcut"] = kind
		if bars != "" {
			p.Action, p.Detail["not_archived"] = guard.VerdictActionNone, bars
		}
		return p, nil
	}
	p.Source = guard.VerdictSourceLLM
	// Both orders of the pair are one group in the call archive (#677): the
	// archive decision reads them together (archiveDecision).
	ctx = archiveSeries(ctx)
	first, err := askVerdict(ctx, pool, r, n, c, true, false, asked)
	if failedWhole(first, err, n) {
		p.Detail["whole_failed"] = string(verdictDeferReason(err))
		first, err = askVerdict(ctx, pool, r, n, c, true, true, asked)
	}
	if errors.Is(err, errVerdictNoRoom) {
		// No prompt of this pair fits its ceiling (#733): the pair is kept
		// as not asked, the block goes on with its other candidates. Both
		// orders render the same parts, so the second would not fit either.
		p.Verdict, p.Action = guard.VerdictUnsure, guard.VerdictActionNone
		p.Detail[guard.VerdictDetailNotAsked] = notAskedBudget
		if errors.Is(err, errVerdictNoWindow) {
			p.Detail[guard.VerdictDetailNotAsked] = notAskedWindow
		}
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.Detail["probs_nc"] = first.d.Probs
	p.Detail["thought"] = first.thought
	p.Detail["model"], p.Detail["backend"] = first.model, first.backend
	p.Detail["prompt_id"], p.Detail["prompt_version"] = promptGuardVerdict.ID, promptGuardVerdict.Version
	p.Detail["refs"] = verdictRefsShown(n, c)
	if !first.nWhole {
		p.Detail["n_cut"] = true // N's content, title or tags were cut: this verdict could not archive (eligible)
	}
	if first.unproven != "" {
		p.Detail["whole_unproven"] = first.unproven // nor could this one
	}
	if wantsArchive(first) {
		// keep both, and say why in the audit
		barred := func(why string) (guard.PairVerdict, error) {
			p.Verdict, p.Action = guard.VerdictUnsure, guard.VerdictActionNone
			p.Detail["not_archived"] = why
			return p, nil
		}
		if bars != "" {
			return barred(bars)
		}
		if !eligible(first) {
			// The model would archive, but not in the form it was measured in
			// (thinking, logprobs, N shown and read whole): keep both (review
			// M3).
			return barred("answer not in the measured form")
		}
		if utf8.RuneCountInString(n.Content) > guardVerdictContentCap {
			if missing := guard.VerdictValuesMissing(n, c); missing > 0 {
				p.Detail["values_missing"] = missing
				return barred("values")
			}
		}
		second, err := askVerdict(ctx, pool, r, n, c, false, false, asked)
		if failedWhole(second, err, n) {
			p.Detail["whole_failed"] = string(verdictDeferReason(err))
			return barred("no second order")
		}
		if err != nil {
			return p, err
		}
		p.Detail["probs_cn"] = second.d.Probs
		p.Detail["thought"] = first.thought && second.thought
		if second.unproven != "" {
			p.Detail["whole_unproven"] = second.unproven
			return barred("answer not in the measured form")
		}
		if archiveDecision(first, second) {
			p.Verdict, p.Action = guardVerdictCodes[archiveLetter(first.d)], guard.VerdictActionArchive
			p.Detail["p"] = first.d.Probs["A"] + first.d.Probs["B"]
			return p, nil
		}
		p.Verdict, p.Action = guard.VerdictUnsure, guard.VerdictActionNone
		return p, nil
	}
	letter := keepLetter(first.d)
	p.Verdict = guardVerdictCodes[letter]
	p.Detail["p"] = first.d.Probs[letter]
	switch p.Verdict {
	case guard.VerdictUpdate, guard.VerdictConflict:
		// Overlap writes no link: dream links overlapping blocks itself, and
		// on the held-out set 28 of 229 distinct pairs drew one (decision
		// 2026-12-16 after the review, reversible).
		p.Action = guard.VerdictActionLink
	default:
		p.Action = guard.VerdictActionNone
	}
	return p, nil
}

// verdictAnswer is one call's read-out.
type verdictAnswer struct {
	d              llm.Decision
	thought        bool
	logprobs       bool   // read from logprobs, not parsed from the text
	nWhole         bool   // the prompt showed N's content, title and tags whole (guardVerdictPrompt)
	whole          bool   // the call was one of the whole form (verdictCallOf); set beside an error too
	unproven       string // why the usage does not bear out that a whole prompt was read whole (wholeUnproven)
	reached        bool   // a model may have got the call, or its backend refused it; set beside an error only
	model, backend string
}

// failedWhole reports whether a long pair is asked cut after a call that
// showed it whole failed, as it is asked where no row holds it: it can still
// be linked or kept, and it does not use up the block's attempts on a prompt
// that will not do better. The first failure of a block is one like any
// other. From the second on the length may be the reason where the backend
// had the prompt: it refused the request (its engine holds less than the row
// declares), the answer ran into the token cap or the time limit, the server
// failed on it or answered without a letter. A row that cannot be reached,
// and an admission that refused the call, say nothing about the length; the
// pair is held for its row up to guardVerdictWholeTries.
func failedWhole(a verdictAnswer, err error, n *guard.VerdictBlock) bool {
	if !a.whole || err == nil || errors.Is(err, errVerdictPreempted) {
		return false
	}
	return n.Tries >= guardVerdictWholeTries || (n.Tries > 0 && a.reached)
}

// wantsArchive: the answer puts the majority on same or contained.
func wantsArchive(a verdictAnswer) bool {
	return a.d.Probs["A"]+a.d.Probs["B"] >= guardVerdictArchive
}

// eligible: the answer is in the form the verdict was measured in — after
// thinking, read from logprobs (not a letter parsed from text), on an N shown
// whole (review M3: a letter without logprobs counted as certainty, and a row
// without thinking was measured at half the hits). Whole means that neither
// the cap nor the budget cut its content in this prompt (nWhole, #733), and
// for a long N that the answer's usage bears out that the engine read it all
// (wholeUnproven); not that it is short: judgePair asks more of a long one
// (#674). Nor is an N
// whole whose title the prompt cut at promptTitleRunes (review of #743): every
// essential statement of N must stand in C, and the title is one of them.
func eligible(a verdictAnswer) bool {
	return a.thought && a.logprobs && a.nWhole && a.unproven == ""
}

// wholeUnproven says why the usage of an answer does not bear out that the
// engine read a prompt of the whole form whole, "" when nothing speaks
// against it (review of PR #824). An engine can cut a prompt over its window
// at the front without a word, and N would be archived on a text the model
// did not see. The row's window holds the prompt by the bytes
// (holdsVerdict), so a cut takes a window that is smaller than the row
// declares; the count the engine reports is what ctx can hold against it:
//   - none: nothing shows what was read;
//   - together with the answer over the declared window: the engine cut
//     either, or shifted the prompt out while it answered;
//   - fewer tokens than the prompt has words between whitespace: a tokenizer
//     gives each of them at least one, so a part is missing. A cut that leaves
//     more than that is not seen: how many tokens a text takes only its
//     tokenizer knows.
func wholeUnproven(call verdictCall, resp *llm.ChatResponse, served *backends.Backend) string {
	switch {
	case !call.whole:
		return ""
	case resp.PromptTokens <= 0:
		return "no_prompt_tokens"
	case served == nil || resp.PromptTokens+max(resp.EvalCount, guardVerdictMaxTokens) > served.NumCtx:
		return "over_window"
	case resp.PromptTokens < len(strings.Fields(call.system))+len(strings.Fields(call.user)):
		return "too_few_tokens"
	}
	return ""
}

// archiveDecision: both orders want the archive, both are eligible, and both
// came from the same row and model — two answers of different models are no
// confirmation of each other (review M3).
func archiveDecision(first, second verdictAnswer) bool {
	return wantsArchive(first) && wantsArchive(second) && eligible(first) && eligible(second) &&
		first.backend == second.backend && first.model == second.model
}

func archiveLetter(d llm.Decision) string {
	if d.Probs["B"] > d.Probs["A"] {
		return "B"
	}
	return "A"
}

// keepLetter is the most probable of C–F: the class of a pair that is kept.
func keepLetter(d llm.Decision) string {
	best, bp := "F", -1.0
	for _, l := range guardVerdictLabels[2:] {
		if d.Probs[l] > bp {
			best, bp = l, d.Probs[l]
		}
	}
	return best
}

// verdictCall is what one call of the verdict sends, and to which rows.
type verdictCall struct {
	rows         []backends.Backend
	system, user string
	nWhole       bool // guardVerdictPrompt's
	whole        bool // both contents whole, whatever their length
}

// verdictCallOf builds a call of the verdict: its form, its rows and its
// prompt. The report is the budget pass's.
//
// THE WHOLE FORM. An N over guardVerdictContentCap is shown whole, with C
// whole, to the rows of the chain whose declared window holds the pair
// (verdictWholeRows) and to no other: they are left out of the call, not sent
// it cut: a text is judged once and a cut N is never archived, so their
// verdict would settle for good what the larger row can still decide. While
// that row does not answer the block waits, like after any failed call.
//
// THE MEASURED FORM is for an N within the cap, for a pair no row holds whole,
// and where cut asks for it (failedWhole). It is held to the verdict's ceiling
// and to nothing less: a window that does not hold what the ceiling shows cuts
// nothing, it leaves its row out (llm.HoldingRows, #745).
//
// The pair waits for a row instead of being asked (errVerdictAwaitsRow, there
// is how long) while one that would show it whole is in an active disable
// profile, and while no window holds its measured form.
func (r *Router) verdictCallOf(n, c *guard.VerdictBlock, nFirst, cut bool, required backends.Sensitivity, nonce string) (verdictCall, promptguard.Report, error) {
	var call verdictCall
	long := utf8.RuneCountInString(n.Content) > guardVerdictContentCap
	// The chain comes before the prompt: whether it can show the pair whole
	// is a question of the rows' windows.
	rows, chainErr := r.Pool.Chain(backends.RoleDream, required, r.Tenant) // iterated tenant, see available()
	call.rows = rows
	if long && !cut && chainErr == nil {
		system, user, _, _ := guardVerdictPrompt(n, c, nFirst, nonce, true, 0)
		size := len(system) + len(user)
		if holding := verdictWholeRows(rows, size); len(holding) > 0 {
			call.rows, call.whole = holding, true
		} else if n.Tries < guardVerdictWholeTries && r.wholeRowParked(required, size) {
			return call, promptguard.Report{}, errVerdictParked
		}
	}
	var rep promptguard.Report
	call.system, call.user, call.nWhole, rep = guardVerdictPrompt(n, c, nFirst, nonce, call.whole, promptguard.BudgetGuardVerdict)
	// A long pair without a chain waits even where its cut form has no room:
	// a row that is away can hold it whole.
	if chainErr != nil && (call.user != "" || long) {
		return call, rep, fmt.Errorf("dream: guard verdict: %w", chainErr)
	}
	if call.whole {
		return call, rep, nil
	}
	if call.user == "" {
		return call, rep, errVerdictNoRoom
	}
	runes := utf8.RuneCountInString(call.system) + utf8.RuneCountInString(call.user)
	if runes > r.promptBudget(backends.RoleDream, required, promptguard.BudgetGuardVerdict) {
		return call, rep, errVerdictNoWindow
	}
	holding, err := llm.HoldingRows(rows, backends.RoleDream, r.WindowFallback, call.system, call.user, nil)
	if err != nil {
		// The pool changed between the chain and the budget.
		return call, rep, fmt.Errorf("%w: %w", errVerdictNoWindow, err)
	}
	call.rows = holding
	return call, rep, nil
}

// askVerdict is one wire call with its own llmlog row and a nonce of its own
// (promptguard.NewNonce: fresh per prompt build). cut asks about a long N in
// the measured form also where a row holds the pair (verdictCallOf).
func askVerdict(ctx context.Context, pool *pgxpool.Pool, r *Router, n, c *guard.VerdictBlock, nFirst, cut bool, asked *verdictAsked) (verdictAnswer, error) {
	nonce := promptguard.NewNonce()
	required := verdictSensitivity(r, n, c)
	call, budget, err := r.verdictCallOf(n, c, nFirst, cut, required, nonce)
	if errors.Is(err, errVerdictNoRoom) {
		slog.Warn("dream: guard verdict prompt over its budget, no call",
			"block_id", n.ID, "candidate_id", c.ID, "n_runes", utf8.RuneCountInString(n.Content),
			"c_runes", utf8.RuneCountInString(c.Content), "dropped", budget.Dropped,
			"budget", budget.Budget, "error", err)
	}
	if err != nil {
		return verdictAnswer{}, err
	}
	if budget.Cut() {
		slog.Warn("dream: guard verdict prompt cut to its budget",
			"block_id", n.ID, "candidate_id", c.ID, "n_whole", call.nWhole,
			"truncated", budget.Truncated, "dropped", budget.Dropped, "budget", budget.Budget)
	}
	none := verdictAnswer{whole: call.whole}

	entry := newDreamEntry(GuardVerdictPipeline, call.system, call.user, []string{n.ID, c.ID}, promptGuardVerdict)
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["decide"] = true
	entry.Metadata["order"] = map[bool]string{true: "nc", false: "cn"}[nFirst]
	llm.StampBudget(entry, budget)
	sent := false
	defer func() {
		if sent {
			llmlog.Record(pool, entry.Slimmed(r.Devmode))
		}
	}()
	ctx = archiveCall(ctx, GuardVerdictPipeline, promptGuardVerdict,
		guardVerdictInputs{N: n, C: c, NFirst: nFirst, Whole: call.whole, Budget: budget.Budget}, nonce, verdictScopes(n, c), verdictBlockIDs(n, c), required, entry)

	opts := llm.DecideThinkingOptions(guardVerdictMaxTokens)
	opts.Caller = GuardVerdictPipeline
	start := time.Now()
	resp, served, attempts, err := r.chatSealed(ctx, call.rows, backends.RoleDream, call.system, call.user, opts, guardVerdictTimeout)
	sent = err == nil || chainSent(attempts)
	rejected := blockRejected(err)
	none.reached = err == nil || modelAsked(attempts) || rejected
	if none.reached {
		*asked = true
	}
	entry.Duration = time.Since(start)
	entry.Err = err
	r.applyChainTelemetry(entry, backends.RoleDream, required, served, resp, attempts, err)
	if resp != nil {
		entry.ResponseContent = resp.Message.Content
		entry.CompletionTokens = resp.EvalCount
		entry.PromptTokens = resp.PromptTokens
		if resp.FinishReason != "" {
			entry.Metadata["finish_reason"] = resp.FinishReason
		}
	}
	if rejected {
		return none, fmt.Errorf("%w: %w", errVerdictRejected, err)
	}
	if err != nil && preemptedWalk(attempts) {
		return none, fmt.Errorf("%w: %w", errVerdictPreempted, err)
	}
	if err != nil {
		return none, fmt.Errorf("dream: guard verdict: %w", err)
	}
	if resp.FinishReason == "length" {
		// Cut at the cap, most likely inside the thinking: whatever letter
		// the read-out finds is no answer (review M4).
		entry.Err = errVerdictCut
		return none, errVerdictCut
	}
	d, err := llm.Decide(resp, guardVerdictLabels)
	fromLogprobs := err == nil
	if errors.Is(err, llm.ErrNoLogprobs) {
		d, err = letterDecision(resp.Message.Content)
	}
	if err != nil {
		entry.Err = err
		return none, fmt.Errorf("%w: %w", errVerdictNoAnswer, err)
	}
	stampDecision(entry, d, guardVerdictCodes)
	entry.Metadata["thought"] = resp.Thought
	// The model is the one the call's llmlog row records (applyChainTelemetry):
	// the row's model for the dream role, or the model an OpenRouter fallback
	// answered with. Backend.Model is empty on a row whose model comes from
	// model_map, and the archive condition compared nothing then (#674).
	return verdictAnswer{d: d, thought: resp.Thought, logprobs: fromLogprobs, nWhole: call.nWhole, whole: call.whole,
		unproven: wholeUnproven(call, resp, served),
		backend:  backendName(served), model: entry.Model}, nil
}

// letterDecision reads the answer from the text, for a wire without logprobs
// (anthropic): the visible answer must be exactly one label letter. After
// thinking the measured answers put ≥ 0.99 on their letter, so the text
// carries the decision; probability 1 is the reading, not a measurement.
func letterDecision(content string) (llm.Decision, error) {
	t := strings.Trim(strings.TrimSpace(content), ".*`\"' ")
	for _, l := range guardVerdictLabels {
		if t == l {
			d := llm.Decision{Best: l, Probs: map[string]float64{}, Mass: 1, Confidence: 1}
			for _, o := range guardVerdictLabels {
				d.Probs[o] = 0
			}
			d.Probs[l] = 1
			return d, nil
		}
	}
	return llm.Decision{}, llm.ErrNoLabelMass
}

// verdictSensitivity is the sensitivity the chain must carry: the most
// sensitive of every block whose text or title the prompt shows, each after
// its scope floor (an empty value ranks as credentials, fail-closed).
func verdictSensitivity(r *Router, n, c *guard.VerdictBlock) backends.Sensitivity {
	parts := []backends.Sensitivity{}
	add := func(s, scope string) { parts = append(parts, r.FloorSens(backends.Sensitivity(s), scope)) }
	for _, b := range []*guard.VerdictBlock{n, c} {
		add(b.Sensitivity, b.Scope)
		for _, l := range b.Links {
			add(l.OtherSensitivity, b.Scope)
		}
		for _, nb := range b.Neighbours {
			add(nb.Sensitivity, nb.Scope)
		}
	}
	return backends.MaxSensitivity(parts...)
}

// verdictRefsShown is the audit list of the references a pair's prompt showed.
func verdictRefsShown(n, c *guard.VerdictBlock) map[string]any {
	ids := func(b *guard.VerdictBlock) map[string]any {
		links := make([]string, 0, len(b.Links))
		for _, l := range b.Links {
			links = append(links, l.Relationship+":"+l.OtherID)
		}
		nb := make([]string, 0, len(b.Neighbours))
		for _, v := range b.Neighbours {
			nb = append(nb, v.ID)
		}
		return map[string]any{"links": links, "neighbours": nb}
	}
	return map[string]any{"n": ids(n), "c": ids(c)}
}

// relDE names the link classes in the prompt's language (the measured wording).
var relDE = map[string]string{"topical": "thematisch", "recurrent": "wiederkehrend", "causal": "ursächlich",
	"factual": "faktisch", "supersedes": "ersetzt", "references": "verweist"}

// verdictWholeRows are the rows of a resolved chain whose window holds a
// prompt of size bytes beside the verdict's answer (holdsVerdict).
func verdictWholeRows(chain []backends.Backend, size int) []backends.Backend {
	var rows []backends.Backend
	for i := range chain {
		if holdsVerdict(&chain[i], size) {
			rows = append(rows, chain[i])
		}
	}
	return rows
}

// holdsVerdict reports whether the window b declares holds a prompt of size
// bytes beside the verdict's answer (guardVerdictMaxTokens), at one token per
// byte: what no text exceeds on a tokenizer that falls back to bytes, as
// those of the model families served today do. The ratio of the prompt
// budgets (promptguard.TokenEstimate, 1.8 runes per token) is a measure of
// prose and no bound: measured on the Qwen3 tokenizer, series of numbers take
// a token per character and ids, hashes and logs nearly so (review of PR
// #824). A budget that is off there costs a cut; here N would be archived on
// a text the model did not see. The price is a window about three times what
// prose takes.
//
// Only the window the row itself declares counts (num_ctx): a row without one
// says nothing about what it holds. The floor pool.external_num_ctx_fallback
// is none either: a tenant may set it, and it would lengthen the prompts on
// the operator's rows. A row without a model for the role is one the walk
// passes over.
func holdsVerdict(b *backends.Backend, size int) bool {
	return b.NumCtx >= size+guardVerdictMaxTokens && b.ModelFor(backends.RoleDream).Model != ""
}

// wholeRowParked reports whether a row that holds a prompt of size bytes would be
// in the chain but for an active disable profile: it is away for a while (the
// eject switch), and the pair waits for it like for a row that is down. A row
// switched off (enabled = false) is gone; the pair is asked cut then.
func (r *Router) wholeRowParked(required backends.Sensitivity, size int) bool {
	parked := r.Pool.DisabledBy()
	for _, b := range r.Pool.Snapshot() {
		if parked[b.ID] != "" && b.Enabled && b.HasRole(backends.RoleDream) && backends.VisibleTo(b.Scope, r.Tenant) &&
			b.Trust.Allows(required) && holdsVerdict(&b, size) {
			return true
		}
	}
	return false
}

// guardVerdictPrompt renders the system prompt and the pair as the
// measurement did (render.py with refwrap, byte for byte on measured pairs in
// both orders): each block with its reference lines — every value from the
// store through verdictLine, the lines together in a nonce-bound block — and
// its content in a second nonce-bound promptguard.Wrap; with the verdict of
// its budget pass: whether the prompt shows N's content whole (eligible
// reads it) and what the pass cut. A pure function of its arguments: the
// call archive keeps them, and the same pair renders the same prompt.
//
// whole shows both contents and both tag lists whole and holds the prompt to
// nothing, budget included: the caller has found the rows whose window holds
// it (verdictCallOf, #674). The rest of this comment is about the other form,
// the measured one, with each content up to guardVerdictContentCap.
//
// THE BUDGET MEASURES THE PROMPT AS IT IS SENT (#733). The verdict's ceiling
// is promptguard.BudgetGuardVerdict, below the dream role's largest
// (promptguard.BudgetDreamEval), and no window lowers it (verdictCallOf,
// #745). The system prompt with its rule, both
// reference blocks without their tags and the frame are fixed; each content
// counts as its head line and its block as rendered (verdictContent), each
// tag list as its line position renders it, and promptguard.Fit holds the
// whole to the budget. Without a pass two contents at guardVerdictContentCap rendered 27 710 runes
// of code and 88 334 of quotes with titles at the write path's caps.
//
// N and C are fitted in that order whatever order the prompt shows them in: C
// is cut first (its tags, then its content), so N stays whole wherever the
// budget can hold it beside some of C, and both orders of a pair show the
// same text. A C cut keeps the archive possible — every essential statement of
// N must stand in what the prompt shows of C, so it stands in C. Only where C
// cannot keep a cut at all beside N whole is N cut too: its tags first
// (#745: a block may hold more of them than the whole ceiling,
// writes.block_tags_max_bytes, and while they stood in the fixed part such a
// block left every pair of it without a prompt), then its content
// (splitVerdictRoom); such an answer is not eligible (nWhole false), like one
// on an N over the cap, and so is an answer on an N whose title promptTitle
// cut (verdictRefs). A cut, by the cap or by the budget, ends in the German
// marker, and a content's head says "hier gekürzt" (tags without any room
// leave their line blank). A pair whose fixed part outgrows the budget, or that
// cannot show both contents, renders "" (verdictCallOf: no call,
// errVerdictNoRoom).
func guardVerdictPrompt(n, c *guard.VerdictBlock, nFirst bool, nonce string, whole bool, budget int) (system, user string, nWhole bool, rep promptguard.Report) {
	system = guardVerdictSystemPrompt + "\n\n" + promptguard.Rule(nonce)
	refsN := func(tags string) string { return verdictRefs("NEUER BLOCK (N)", "neu", n, c.ID, tags, nonce) }
	refsC := func(tags string) string { return verdictRefs("KANDIDAT (C)", "kandidat", c, n.ID, tags, nonce) }
	tail := ""
	if n.Origin.Session != "" && c.Origin.Session != "" {
		same := "verschieden"
		if n.Origin.Session == c.Origin.Session {
			same = "gleich"
		}
		tail = "\nSitzung von N und C: " + same + "."
	}
	tail += "\n\nUrteil:"
	parts := map[string]promptguard.Item{"neu": verdictItem("neu", n, nonce), "kandidat": verdictItem("kandidat", c, nonce)}
	noTagsN, noTagsC := addVerdictTags(parts, "neu-tags", n), addVerdictTags(parts, "kandidat-tags", c)
	fixed := utf8.RuneCountInString(system) + utf8.RuneCountInString(refsN(noTagsN)) + utf8.RuneCountInString(refsC(noTagsC)) +
		len("\n\n") + utf8.RuneCountInString(tail)
	if whole {
		// Nothing is cut: the budget is what the parts render at.
		in, ic := parts["neu"], parts["kandidat"]
		in.Shown, ic.Shown = n.Content, c.Content
		parts["neu"], parts["kandidat"] = in, ic
		budget = fixed
		for _, it := range parts {
			budget += utf8.RuneCountInString(it.Render(it.Shown))
		}
	}

	// C and its tags are cut before anything of N.
	fitted, rep := fitVerdictParts(fixed, parts, budget, "neu", "neu-tags", "kandidat", "kandidat-tags")
	if rep.Err == nil && fitted["kandidat"].Dropped {
		// C cannot keep a cut beside N whole: N's tags are cut next.
		fitted, rep = fitVerdictParts(fixed, parts, budget, "neu", "kandidat", "neu-tags", "kandidat-tags")
	}
	if rep.Err == nil && fitted["kandidat"].Dropped {
		// Nor beside N's content alone (no tag is left in the prompt then):
		// the room is split.
		dropped := rep.DroppedRefs
		fitted["neu"], fitted["kandidat"], rep = splitVerdictRoom(fixed, parts["neu"], parts["kandidat"], budget)
		for _, ref := range dropped {
			if strings.HasSuffix(ref, "-tags") {
				rep.Dropped++
				rep.DroppedRefs = append(rep.DroppedRefs, ref)
			}
		}
	}
	if rep.Err != nil || fitted["neu"].Dropped || fitted["kandidat"].Dropped {
		return system, "", false, rep
	}
	shown := func(ref, none string) string {
		it, ok := parts[ref]
		if !ok {
			return none
		}
		if fitted[ref].Dropped {
			return ""
		}
		return it.Render(fitted[ref].Text)
	}
	tn := refsN(shown("neu-tags", noTagsN)) + shown("neu", "")
	tc := refsC(shown("kandidat-tags", noTagsC)) + shown("kandidat", "")
	pair := []string{tn, tc}
	if !nFirst {
		pair = []string{tc, tn}
	}
	tagsWhole := true
	if it, ok := parts["neu-tags"]; ok {
		tagsWhole = fitted["neu-tags"].Text == it.Shown
	}
	nWhole = fitted["neu"].Text == n.Content && promptTitle(n.Title) == n.Title && tagsWhole
	return system, strings.Join(pair, "\n\n") + tail, nWhole, rep
}

// addVerdictTags adds a block's tag list to the parts of the verdict prompt
// its budget pass may cut: the tags joined as their line shows them, cut from
// the end with the German marker (alone the shortest cut). A block without
// tags adds none and shows the returned dash, as the measured prompt did.
func addVerdictTags(parts map[string]promptguard.Item, ref string, b *guard.VerdictBlock) (none string) {
	if len(b.Tags) == 0 {
		return "—"
	}
	parts[ref] = promptguard.Item{Ref: ref, Shown: strings.Join(b.Tags, ", "), Render: verdictLine, Marker: " [… gekürzt]"}
	return ""
}

// fitVerdictParts runs promptguard.Fit over the parts of a verdict prompt in
// the order given: the last one is cut first.
func fitVerdictParts(fixed int, parts map[string]promptguard.Item, budget int, order ...string) (map[string]promptguard.Fitted, promptguard.Report) {
	items := make([]promptguard.Item, 0, len(order))
	for _, ref := range order {
		if it, ok := parts[ref]; ok {
			items = append(items, it)
		}
	}
	fitted, rep := promptguard.Fit(fixed, items, budget)
	out := make(map[string]promptguard.Fitted, len(items))
	for i, it := range items {
		out[it.Ref] = fitted[i]
	}
	return out, rep
}

// verdictLine guards a value of a line position outside the blocks (a title,
// a tag, an origin): ClampLine first (a line break would forge a line of its
// own), then Neutralize (no marker can open or close a block). No XML escape:
// the line is not inside an element, and the measured prompt showed titles
// unescaped — the shape dream's clampField has, for the same reason.
func verdictLine(s string) string {
	n, _ := promptguard.Neutralize(promptguard.ClampLine(s))
	return n
}

// verdictRefs renders the head of one block of the verdict prompt: its name
// line and its reference lines in their nonce block. tags is the block's tag
// list as the prompt shows it (addVerdictTags, already through verdictLine).
func verdictRefs(name, kind string, b *guard.VerdictBlock, partnerID, tags, nonce string) string {
	gl := verdictLine
	var z []string
	z = append(z, "Titel: "+gl(promptTitle(b.Title)))
	z = append(z, "Typ: "+gl(b.TypeName)+" · Kategorie: "+gl(b.Category)+" · Tags: "+tags)
	z = append(z, "Angelegt: "+b.CreatedAt.UTC().Format("2006-01-02 15:04")+" UTC")
	z = append(z, "Herkunft: "+renderOrigin(b.Origin))
	if b.SupersededBy != "" {
		z = append(z, "Hinweis: dieser Block ist bereits durch einen anderen ersetzt (supersedes).")
	}
	var links []string
	for i := len(b.Links) - 1; i >= 0; i-- { // oldest of the shown first, as measured
		l := b.Links[i]
		arrow := "←"
		if l.Out {
			arrow = "→"
		}
		rel := relDE[l.Relationship]
		if rel == "" {
			rel = gl(l.Relationship)
		}
		target := "„" + gl(promptTitle(l.OtherTitle)) + "“ (" + l.OtherCreated.UTC().Format("2006-01-02") + ")"
		if l.OtherID == partnerID {
			target = "DEM ANDEREN BLOCK DIESES PAARS"
		}
		links = append(links, rel+" "+arrow+" "+target)
	}
	if len(links) == 0 {
		z = append(z, "Verknüpfungen: keine")
	} else {
		z = append(z, "Verknüpfungen: "+strings.Join(links, "; "))
	}
	if len(b.Neighbours) > 0 {
		nb := make([]string, 0, len(b.Neighbours))
		for _, v := range b.Neighbours {
			nb = append(nb, "„"+gl(promptTitle(v.Title))+"“ ("+v.CreatedAt.UTC().Format("2006-01-02")+")")
		}
		z = append(z, "Weitere ähnliche Blöcke im Bestand: "+strings.Join(nb, "; "))
	}
	// The reference lines are foreign text as much as the content: they ride
	// in a nonce block of their own (kind "<side>-bezuege"), so the rule's
	// "data only" covers them — not only the line clamp (review 2026-12-16).
	return "=== " + name + " ===\n" + promptguard.Wrap(nonce, kind+"-bezuege", strings.Join(z, "\n"))
}

// splitVerdictRoom fits the two contents of a verdict prompt when C cannot
// keep a cut beside N whole: the room the fixed part leaves is split, C keeps
// up to half of it (all it needs when it needs less), N is cut to the rest,
// and C then takes what N leaves. Each cut is the longest whose rendering
// fits (promptguard.CutToFit), counted like promptguard.Fit counts them; a
// content that cannot keep its floor is left out (the caller asks nothing).
//
// N's share is held between the shortest rendering each content can have
// (shortestVerdictRendering): never below N's, never above what leaves C
// its own. A half split alone gave C half the room before it knew what N's
// shortest cut needs, so where the room held both shortest cuts a dense N
// beside a plain C (or a plain N beside a dense C) was left out and the pair
// recorded as not asked (review of #743). Where both fit their halves the
// split is the half split it was.
func splitVerdictRoom(fixed int, in, ic promptguard.Item, budget int) (fn, fc promptguard.Fitted, rep promptguard.Report) {
	rep = promptguard.Report{Budget: budget}
	size := func(it promptguard.Item, text string) int { return utf8.RuneCountInString(it.Render(text)) }
	fit := func(it promptguard.Item, room int) promptguard.Fitted {
		if size(it, it.Shown) <= room {
			return promptguard.Fitted{Text: it.Shown, Keep: -1}
		}
		text, keep, ok := promptguard.CutToFit(it, room)
		if !ok {
			rep.Dropped++
			rep.DroppedRefs = append(rep.DroppedRefs, it.Ref)
			return promptguard.Fitted{Dropped: true, Keep: -1}
		}
		if keep < utf8.RuneCountInString(it.Source) {
			rep.Truncated++
		}
		return promptguard.Fitted{Text: text, Keep: keep}
	}
	room := budget - fixed
	share := room - min(size(ic, ic.Shown), room/2)
	if least, leastC := shortestVerdictRendering(in), shortestVerdictRendering(ic); least+leastC <= room {
		share = min(max(share, least), room-leastC)
	}
	fn = fit(in, share)
	if fn.Dropped {
		// C is left out with N: counted like N, so the no-call warning
		// reports both contents (review of #743).
		rep.Dropped++
		rep.DroppedRefs = append(rep.DroppedRefs, ic.Ref)
		return fn, promptguard.Fitted{Dropped: true, Keep: -1}, rep
	}
	fc = fit(ic, room-size(in, fn.Text))
	if !fc.Dropped {
		rep.Runes = fixed + size(in, fn.Text) + size(ic, fc.Text)
	}
	return fn, fc, rep
}

// shortestVerdictRendering is the fewest runes a content of the verdict
// prompt renders in: shown at its cap or whole, or cut at its floor with its
// marker, whichever is shortest (a cut's rendering grows with every rune it
// keeps, promptguard.CutToFit). Below that room splitVerdictRoom's fit leaves
// the content out.
func shortestVerdictRendering(it promptguard.Item) int {
	src := it.Source
	if src == "" {
		src = it.Shown
	}
	least := utf8.RuneCountInString(it.Render(it.Shown))
	if src != it.Shown {
		least = min(least, utf8.RuneCountInString(it.Render(src)))
	}
	if runes := []rune(src); max(it.Floor, 0) < len(runes) {
		least = min(least, utf8.RuneCountInString(it.Render(string(runes[:max(it.Floor, 0)])+it.Marker)))
	}
	return least
}

// verdictItem is the content of one block of the verdict prompt as an item
// of its budget pass: shown whole up to guardVerdictContentCap runes, else
// cut there with the German marker naming the whole length; a cut the budget
// makes is a prefix of the whole content with the same marker (one marker,
// never a second behind the cap's).
func verdictItem(kind string, b *guard.VerdictBlock, nonce string) promptguard.Item {
	content := []rune(b.Content)
	marker := fmt.Sprintf("\n[… gekürzt, Gesamtlänge %d Zeichen]", len(content))
	shown := b.Content
	if len(content) > guardVerdictContentCap {
		shown = string(content[:guardVerdictContentCap]) + marker
	}
	return promptguard.Item{
		Ref:    kind,
		Shown:  shown,
		Source: b.Content,
		Render: func(text string) string { return verdictContent(kind, b, text, nonce) },
		Marker: marker,
		Floor:  promptguard.MinCutRunes - utf8.RuneCountInString(marker),
	}
}

// verdictContent is the one rendering of a block's content in the verdict
// prompt with the given text: the head line — "hier gekürzt" for any text
// but the whole content — and the text in its nonce block. It follows the
// block's reference lines (verdictRefs).
func verdictContent(kind string, b *guard.VerdictBlock, text, nonce string) string {
	total := utf8.RuneCountInString(b.Content)
	head := fmt.Sprintf("Inhalt (%d Zeichen):", total)
	if text != b.Content {
		head = fmt.Sprintf("Inhalt (%d Zeichen, hier gekürzt):", total)
	}
	return "\n" + head + "\n" + promptguard.Wrap(nonce, kind, promptguard.GuardText(text))
}

func renderOrigin(o guard.VerdictOrigin) string {
	gl := verdictLine
	var parts []string
	for _, kv := range [][2]string{{"Quelle", o.Source}, {"Art", o.Kind}, {"Plattform", o.Platform}, {"Belegdatum", o.EvidenceDate}} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+": "+gl(kv[1]))
		}
	}
	if o.Session != "" {
		s := o.Session
		if len(s) > 8 {
			s = s[:8]
		}
		parts = append(parts, "Sitzung: "+gl(s))
	}
	if o.Part != "" && o.Parts != "" {
		parts = append(parts, "Teil "+gl(o.Part)+" von "+gl(o.Parts))
	}
	if len(parts) == 0 {
		return "—"
	}
	return strings.Join(parts, " · ")
}
