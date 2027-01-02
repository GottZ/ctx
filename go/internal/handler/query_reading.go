package handler

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
)

// A question with a time can be read in two ways: it asks for what was in that
// time, or the time stands beside what it asks for. The two want different
// sources, and the model that judges it is not always sure (issue #980). So
// where it is not, the question is ranked both ways and the places of the
// answer are divided by the probability it gave (llm.PeriodReading).

// reading is one way to rank a question, and what became of it.
type reading struct {
	// times are those of the question. Their periods (llm.Periods) are what
	// the full text, the reranker and the second gravity rank by; a reading
	// without one ranks the question as it was typed.
	times *llm.TemporalResult
	terms string // the full-text terms of times

	results     []rrf.SearchResult
	selector    rrf.SelectorDecision
	arms        []rrf.ArmRow // of a measurement (arm_ranks), as fusionOrder
	fusionOrder []string
	err         error // of the fusion
	empty       bool  // no candidate speaks of a day of the periods

	reranked     bool // a reranker answered
	uncalibrated bool // rerank.confident_threshold is not for its model
}

// rankQuestion ranks the question by the readings its times leave: as typed,
// by its period, or by both at the same time, the first places of the answer
// from the period and the others from the question as typed (sharedResults).
// fused is called once, when the fusions are through and before a reranker is
// asked. The error is that of the fusion.
//
// Where no candidate speaks of a day of the period, the period has nothing to
// put in front, and the question as typed has all places (speaksOf). So it has
// where what the period would put there is about something else (holdsTopic).
//
// What fails takes no place: where the period's reading is not finished, by its
// fusion or by its reranker beside one that answered, the question as typed
// has all places, and where the reranker fails for the question as typed, its
// order before the reranker, as for a question without a time.
//
// A measurement of the fusion (arm_ranks) reports one fusion, so its places are
// not divided.
func (h *QueryHandler) rankQuestion(ctx context.Context, in *rankInput, typed *reading, fused func()) (*reading, error) {
	times, places := typed.times.PeriodReading(in.limit)
	if in.armRanks && places < in.limit {
		places = 0
	}
	period := &reading{times: times, terms: llm.TemporalFTSTerms(times)}
	if places > 0 {
		slog.Info("question ranked by its period", "places", places, "limit", in.limit, "request_id", in.requestID)
	}

	fuse := func(r *reading) { h.fuseReading(ctx, in, r) }
	together(fuse, readings(typed, period, places, in.limit)...)
	if places > 0 && period.err != nil {
		slog.Warn("the fusion by the question's period failed, it is ranked as typed", "error", period.err, "request_id", in.requestID)
		if places == in.limit {
			fuse(typed)
		}
		places = 0
	}
	if places < in.limit && typed.err != nil {
		return nil, typed.err
	}
	fused()

	rank := func(r *reading) { h.rankReading(ctx, in, r) }
	together(rank, readings(typed, period, places, in.limit)...)
	// asTyped gives up the period's places: the question as typed has all of
	// them, and where it had none yet, it is ranked now.
	asTyped := func() (*reading, error) {
		if places == in.limit {
			if fuse(typed); typed.err != nil {
				return nil, typed.err
			}
			rank(typed)
		}
		return typed, nil
	}
	switch {
	case places == 0:
		return typed, nil
	case period.empty:
		slog.Info("no candidate speaks of the question's period, it is ranked as typed", "request_id", in.requestID)
		return asTyped()
	case places < in.limit && in.rerank.Enabled && (!typed.reranked || !period.reranked):
		return typed, nil
	case !h.holdsTopic(ctx, in, period, places):
		return asTyped()
	case places == in.limit:
		return period, nil
	}
	typed.results = sharedResults(period.results, typed.results, places)
	typed.uncalibrated = typed.uncalibrated || period.uncalibrated
	return typed, nil
}

// readings are those that have a place of limit, places of them the period's.
func readings(typed, period *reading, places, limit int) []*reading {
	switch places {
	case 0:
		return []*reading{typed}
	case limit:
		return []*reading{period}
	}
	return []*reading{typed, period}
}

// speaksOf reports whether one of the blocks speaks of a day of periods, by the
// dates of its content (content_times), which the gravity measures from. The
// day a block was made does not count: the review of a week is written behind
// it, and a note made in it that names no day gets no gravity either. Blocks
// whose dates cannot be read count as speaking of none.
func (h *QueryHandler) speaksOf(ctx context.Context, blocks []rrf.SearchResult, periods []llm.TemporalDate, requestID string) bool {
	ids := make([]string, len(blocks))
	for i, b := range blocks {
		ids[i] = b.ID
	}
	dates, err := store.FetchContentTimes(ctx, h.pool, ids)
	if err != nil {
		slog.Warn("the dates of the candidates are unreadable, the period counts as empty", "error", err, "request_id", requestID)
		return false
	}
	for _, days := range dates {
		for _, day := range days {
			if slices.ContainsFunc(periods, func(p llm.TemporalDate) bool { return p.Holds(day) }) {
				return true
			}
		}
	}
	return false
}

// holdsTopic asks the model whether one of the blocks the period would put into
// the answer, the first places of its ranking, is about what the question asks
// and of its time. Where that is not judged, by an error, a timeout or an
// answer that is none, they count as about something else: the question as
// typed then has the answer it has without a period.
func (h *QueryHandler) holdsTopic(ctx context.Context, in *rankInput, period *reading, places int) bool {
	blocks := period.results[:min(places, len(period.results))]
	entries, err := h.topicEntries(ctx, blocks)
	holds := false
	if err == nil {
		holds, err = h.temporalJudge(in.ar, in.cfg).HoldsTopic(ctx, rerankRequired(in.querySens, blocks, len(blocks)), in.question, period.times.Periods(), entries)
	}
	switch {
	case err != nil:
		slog.Warn("what the question's period holds was not judged, it is ranked as typed", "error", err, "request_id", in.requestID)
		markAbandonedWait(loggedRequest(ctx), err)
	case !holds:
		slog.Info("the question's period holds nothing it asks for, it is ranked as typed", "request_id", in.requestID)
	}
	return holds
}

// topicEntries are blocks with their days, as the judgement reads them, without
// those that are gone by now.
func (h *QueryHandler) topicEntries(ctx context.Context, blocks []rrf.SearchResult) ([]llm.TopicEntry, error) {
	ids := make([]string, len(blocks))
	for i, b := range blocks {
		ids[i] = b.ID
	}
	days, err := store.FetchBlockDays(ctx, h.pool, ids)
	if err != nil {
		return nil, err
	}
	entries := make([]llm.TopicEntry, 0, len(blocks))
	for _, b := range blocks {
		if d, ok := days[b.ID]; ok {
			entries = append(entries, llm.TopicEntry{ID: b.ID, Scope: b.Scope, Title: b.Title, Content: b.Content, Written: d.Made, Days: d.Named})
		}
	}
	return entries, nil
}

// sharedResults is one list of two: the first places of period, then typed in
// its order, then what period has left, which counts only where typed has too
// few to fill the answer. A block stands once, at its first place, with the
// scores of the reading that put it there.
func sharedResults(period, typed []rrf.SearchResult, places int) []rrf.SearchResult {
	places = min(places, len(period))
	out := make([]rrf.SearchResult, 0, len(period)+len(typed))
	seen := make(map[string]bool, len(period)+len(typed))
	for _, part := range [][]rrf.SearchResult{period[:places], typed, period[places:]} {
		for _, r := range part {
			if !seen[r.ID] {
				seen[r.ID] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// together runs do for every reading at the same time and returns when all are
// done. A panic in one is raised here, on the request's goroutine, where the
// request's recover is; in its own it would end the process.
func together(do func(*reading), rs ...*reading) {
	if len(rs) == 1 {
		do(rs[0])
		return
	}
	var wg sync.WaitGroup
	panics := make([]error, len(rs))
	for i, r := range rs {
		wg.Go(func() {
			defer func() {
				if rec := recover(); rec != nil {
					panics[i] = fmt.Errorf("%v\n%s", rec, debug.Stack())
				}
			}()
			do(r)
		})
	}
	wg.Wait()
	for _, p := range panics {
		if p != nil {
			panic(p)
		}
	}
}
