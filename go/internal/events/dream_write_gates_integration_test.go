//go:build integration

package events

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// The dream write gates as settings, end to end: a settings row (config.Build,
// the override path every context_settings row takes) → the scheduler's
// per-cycle router (newRouter) → one real dream cycle (runDreamCycle →
// RunDreamCycle: pick, temporal review, RRF candidate search, link
// evaluation, recurrence confirm, WriteLinks) → the row in
// context_dream_links. Only the chat wire is a stand-in: an OpenAI-compatible
// httptest server, so the decide path gets real top-logprobs on the wire.
//
// Each case runs the same cycle twice on a fresh database — once on the
// shipped defaults and once with ONE gate key changed — and the answer the
// fake gives sits just below the old gate (above it for the one key whose
// lower side the argmax rule already closes), so the key alone decides
// whether the link or verdict is written.

const (
	wgScope   = "wgates-it"
	wgKeyword = "wgatekey"

	wgSrcID    = "019d0000-0000-7000-9000-0000000e0b01" // S, the dreamed block
	wgTopID    = "019d0000-0000-7000-9000-0000000e0b02" // topical candidate
	wgFactID   = "019d0000-0000-7000-9000-0000000e0b03" // factual candidate (other category: V10 keeps it factual)
	wgCausalID = "019d0000-0000-7000-9000-0000000e0b04" // causal candidate (S predates it: V9)
	wgSupID    = "019d0000-0000-7000-9000-0000000e0b05" // supersedes candidate (same category, older, similar title: V8)
	wgRecurID  = "019d0000-0000-7000-9000-0000000e0b06" // recurrence partner (shared temporal value, title sim > 0.5)
)

// The system-prompt markers the fake tells the dream calls apart by.
const (
	wgMarkDecideEval  = "Classify the relationship between a source block and ONE candidate block"
	wgMarkDecideRecur = "A = recurrent, B = supersedes, C = none"
	wgMarkGenRecur    = `Output JSON: {"verdict"`
	wgMarkGenEval     = "source block and candidate blocks"
)

// wgAnswers is what the fake model says in one cycle.
type wgAnswers struct {
	// eval is the generating link evaluation's answer (JSON array).
	eval string
	// decideEval maps a candidate id to its first-token distribution over
	// A..E; a candidate not in the map answers none.
	decideEval map[string]map[string]float64
	// recur is the generating recurrence verdict for the partner (JSON).
	recur string
	// decideRecur is the partner's distribution over A..C.
	decideRecur map[string]float64
	// duringEval runs while the generating link evaluation is answered.
	duringEval func(pool *pgxpool.Pool)
}

// wgVec is the one vector of every fixture block and of the cached keyword:
// cosine 1.0 in the RRF vector arm, so the candidate set does not depend on
// the prose.
func wgVec() pgvec.Vector {
	v := make([]float32, 1024)
	for i := range v {
		v[i] = 0.02
	}
	return pgvec.NewVector(v)
}

// wgBlock inserts one fixture block. embedded=false leaves the embedding NULL
// (not pickable, no vector-arm hit); pickable=false parks it behind a far
// cooldown. Every block carries quality 1.0, so a link's weighted confidence
// equals its raw one and the supersedes snapshot gate (weighted ≥ 0.7) reads
// the same number the write gate read.
func wgBlock(t *testing.T, pool *pgxpool.Pool, id, category, title string, created time.Time, embedded, pickable bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_blocks (id, category, title, content, scope, created_at, updated_at)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6, $6)`,
		id, category, title, "notes on "+title, wgScope, created); err != nil {
		t.Fatalf("insert block %s: %v", id, err)
	}
	var emb any
	if embedded {
		emb = wgVec()
	}
	var keywords []string
	cooldown := "now() + interval '30 days'"
	if pickable {
		keywords = []string{wgKeyword}
		cooldown = "NULL"
	}
	if _, err := pool.Exec(ctx,
		`UPDATE context_blocks SET embedding = $2, dream_keywords = $3::text[],
		        dream_cooldown_until = `+cooldown+`, sensitivity = 'internal', quality_score = 1.0
		 WHERE id = $1::uuid`, id, emb, keywords); err != nil {
		t.Fatalf("arm block %s: %v", id, err)
	}
}

// wgSeed writes S, the four evaluation candidates and the recurrence partner.
func wgSeed(t *testing.T, pool *pgxpool.Pool, embedModel string) {
	t.Helper()
	at := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	wgBlock(t, pool, wgSrcID, "decisions", "Weekly Sync Session Report", at, true, true)
	wgBlock(t, pool, wgTopID, "decisions", "Deployment checklist notes", at.Add(24*time.Hour), true, false)
	wgBlock(t, pool, wgFactID, "projects", "Configuration parameter rollout", at.Add(24*time.Hour), true, false)
	wgBlock(t, pool, wgCausalID, "projects", "Migration after the decision", at.Add(48*time.Hour), true, false)
	wgBlock(t, pool, wgSupID, "decisions", "Weekly Sync Session Report A", at.Add(-10*24*time.Hour), true, false)
	recurAt := at.Add(-time.Hour) // same day as S (shared temporal values), older (V8 for a supersedes verdict)
	wgBlock(t, pool, wgRecurID, "decisions", "Weekly Sync Session Report B", recurAt, false, false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var content string
	if err := pool.QueryRow(ctx, `SELECT content FROM context_blocks WHERE id = $1::uuid`, wgRecurID).Scan(&content); err != nil {
		t.Fatalf("read partner content: %v", err)
	}
	// The partner's temporal values through the store write path; S gets the
	// same created_at values from the cycle's own temporal step.
	if applied, err := store.PopulateTemporal(ctx, pool, wgRecurID, content, nil, recurAt); err != nil || !applied {
		t.Fatalf("populate partner temporal: applied=%v err=%v", applied, err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_embed_cache (text_hash, model, embedding, text_preview) VALUES ($1, $2, $3, $4)`,
		embedcache.HashKey(embed.PrefixQuery, embed.PrefixQuery.Builtin(), wgKeyword), embedModel, wgVec(), wgKeyword); err != nil {
		t.Fatalf("seed keyword embed cache: %v", err)
	}
}

// wgChoice renders one OpenAI chat completion: content, and — when probs is
// set — the first token's top-logprobs.
func wgChoice(content string, probs map[string]float64) string {
	type top struct {
		Token   string  `json:"token"`
		Logprob float64 `json:"logprob"`
	}
	choice := map[string]any{
		"message":       map[string]string{"role": "assistant", "content": content},
		"finish_reason": "stop",
	}
	if probs != nil {
		labels := make([]string, 0, len(probs))
		for l := range probs {
			labels = append(labels, l)
		}
		sort.Strings(labels)
		tops := make([]top, 0, len(labels))
		for _, l := range labels {
			if probs[l] > 0 {
				tops = append(tops, top{Token: l, Logprob: math.Log(probs[l])})
			}
		}
		choice["logprobs"] = map[string]any{"content": []map[string]any{
			{"token": content, "logprob": tops[0].Logprob, "top_logprobs": tops},
		}}
	}
	body, _ := json.Marshal(map[string]any{
		"id": "wg", "model": "m-wgates-it",
		"choices": []any{choice},
		"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 1},
	})
	return string(body)
}

// wgFake is the OpenAI-compatible stand-in for the dream model.
func wgFake(t *testing.T, pool *pgxpool.Pool, a wgAnswers) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &req)
		var system, user string
		for _, m := range req.Messages {
			switch m.Role {
			case "system":
				system = m.Content
			case "user":
				user = m.Content
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(system, wgMarkDecideEval):
			probs := map[string]float64{"E": 0.95, "D": 0.05}
			for id, p := range a.decideEval {
				if strings.Contains(user, "<candidate>\nID: "+id+"\n") {
					probs = p
				}
			}
			fmt.Fprint(w, wgChoice(wgArgmax(probs), probs))
		case strings.Contains(system, wgMarkDecideRecur):
			probs := a.decideRecur
			if probs == nil || !strings.Contains(user, "block_b: id="+wgRecurID) {
				probs = map[string]float64{"C": 0.95, "A": 0.05}
			}
			fmt.Fprint(w, wgChoice(wgArgmax(probs), probs))
		case strings.Contains(system, wgMarkGenRecur):
			verdict := a.recur
			if verdict == "" || !strings.Contains(user, "block_b: id="+wgRecurID) {
				verdict = `{"verdict":"none","pattern":"none","confidence":0.9}`
			}
			fmt.Fprint(w, wgChoice(verdict, nil))
		case strings.Contains(system, wgMarkGenEval):
			if a.duringEval != nil {
				a.duringEval(pool)
			}
			eval := a.eval
			if eval == "" {
				eval = "[]"
			}
			fmt.Fprint(w, wgChoice(eval, nil))
		default: // temporal review: no findings
			fmt.Fprint(w, wgChoice("{}", nil))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// wgArgmax is the label the model "answers" — the most probable one.
func wgArgmax(probs map[string]float64) string {
	best, bestP := "", -1.0
	labels := make([]string, 0, len(probs))
	for l := range probs {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	for _, l := range labels {
		if probs[l] > bestP {
			best, bestP = l, probs[l]
		}
	}
	return best
}

// wgLink is one row of context_dream_links as the cycle left it.
type wgLink struct {
	rel string
	raw float64
}

// wgCycle runs one dream cycle on a fresh database under the given settings
// rows and returns the links the source ended up with, by target.
func wgCycle(t *testing.T, overrides []config.Override, a wgAnswers) (map[string]wgLink, *pgxpool.Pool) {
	t.Helper()
	return wgCycleOn(t, `{"default":{"model":"m-wgates-it"}}`, nil, overrides, a)
}

// wgCycleOn is wgCycle with the model_map of the one backend row, as the
// table holds it, and its extra_body.
func wgCycleOn(t *testing.T, modelMap string, extraBody map[string]any, overrides []config.Override, a wgAnswers) (map[string]wgLink, *pgxpool.Pool) {
	t.Helper()
	mm, err := backends.ReadModelMap("wgates-it", []byte(modelMap))
	if err != nil {
		t.Fatalf("model_map: %v", err)
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	srv := wgFake(t, pool, a)
	row := backends.Backend{
		ID: "wgates-it", Name: "wgates-it", Host: srv.URL, Protocol: backends.ProtocolOpenAI,
		Trust: backends.TrustFull, Locality: "lan",
		Roles:    []string{backends.RoleDream, backends.RoleEmbed},
		ModelMap: mm, ExtraBody: extraBody,
		Priority: 100, Enabled: true,
	}
	wgSeed(t, pool, row.ModelFor(backends.RoleEmbed).Model)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{row})

	// The env base must validate, or Build withdraws every override
	// ("validation failed on non-overridden fields").
	t.Setenv("CONTEXT_DB_PASSWORD", "wgates-test")
	cfg, issues := config.Build(overrides, nil)
	if config.HasErrors(issues) {
		t.Fatalf("settings build: %+v", issues)
	}
	for _, is := range issues {
		t.Logf("settings build issue: %s: %s", is.Field, is.Msg)
	}
	s := NewScheduler(pool, config.NewStore(cfg), bpool, StartupConfig{})
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	s.SetBlocktypeRegistry(reg)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	s.SetDispatcher(d)

	if _, err := s.runDreamCycle(cfg, s.newRouter(cfg, store.GlobalScope), []string{wgScope}); err != nil {
		t.Fatalf("dream cycle: %v", err)
	}

	rows, err := pool.Query(ctx,
		`SELECT target_block_id::text, relationship, raw_confidence FROM context_dream_links
		 WHERE source_block_id = $1::uuid`, wgSrcID)
	if err != nil {
		t.Fatalf("read links: %v", err)
	}
	out := map[string]wgLink{}
	for _, r := range wgCollect(t, rows) {
		out[r.target] = wgLink{rel: r.rel, raw: r.raw}
	}
	return out, pool
}

type wgRow struct {
	target, rel string
	raw         float64
}

func wgCollect(t *testing.T, rows pgx.Rows) []wgRow {
	t.Helper()
	defer rows.Close()
	var out []wgRow
	for rows.Next() {
		var r wgRow
		var raw float32
		if err := rows.Scan(&r.target, &r.rel, &raw); err != nil {
			t.Fatalf("scan link: %v", err)
		}
		r.raw = float64(raw)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read links: %v", err)
	}
	return out
}

// wgRetired reports whether the cycle retired the block as a dream snapshot.
func wgRetired(t *testing.T, pool *pgxpool.Pool, id string) bool {
	t.Helper()
	var lifecycle string
	var supersededBy *string
	if err := pool.QueryRow(context.Background(),
		`SELECT lifecycle_state, superseded_by::text FROM context_blocks WHERE id = $1::uuid`, id).
		Scan(&lifecycle, &supersededBy); err != nil {
		t.Fatalf("read lifecycle of %s: %v", id, err)
	}
	return lifecycle == "snapshot" || supersededBy != nil
}

// TestDreamWriteGateSettingsSwitchTheWrite is the red-first test of the gate
// settings: per key and per path, the changed setting — and only it — turns
// the write of a link or verdict on or off.
func TestDreamWriteGateSettingsSwitchTheWrite(t *testing.T) {
	decideAll := config.Override{Key: "dream.decide_mode", Value: "all"}
	gen := func(target, rel, conf string) string {
		return `[{"target_id":"` + target + `","type":"` + rel + `","confidence":` + conf + `}]`
	}
	cases := []struct {
		name    string
		key     string
		value   string
		decide  bool
		answers wgAnswers
		target  string
		rel     string
		raw     float64
		// lowered: the default leaves the write out and the setting lets it
		// in; otherwise the default writes it and the raised setting keeps it
		// out.
		lowered bool
	}{
		{name: "generated topical", key: "dream.min_confidence_topical", value: "0.65",
			answers: wgAnswers{eval: gen(wgTopID, "topical", "0.69")}, target: wgTopID, rel: "topical", raw: 0.69, lowered: true},
		{name: "generated factual", key: "dream.min_confidence_factual", value: "0.65",
			answers: wgAnswers{eval: gen(wgFactID, "factual", "0.69")}, target: wgFactID, rel: "factual", raw: 0.69, lowered: true},
		{name: "generated causal", key: "dream.min_confidence_causal", value: "0.65",
			answers: wgAnswers{eval: gen(wgCausalID, "causal", "0.69")}, target: wgCausalID, rel: "causal", raw: 0.69, lowered: true},
		{name: "generated supersedes (link evaluation)", key: "dream.min_confidence_supersedes", value: "0.65",
			answers: wgAnswers{eval: gen(wgSupID, "supersedes", "0.69")}, target: wgSupID, rel: "supersedes", raw: 0.69, lowered: true},
		{name: "generated supersedes (recurrence confirm)", key: "dream.min_confidence_supersedes", value: "0.65",
			answers: wgAnswers{recur: `{"verdict":"supersedes","pattern":"version-replacement","confidence":0.69}`},
			target: wgRecurID, rel: "supersedes", raw: 0.69, lowered: true},
		{name: "generated recurrent", key: "dream.min_confidence_recurrent", value: "0.75",
			answers: wgAnswers{recur: `{"verdict":"recurrent","pattern":"parallel","confidence":0.79}`},
			target: wgRecurID, rel: "recurrent", raw: 0.79, lowered: true},
		{name: "decided link", key: "dream.decide_min_confidence_link", value: "0.65", decide: true,
			answers: wgAnswers{decideEval: map[string]map[string]float64{wgTopID: {"D": 0.69, "E": 0.31}}},
			target: wgTopID, rel: "topical", raw: 0.69, lowered: true},
		{name: "decided supersedes (link evaluation)", key: "dream.decide_min_confidence_supersedes", value: "0.65", decide: true,
			answers: wgAnswers{decideEval: map[string]map[string]float64{wgSupID: {"A": 0.69, "E": 0.31}}},
			target: wgSupID, rel: "supersedes", raw: 0.69, lowered: true},
		{name: "decided supersedes (recurrence confirm)", key: "dream.decide_min_confidence_supersedes", value: "0.65", decide: true,
			answers: wgAnswers{decideRecur: map[string]float64{"B": 0.69, "C": 0.31}},
			target: wgRecurID, rel: "supersedes", raw: 0.69, lowered: true},
		// 1 − P(none) below 0.5 makes none the argmax, which writes no verdict
		// whatever the gate: this key is switched from above.
		{name: "decided recurrent", key: "dream.decide_min_confidence_recurrent", value: "0.6", decide: true,
			answers: wgAnswers{decideRecur: map[string]float64{"A": 0.55, "C": 0.45}},
			target: wgRecurID, rel: "recurrent", raw: 0.55, lowered: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var base []config.Override
			if tc.decide {
				base = append(base, decideAll)
			}
			changed := append(append([]config.Override(nil), base...), config.Override{Key: tc.key, Value: tc.value})

			defLinks, _ := wgCycle(t, base, tc.answers)
			setLinks, setPool := wgCycle(t, changed, tc.answers)

			wrote := func(links map[string]wgLink) bool {
				l, ok := links[tc.target]
				return ok && l.rel == tc.rel && math.Abs(l.raw-tc.raw) < 1e-6
			}
			if tc.lowered {
				if wrote(defLinks) {
					t.Fatalf("on the defaults the %s link at %v was written (%+v) — the case does not sit below the old gate", tc.rel, tc.raw, defLinks)
				}
				if !wrote(setLinks) {
					t.Fatalf("with %s=%s the %s link at %v was not written: links %+v", tc.key, tc.value, tc.rel, tc.raw, setLinks)
				}
			} else {
				if !wrote(defLinks) {
					t.Fatalf("on the defaults the %s link at %v was not written (%+v) — the case does not sit above the old gate", tc.rel, tc.raw, defLinks)
				}
				if wrote(setLinks) {
					t.Fatalf("with %s=%s the %s link at %v was still written: links %+v", tc.key, tc.value, tc.rel, tc.raw, setLinks)
				}
			}
			// A lowered supersedes write gate writes the link but retires
			// nothing: the snapshot gate is its own number (weighted ≥ 0.7,
			// store.SupersedesSnapshotConfidence), and quality 1.0 makes the
			// weighted confidence the raw 0.69 here.
			if tc.rel == "supersedes" && wgRetired(t, setPool, tc.target) {
				t.Fatalf("with %s=%s the supersedes link at %v retired its target — the write gate moved the snapshot gate", tc.key, tc.value, tc.raw)
			}
		})
	}
}

// TestDreamTypeOnlyLinkMeetsItsGateAtTheFloor is the dream.link_floor_confidence
// interplay through the same production path (issue #625): a link the model
// named WITHOUT a strength signal has the link floor (0.9) as its confidence,
// and a gate above the floor drops it like an explicit 0.9. Before, it was
// written at the raised gate.
func TestDreamTypeOnlyLinkMeetsItsGateAtTheFloor(t *testing.T) {
	answers := wgAnswers{eval: `[{"target_id":"` + wgTopID + `","type":"topical"}]`}
	defLinks, _ := wgCycle(t, nil, answers)
	setLinks, _ := wgCycle(t, []config.Override{{Key: "dream.min_confidence_topical", Value: "0.95"}}, answers)

	if l, ok := defLinks[wgTopID]; !ok || l.rel != "topical" || math.Abs(l.raw-0.9) > 1e-6 {
		t.Fatalf("on the defaults the type-only link must be written at the link floor 0.9: %+v", defLinks)
	}
	if l, ok := setLinks[wgTopID]; ok {
		t.Fatalf("with dream.min_confidence_topical=0.95 the type-only link at the floor 0.9 must not be written: %+v", l)
	}
}

// TestDreamTypeOnlySupersedesRetiresNothingAboveTheFloor: at a supersedes
// gate of 1 a type-only supersedes was written at 1 and retired its target.
func TestDreamTypeOnlySupersedesRetiresNothingAboveTheFloor(t *testing.T) {
	answers := wgAnswers{eval: `[{"target_id":"` + wgSupID + `","type":"supersedes"}]`}
	defLinks, defPool := wgCycle(t, nil, answers)
	if l := defLinks[wgSupID]; l.rel != "supersedes" || !wgRetired(t, defPool, wgSupID) {
		t.Fatalf("premise: on the defaults a type-only supersedes retires its target, links %+v", defLinks)
	}
	setLinks, setPool := wgCycle(t, []config.Override{{Key: "dream.min_confidence_supersedes", Value: "1"}}, answers)
	if l, ok := setLinks[wgSupID]; ok || wgRetired(t, setPool, wgSupID) {
		t.Fatalf("at a supersedes gate of 1 the type-only answer was written (%+v) or retired its target", l)
	}
}

// TestDreamLinkIsGatedAsWritten: a factual link between two blocks of one
// category is written as topical, so the topical gate decides over it,
// whichever of the two gates is the higher one (issue #625).
func TestDreamLinkIsGatedAsWritten(t *testing.T) {
	answer := func(conf string) wgAnswers {
		return wgAnswers{eval: `[{"target_id":"` + wgTopID + `","type":"factual","confidence":` + conf + `}]`}
	}
	below, _ := wgCycle(t, []config.Override{{Key: "dream.min_confidence_factual", Value: "0.5"}}, answer("0.6"))
	if l, ok := below[wgTopID]; ok {
		t.Errorf("factual gate 0.5, topical 0.7: the link at 0.6 was written as %s %v, below the topical gate", l.rel, l.raw)
	}
	above, _ := wgCycle(t, []config.Override{{Key: "dream.min_confidence_factual", Value: "0.9"}}, answer("0.8"))
	if l, ok := above[wgTopID]; !ok || l.rel != "topical" || math.Abs(l.raw-0.8) > 1e-6 {
		t.Errorf("factual gate 0.9, topical 0.7: the link at 0.8 is topical above its gate, written %+v", above)
	}
}

// TestDreamLinkIsGatedAtTheCategoryItIsWrittenWith: the candidate moves into
// the source's category while the model answers. The evaluation gated the link
// as factual, the write turns it into a topical one: it meets the topical
// gate there.
func TestDreamLinkIsGatedAtTheCategoryItIsWrittenWith(t *testing.T) {
	move := func(pool *pgxpool.Pool) {
		if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET category = 'decisions' WHERE id = $1::uuid`, wgFactID); err != nil {
			t.Errorf("move the candidate: %v", err)
		}
	}
	setting := []config.Override{{Key: "dream.min_confidence_factual", Value: "0.5"}}
	for conf, want := range map[string]string{"0.6": "", "0.8": "topical"} {
		links, _ := wgCycle(t, setting, wgAnswers{duringEval: move,
			eval: `[{"target_id":"` + wgFactID + `","type":"factual","confidence":` + conf + `}]`})
		if l := links[wgFactID]; l.rel != want {
			t.Errorf("a factual link at %s to a block that became the source's sibling: %+v, want %q", conf, l, want)
		}
	}
}

// TestDreamRecurrenceVerdictAboveOneIsDropped: a model that answers the
// recurrence confirm in percent handed WriteLinks a link of confidence 95. The
// table's CHECK refused it, and with it the whole batch: the links of the
// evaluation were lost too. The verdict alone is dropped now.
func TestDreamRecurrenceVerdictAboveOneIsDropped(t *testing.T) {
	links, _ := wgCycle(t, nil, wgAnswers{
		eval:  `[{"target_id":"` + wgTopID + `","type":"topical","confidence":0.9}]`,
		recur: `{"verdict":"recurrent","pattern":"parallel","confidence":95}`,
	})
	if l, ok := links[wgRecurID]; ok {
		t.Errorf("a recurrent verdict at 95 was written: %+v", l)
	}
	if l := links[wgTopID]; l.rel != "topical" || math.Abs(l.raw-0.9) > 1e-6 {
		t.Errorf("the evaluation's link next to it: %+v, want topical 0.9", links)
	}
}

// TestDreamGatesOfTheAnsweringRow: the gates in the row's model_map decide
// over its answers, over the settings; a gate the row does not name stays the
// setting's, and a gates object the row should not hold (null, written past
// the API) leaves every answer at the settings.
func TestDreamGatesOfTheAnsweringRow(t *testing.T) {
	answers := wgAnswers{
		eval: `[{"target_id":"` + wgTopID + `","type":"topical","confidence":0.6},` +
			`{"target_id":"` + wgCausalID + `","type":"causal","confidence":0.6}]`,
		recur: `{"verdict":"recurrent","pattern":"parallel","confidence":0.6}`,
	}
	settings := []config.Override{{Key: "dream.min_confidence_topical", Value: "0.95"}}
	row, _ := wgCycleOn(t, `{"default":{"model":"m-wgates-it","gates":{"dream.min_confidence_topical":0.55,"dream.min_confidence_recurrent":0.5}}}`, nil, settings, answers)
	if l := row[wgTopID]; l.rel != "topical" || math.Abs(l.raw-0.6) > 1e-6 {
		t.Errorf("topical at the row's 0.55: %+v", row)
	}
	if l := row[wgRecurID]; l.rel != "recurrent" || math.Abs(l.raw-0.6) > 1e-6 {
		t.Errorf("recurrent at the row's 0.5: %+v", row)
	}
	if l, ok := row[wgCausalID]; ok {
		t.Errorf("causal meets the setting's 0.7, the row names none: written %+v", l)
	}
	bad, _ := wgCycleOn(t, `{"default":{"model":"m-wgates-it","gates":{"dream.min_confidence_topical":null}}}`, nil, nil, answers)
	if len(bad) != 0 {
		t.Errorf("a null gate let answers through: %+v", bad)
	}
}

// TestDreamLinkFloorSettingReachesTheCycle: the setting is the confidence of
// a type-only link, above its gate and below it, 0 included.
func TestDreamLinkFloorSettingReachesTheCycle(t *testing.T) {
	answers := wgAnswers{eval: `[{"target_id":"` + wgTopID + `","type":"topical"}]`}
	for floor, want := range map[string]float64{"0.75": 0.75, "0.6": 0, "0": 0} {
		links, _ := wgCycle(t, []config.Override{{Key: "dream.link_floor_confidence", Value: floor}}, answers)
		if l := links[wgTopID]; math.Abs(l.raw-want) > 1e-6 {
			t.Errorf("floor %s at the default gate 0.7: link %+v, want raw %v (0 = none)", floor, l, want)
		}
	}
}

// TestDreamRowNamesTheModelTheRequestCarried (#708): the dream's log rows of
// a row whose extra_body sets model name that model.
func TestDreamRowNamesTheModelTheRequestCarried(t *testing.T) {
	_, pool := wgCycleOn(t, `{"default":{"model":"m-wgates-it"}}`, map[string]any{"model": "sent"}, nil, wgAnswers{})
	deadline := time.Now().Add(10 * time.Second)
	for {
		var model string
		err := pool.QueryRow(context.Background(), `SELECT model FROM context_llm_log WHERE pipeline = 'dream-eval'`).Scan(&model)
		if err == nil {
			if model != "sent" {
				t.Errorf("the dream-eval row names %q, the request asked for sent", model)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no dream-eval row: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
