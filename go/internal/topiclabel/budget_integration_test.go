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
// them), the archived inputs render the prompt on the wire, and the echo gate does not
// index a credentials title the model never saw: a label that shares a word
// with it is written. The llmlog row keeps the whole core.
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
		return `{"label":"grafanakluster Verbund"}`, "fake-model", nil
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
	if row := w6State(t, pool, topic); row.label != "grafanakluster Verbund" {
		t.Errorf("label %q (stats %+v); want the label written: the credentials title it shares a word with was not in the prompt", row.label, st)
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
