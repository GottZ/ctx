package dream

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/llm"
)

// The supersedes line of the link prompts and of the recurrence prompts up to
// 2026-12-21, and the lines that replaced them (issue #605). The files under
// testdata hold prompts rendered or measured before that day, byte for byte;
// the tests that read them turn this one line round (turnedRound).
const (
	supersedesLinkLineBefore       = `- supersedes: source contains a concrete specific fact that target explicitly corrects or replaces. VERY RARE — requires the source fact to be concretely wrong/obsolete AND target to state the authoritative replacement. Thematic update, newer timestamp, or general progress is NOT supersedes.`
	supersedesLinkLine             = `- supersedes: source explicitly corrects or replaces a concrete specific fact that target contains. VERY RARE — requires source to be the newer block and to state the authoritative replacement AND the target fact to be concretely wrong/obsolete. Thematic update, newer timestamp, or general progress is NOT supersedes.`
	supersedesRecurrenceLineBefore = `- supersedes: B explicitly replaces A. Use only when B is the newer authoritative version of the same fact AND A is wrong/obsolete (NOT just older). RARE.`
	supersedesRecurrenceLine       = `- supersedes: A explicitly replaces B. Use only when A is the newer authoritative version of the same fact AND B is wrong/obsolete (NOT just older). RARE.`
)

// turnedRound is a prompt text from before 2026-12-21 with its supersedes
// line in today's direction.
func turnedRound(t *testing.T, text string) string {
	t.Helper()
	out := strings.Replace(text, supersedesLinkLineBefore, supersedesLinkLine, 1)
	out = strings.Replace(out, supersedesRecurrenceLineBefore, supersedesRecurrenceLine, 1)
	if out == text {
		t.Fatal("the text carries no supersedes line of before 2026-12-21")
	}
	return out
}

// supersedesReplacer is the side the supersedes line of a prompt calls the
// replacement: the word before "explicitly" (source, target, A or B).
var supersedesReplacer = regexp.MustCompile(`(?m)^- supersedes: .*?(\w+) explicitly `)

// TestSupersedesPromptAsksForTheDirectionTheCodeAccepts runs the two
// classifiers over a pair whose source is the newer block and states the
// correction of the target, with a model that does what the prompt it was
// sent says: it answers supersedes when the prompt calls the source (block A)
// the replacement, and the harmless class of the prompt otherwise. The answer
// has to come out as a supersedes link, which is the only direction
// enforceSupersedesDirection and acceptSupersedes let through (issue #605: the
// prompts called the target the replacement, so this pair came out as
// topical, or as recurrent).
func TestSupersedesPromptAsksForTheDirectionTheCodeAccepts(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	source, target := srcBlock(uuidA), candBlock(uuidB)
	source.CreatedAt = target.UpdatedAt.Add(24 * time.Hour)
	source.UpdatedAt = source.CreatedAt

	// literal answers yes when the sent prompt calls the source the
	// replacement, no otherwise.
	literal := func(t *testing.T, yes, no *llm.ChatResponse) {
		t.Helper()
		mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, sys, _ string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
			m := supersedesReplacer.FindStringSubmatch(sys)
			if m == nil {
				t.Fatalf("no supersedes line in the prompt:\n%s", sys)
			}
			if m[1] == "source" || m[1] == "A" {
				return yes, nil
			}
			return no, nil
		})
	}
	text := func(s string) *llm.ChatResponse {
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: s}, EvalCount: 20}
	}
	oneSupersedes := func(t *testing.T, links []Link) {
		t.Helper()
		if len(links) != 1 || links[0].TargetID != target.ID || links[0].Relationship != "supersedes" {
			t.Errorf("links = %+v, want one supersedes link to the older block", links)
		}
	}

	link := func(typ string) *llm.ChatResponse {
		return text(fmt.Sprintf(`[{"target_id":%q,"type":%q,"confidence":0.95}]`, target.ID, typ))
	}
	verdict := func(v string) *llm.ChatResponse {
		return text(fmt.Sprintf(`{"verdict":%q,"pattern":"none","confidence":0.95}`, v))
	}
	letter := func(l string) *llm.ChatResponse { return decideResp(map[string]float64{l: 0.97}) }
	eval := func(t *testing.T, r *Router) {
		t.Helper()
		links, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), source, []BlockInfo{target})
		if err != nil {
			t.Fatal(err)
		}
		oneSupersedes(t, links)
	}
	recurrence := func(t *testing.T, r *Router) {
		t.Helper()
		oneSupersedes(t, confirmRecurrences(context.Background(), nil, r, DreamOptions(), source,
			[]recurrenceCandidate{{TargetID: target.ID, TargetTitle: target.Title, TargetText: target.Content, TitleSim: 0.9}}))
	}

	t.Run("link evaluation, generating", func(t *testing.T) {
		literal(t, link("supersedes"), link("topical"))
		eval(t, newTestRouter())
	})
	t.Run("link evaluation, decide", func(t *testing.T) {
		literal(t, letter("A"), letter("D"))
		eval(t, decideRouter(DecideModeEval))
	})
	for name := range decideEvalVariants {
		t.Run("link evaluation, decide, "+name, func(t *testing.T) {
			literal(t, letter("A"), letter("D"))
			pick := map[string]string{promptDecideEval.ID: name}
			eval(t, twoRowDreamRouter(pick, pick))
		})
	}
	t.Run("recurrence, generating", func(t *testing.T) {
		literal(t, verdict("supersedes"), verdict("recurrent"))
		recurrence(t, newTestRouter())
	})
	t.Run("recurrence, decide", func(t *testing.T) {
		literal(t, letter("B"), letter("A"))
		recurrence(t, decideRouter(DecideModeAll))
	})
}
