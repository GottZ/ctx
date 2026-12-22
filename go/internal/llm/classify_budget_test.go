package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/promptguard"
)

// Issue #733: the audit's content cap counted raw runes, the prompt carries
// the block as Wrap renders it (a CGJ per "<|", per turn marker). 8 000 runes
// of ChatML openers rendered 12 166 runes of user prompt, 12 470 with the
// system prompt, against BudgetClassifyAudit (12 000).

// TestClassifyPromptStaysInItsBudget: every kind of text, with a short title
// and with one at the write path's 500-byte cap, renders within the budget.
// Base: nothing but ChatML openers 12 470 runes, 13 219 with the long title.
//
// Falsifying implementation: the base's cut of 8 000 raw runes.
func TestClassifyPromptStaysInItsBudget(t *testing.T) {
	for kind, unit := range renderedKinds {
		for _, titleRunes := range []int{5, 500} {
			title := renderedText(unit, titleRunes)
			user := buildClassifyUser(QuestionCredentials, title, renderedText(unit, 20000))
			if n := utf8.RuneCountInString(classifySystemPrompt) + utf8.RuneCountInString(user); n > promptguard.BudgetClassifyAudit {
				t.Errorf("%s, title of %d runes: the prompt renders %d runes against a budget of %d",
					kind, titleRunes, n, promptguard.BudgetClassifyAudit)
			}
		}
	}
}

// TestClassifyBudgetKeepsTheCapForProse: text that renders as it is keeps
// the whole cap; the budget cuts only what renders longer.
func TestClassifyBudgetKeepsTheCapForProse(t *testing.T) {
	content := renderedText(renderedKinds["prose"], 20000)
	user, rep := classifyPrompt(QuestionCredentials, renderedText(renderedKinds["prose"], 500), content, promptguard.BudgetClassifyAudit)
	if rep.Cut() || !strings.Contains(user, string([]rune(content)[:ClassifyContentLimit])+classifyTruncSuffix) {
		t.Errorf("prose at the cap: report %+v; want the cap's %d runes and the marker, nothing cut by the budget", rep, ClassifyContentLimit)
	}
	_, rep = classifyPrompt(QuestionCredentials, "t", renderedText(renderedKinds["openers"], 20000), promptguard.BudgetClassifyAudit)
	if rep.Truncated != 1 || rep.Dropped != 0 {
		t.Errorf("ChatML openers at the cap: report %+v, want the block cut once by the budget", rep)
	}
}

// TestClassifyBlockWithoutRoomIsNoVerdict: a title the budget cannot hold
// beside the content's floor leaves no prompt, and the error is the audit's
// no-verdict class (the block stays credentials, the run goes on).
func TestClassifyBlockWithoutRoomIsNoVerdict(t *testing.T) {
	user, rep := classifyPrompt(QuestionCredentials, strings.Repeat("<|", 6000), "content", promptguard.BudgetClassifyAudit)
	if user != "" || rep.Dropped != 1 {
		t.Errorf("title of 18 000 rendered runes: user %d runes, report %+v; want no prompt and the block dropped", utf8.RuneCountInString(user), rep)
	}
	if !strings.Contains(ErrClassifyNoRoom.Error(), "budget") || !errors.Is(ErrClassifyNoRoom, ErrClassifyParse) {
		t.Errorf("ErrClassifyNoRoom = %v, want it in the no-verdict class of ErrClassifyParse", ErrClassifyNoRoom)
	}
}

// TestClassifyBlockWithoutRoomMakesNoCall: the audit of a block whose title
// leaves no room makes no call and answers no verdict (the error class of an
// answer that is none). Base: the call went out with the prompt over its
// budget, and the answer was taken as a verdict.
func TestClassifyBlockWithoutRoomMakesNoCall(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"message":{"role":"assistant","content":"{\"answer\": false}"},"eval_count":1,"prompt_eval_count":1}`)
	}))
	defer srv.Close()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{
		ID: "audit", Name: "audit", Host: srv.URL, Protocol: backends.ProtocolOllama, Model: "m",
		Trust: backends.TrustFull, Locality: backends.LocalityLocal, Enabled: true, Roles: []string{backends.RoleClassify},
	}})
	_, err := ClassifyBlockBool(context.Background(), nil, bpool, QuestionCredentials, strings.Repeat("<|", 6000), "content",
		"00000000-0000-7000-8000-000000000733", "private", 0, testAdmission(t, dispatch.ClassBackground))
	if !errors.Is(err, ErrClassifyParse) {
		t.Errorf("err %v, want the no-verdict class (ErrClassifyParse)", err)
	}
	if calls != 0 {
		t.Errorf("%d calls, want none", calls)
	}
}

// TestClassifyBudgetCutKeepsTheFloor: the budget cuts the content to the
// longest prefix that fits, and keeps a block whose content can keep
// classifyMinContentRunes beside the marker; one rune of room less, and the
// block is left out.
func TestClassifyBudgetCutKeepsTheFloor(t *testing.T) {
	content := strings.Repeat("x", 1000)
	head := utf8.RuneCountInString(classifySystemPrompt) + utf8.RuneCountInString(QuestionCredentials+classifySeparator)
	markup := utf8.RuneCountInString(promptguard.Wrap(classifyMarkerID, classifyMarkerKind, classifyTitleLabel+"\n\n"))
	floor := classifyMinContentRunes + utf8.RuneCountInString(classifyTruncSuffix)
	// A title that leaves the content exactly the floor and the marker.
	title := strings.Repeat("t", promptguard.BudgetClassifyAudit-head-markup-floor)
	user, rep := classifyPrompt(QuestionCredentials, title, content, promptguard.BudgetClassifyAudit)
	if user == "" || rep.Truncated != 1 || !strings.Contains(user, strings.Repeat("x", classifyMinContentRunes)+classifyTruncSuffix) ||
		strings.Contains(user, strings.Repeat("x", classifyMinContentRunes+1)) {
		t.Errorf("room for the floor: user %d runes, report %+v; want the content cut to %d runes and the marker",
			utf8.RuneCountInString(user), rep, classifyMinContentRunes)
	}
	if user, rep := classifyPrompt(QuestionCredentials, title+"t", content, promptguard.BudgetClassifyAudit); user != "" || rep.Dropped != 1 {
		t.Errorf("one rune less: user %d runes, report %+v; want no block", utf8.RuneCountInString(user), rep)
	}
}

// TestClassifyPromptFitsTheSmallestWindow (#745): the audit prompt is held to
// the window of the rows that serve it below the pipeline's ceiling. An
// external row, which the audit never asks (LocalOnly), does not count. Base:
// the prompt was built for the ceiling alone and went out over the window.
func TestClassifyPromptFitsTheSmallestWindow(t *testing.T) {
	const window = 4096
	rec := newBudgetRecorder(t)
	row := func(id string, locality string, w int) backends.Backend {
		b := budgetBackend(rec.srv.URL, w)
		b.ID, b.Name, b.Locality, b.Roles = id, id, locality, []string{backends.RoleClassify}
		return b
	}
	audit := func(rows ...backends.Backend) (runes int, body string) {
		_, _ = ClassifyBlockBool(context.Background(), nil, questionPool(rows), QuestionCredentials, "title", strings.Repeat("prose ", 2000),
			"00000000-0000-7000-8000-000000000745", "private", 0, testAdmission(t, dispatch.ClassBackground)) // the stub's answer is no verdict
		return wirePromptRunes(t, rec.lastBody()), rec.lastBody()
	}
	if n, body := audit(row("big", backends.LocalityLocal, 393216), row("small", backends.LocalityLAN, window)); n > promptguard.RuneBudget(window) || !strings.Contains(body, "truncated") {
		t.Errorf("%d runes on the wire, the smallest window holds %d", n, promptguard.RuneBudget(window))
	}
	if n, _ := audit(row("big", backends.LocalityLocal, 393216), row("ext", backends.LocalityExternal, 1024)); n < ClassifyContentLimit {
		t.Errorf("%d runes on the wire: an external row's window cut a prompt it is never sent", n)
	}
}
