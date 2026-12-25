//go:build integration

package topiclabel

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
)

//	go test -tags=integration -p 1 ./internal/topiclabel/ -run TestClusterLabelBudgetLeavesTitlesOutOfThePrompt -count=1 -v

// TestClusterLabelBudgetLeavesTitlesOutOfThePrompt (#733): a core of 30
// titles of 500 runes of ChatML openers outgrows BudgetClusterLabel. The call
// gets a prompt within the budget and the pass's report; the archive row
// still names every block read (the prompt's top tags are counted over all of
// them), the archived inputs render the prompt on the wire, and the label is
// written. The llmlog row keeps the whole core.
func TestClusterLabelBudgetLeavesTitlesOutOfThePrompt(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "w733label"
	var core []string
	titles := map[string]string{}
	for i := 0; i < 30; i++ {
		title := fmt.Sprintf("T%02d ", i) + labelText(labelKinds["openers"], 496)
		sens := "internal"
		if i == 29 {
			title = "T29 grafanakluster " + labelText(labelKinds["openers"], 481)
			sens = "credentials"
		}
		id := w6Block(t, pool, scope, title, sens, 7330+i)
		core = append(core, id)
		titles[id] = title
	}
	topic := w6Topic(t, pool, scope, core)

	var (
		calls        int
		system, user string
		blockIDs     []string
		arch         *llm.Archive
		budget       promptguard.Report
	)
	chat := func(_ context.Context, _ Deps, _ backends.Sensitivity, s, u string, ids []string, a *llm.Archive, b promptguard.Report) (string, string, error) {
		calls++
		system, user, blockIDs, arch, budget = s, u, ids, a, b
		return `{"label":"Verbund Übersicht"}`, "fake-model", nil
	}
	d := w6Deps(pool, &fakeChat{}, func(d *Deps) {
		d.Chat = chat
		d.Cfg.PromptMaxTitles = 30
	})
	st := Run(ctx, d, []string{scope})
	if calls != 1 || st.Labeled != 1 {
		t.Fatalf("calls %d, stats %+v; want one call and the topic labelled", calls, st)
	}
	if n := labelRunes(system, user); n > promptguard.BudgetClusterLabel {
		t.Errorf("the label prompt carries %d runes against a budget of %d", n, promptguard.BudgetClusterLabel)
	}
	if budget.Dropped == 0 || budget.Budget != promptguard.BudgetClusterLabel {
		t.Errorf("report %+v; want the titles the budget left out counted", budget)
	}
	var shown []string
	for _, id := range core {
		if strings.Contains(user, titles[id][:4]) {
			shown = append(shown, id)
		}
	}
	if len(shown) == 0 || len(shown) == len(core) || len(core)-len(shown) != budget.Dropped {
		t.Fatalf("the prompt shows %d of %d titles, %d counted as left out", len(shown), len(core), budget.Dropped)
	}
	if !slices.Equal(arch.BlockIDs, core) {
		t.Errorf("archive block ids %v, want every block read %v (their tags can stand in the prompt)", arch.BlockIDs, core)
	}
	if !slices.Equal(blockIDs, core) {
		t.Errorf("llmlog block ids %v, want the whole core", blockIDs)
	}
	in, ok := arch.Inputs.(labelInputs)
	if !ok || len(arch.Nonces) != 1 || buildUser(arch.Nonces[0], in.Core) != user {
		t.Error("the archived inputs do not render the prompt on the wire")
	}
	if row := w6State(t, pool, topic); row.label != "Verbund Übersicht" {
		t.Errorf("label %q (stats %+v); want the label written", row.label, st)
	}
}

// TestClusterLabelEchoGateIndexesTitlesTheBudgetLeftOut (review of #743): the
// prompt's top tags are counted over every block read, so an identifier of a
// credentials title the budget left out can stand in the prompt as a tag, and
// a label that echoes it carries it out. The echo gate indexes every
// sensitive title read, as before the budget pass: such a label is rejected
// and not written. Base (15971435): the gate indexed the titles the prompt
// shows only, and the label was written.
func TestClusterLabelEchoGateIndexesTitlesTheBudgetLeftOut(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "w743echo"
	var core []string
	var leftOut string
	for i := 0; i < 30; i++ {
		title := fmt.Sprintf("T%02d ", i) + labelText(labelKinds["openers"], 496)
		if i == 29 {
			leftOut = "T29 grafanakluster " + labelText(labelKinds["openers"], 481)
			core = append(core, w6Block(t, pool, scope, leftOut, "credentials", 7430+i, "grafanakluster"))
			continue
		}
		core = append(core, w6Block(t, pool, scope, title, "internal", 7430+i))
	}
	topic := w6Topic(t, pool, scope, core)

	var user string
	calls := 0
	chat := func(_ context.Context, _ Deps, _ backends.Sensitivity, _, u string, _ []string, _ *llm.Archive, _ promptguard.Report) (string, string, error) {
		calls++
		user = u
		return `{"label":"grafanakluster Verbund"}`, "fake-model", nil
	}
	d := w6Deps(pool, &fakeChat{}, func(d *Deps) {
		d.Chat = chat
		d.Cfg.PromptMaxTitles = 30
	})
	st := Run(ctx, d, []string{scope})
	if calls != 1 {
		t.Fatalf("calls %d, stats %+v; want one call", calls, st)
	}
	// Premise: the credentials title is not in the prompt, its identifier is,
	// as a tag.
	if strings.Contains(user, leftOut[:20]) || !strings.Contains(user, "Tags: grafanakluster") {
		t.Fatalf("premise: want the credentials title left out and its identifier among the tags; prompt of %d runes", labelRunes(user))
	}
	if st.RejectedEcho != 1 || st.Labeled != 0 {
		t.Errorf("stats %+v; want the label rejected by the echo gate", st)
	}
	if row := w6State(t, pool, topic); row.label == "grafanakluster Verbund" {
		t.Errorf("label %q written; want it rejected: it echoes a credentials title through the tags", row.label)
	}
}

// TestClusterLabelWithoutRoomQuiescesTheTopic (#733): a core whose tags alone
// outgrow BudgetClusterLabel (no cap holds a tag's length) gets no call; the
// topic is quiesced like an empty core instead of being picked again every
// interval. Base: the call went out with the prompt over its budget.
func TestClusterLabelWithoutRoomQuiescesTheTopic(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "w733label-noroom"
	huge := labelText(labelKinds["openers"], promptguard.BudgetClusterLabel)
	var core []string
	for i := 0; i < 3; i++ {
		core = append(core, w6Block(t, pool, scope, fmt.Sprintf("Kein Platz %d", i), "internal", 7360+i, huge))
	}
	w6Topic(t, pool, scope, core)
	chat := &fakeChat{}
	st := Run(ctx, w6Deps(pool, chat, nil), []string{scope})
	if chat.calls != 0 || st.Quiesced != 1 {
		t.Errorf("calls %d, quiesced %d; want no call and the topic quiesced", chat.calls, st.Quiesced)
	}
}

// TestClusterLabelPromptFitsTheLargestWindow (#745): the label prompt is
// held to the largest window of the digest rows below the pipeline's
// ceiling; a smaller row beside it cuts nothing more. Base: 24 titles of 500 runes went out at 13 700 runes to a row
// that holds 7 372.
func TestClusterLabelPromptFitsTheLargestWindow(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	const scope, window = "w745label", 4096
	var core []string
	for i := range 24 {
		core = append(core, w6Block(t, pool, scope, fmt.Sprintf("T%02d ", i)+labelText(labelKinds["prose"], 496), "internal", 7450+i))
	}
	w6Topic(t, pool, scope, core)
	row := func(id string, w int) backends.Backend {
		return backends.Backend{ID: id, Name: id, Host: "http://unused", Trust: backends.TrustFull, Enabled: true, NumCtx: w,
			Roles: []string{backends.RoleDigest}, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
	}
	runes, calls := 0, 0
	d := w6Deps(pool, &fakeChat{}, func(d *Deps) {
		d.Backends = backends.NewPool(nil, nil)
		d.Backends.SeedSnapshotForTest([]backends.Backend{row("smaller", 1024), row("row", window)})
		d.Cfg.PromptMaxTitles = len(core)
		d.Chat = func(_ context.Context, _ Deps, _ backends.Sensitivity, s, u string, _ []string, _ *llm.Archive, rep promptguard.Report) (string, string, error) {
			calls++
			runes = labelRunes(s, u)
			if rep.Budget != promptguard.RuneBudget(window) || rep.Dropped == 0 {
				t.Errorf("report %+v, want titles left out at the window's budget of %d", rep, promptguard.RuneBudget(window))
			}
			return `{"label":"Verbund Übersicht"}`, "fake-model", nil
		}
	})
	if st := Run(context.Background(), d, []string{scope}); calls != 1 || st.Labeled != 1 {
		t.Fatalf("calls %d, stats %+v; want one call and the topic labelled", calls, st)
	}
	if runes > promptguard.RuneBudget(window) {
		t.Errorf("%d runes in the prompt, the largest window holds %d", runes, promptguard.RuneBudget(window))
	}
}

// TestClusterLabelWithoutRoomOnASmallWindowIsAFailedAttempt (#745): a core
// that has a prompt at the pipeline's ceiling and none on the window of its
// row is not quiesced: that would take the topic out for good because of the
// pool. It is booked like the failed call the row answered the whole prompt
// with: stale and one attempt, so it is labelled when a row holds it at one of
// its next tries.
func TestClusterLabelWithoutRoomOnASmallWindowIsAFailedAttempt(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	const scope = "w745label-small"
	topic := w6Topic(t, pool, scope, []string{w6Block(t, pool, scope, "Verbund Speicher", "internal", 7480)})
	chat := &fakeChat{}
	run := func(window int) Stats {
		return Run(context.Background(), w6Deps(pool, chat, func(d *Deps) {
			d.Backends = backends.NewPool(nil, nil)
			d.Backends.SeedSnapshotForTest([]backends.Backend{{ID: "row", Name: "row", Host: "http://unused", Trust: backends.TrustFull,
				Enabled: true, NumCtx: window, Roles: []string{backends.RoleDigest}, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}})
		}), []string{scope})
	}
	if st := run(256); chat.calls != 0 || st.Failed != 1 || st.Quiesced != 0 {
		t.Fatalf("a window of 256 tokens: %d calls, %+v; want no call, one failed attempt", chat.calls, st)
	}
	if row := w6State(t, pool, topic); !row.stale || row.attempts != 1 {
		t.Errorf("topic %+v; want it stale with one attempt", row)
	}
	if st := run(32768); chat.calls != 1 || st.Labeled != 1 {
		t.Errorf("a window that holds it: %d calls, %+v; want it labelled", chat.calls, st)
	}
}
