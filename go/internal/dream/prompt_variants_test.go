package dream

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
)

var userNonce = regexp.MustCompile(`id=([0-9a-f]{16})`)

// measured reads a measured prompt file (testdata copy, byte for byte).
func measured(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/prompt-variants/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestDecideVariantIsTheMeasuredText: the system prompt a row picking
// none-by-default gets is the measured head plus the same nonce rule the
// body gets — the measurement swapped exactly the head, so its numbers hold
// for this code, but for the supersedes line, turned round after the
// measurement (turnedRound). The user prompt is one for both.
func TestDecideVariantIsTheMeasuredText(t *testing.T) {
	system, user, variants, _ := buildDecideEvalPrompt(srcBlock(uuidA), candBlock(uuidB), promptguard.NewNonce(), promptguard.BudgetDreamEval)
	m := userNonce.FindStringSubmatch(user)
	if m == nil {
		t.Fatal("no nonce in the user prompt")
	}
	rule := "\n\n" + promptguard.Rule(m[1])
	head := turnedRound(t, measured(t, "links_P1.txt"))
	if system != decideEvalSystemPrompt+rule {
		t.Errorf("the body's system prompt moved")
	}
	if got, want := variants.Systems["none-by-default"], head+rule; got != want {
		t.Errorf("none-by-default is not the measured text:\n got %q\nwant %q", got, want)
	}
	if len(variants.Users) != 0 {
		t.Errorf("a decide variant carries its own user prompt: %v", variants.Users)
	}
	for _, v := range prompts.Variants(promptDecideEval.ID) {
		if _, ok := variants.Systems[v.Variant]; !ok {
			t.Errorf("registered variant %q has no rendering — a row picking it would get the body", v.Variant)
		}
	}
	// The bench builds the same text (BenchBuildDecideEvalPromptVariant).
	bs, _, ok := BenchBuildDecideEvalPromptVariant(srcBlock(uuidA), candBlock(uuidB), "none-by-default", promptguard.NewNonce())
	if !ok || !strings.HasPrefix(bs, head+"\n\n") {
		t.Errorf("the bench does not build the variant production sends: ok=%v", ok)
	}
	if _, _, ok := BenchBuildDecideEvalPromptVariant(srcBlock(uuidA), candBlock(uuidB), "no-such-variant", promptguard.NewNonce()); ok {
		t.Error("the bench accepted a variant the body does not have")
	}
}

// twoRowDreamRouter is a router whose dream chain is first (picks firstPicks)
// then second (picks secondPicks); hosts h1 and h2.
func twoRowDreamRouter(firstPicks, secondPicks map[string]string) *Router {
	row := func(id, host string, prio int, picks map[string]string) backends.Backend {
		return backends.Backend{
			ID: id, Name: id, Host: host, APIKey: "k",
			Trust: backends.TrustFull, Locality: "lan",
			Roles:    []string{backends.RoleDream, backends.RoleDigest},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m", Prompts: picks}},
			Priority: prio, Enabled: true,
		}
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{row("first", "h1", 100, firstPicks), row("second", "h2", 50, secondPicks)})
	return &Router{Pool: p, Admit: testAdmit(), DecideMode: DecideModeEval}
}

// TestDecideFollowsTheRow: the decide call is resolved per row like every
// chained call — a row picking none-by-default is sent the variant, a
// fallback to a row without a pick the body, with ONE user prompt and the
// same letter contract; the decision of whichever row answered is read the
// same way.
func TestDecideFollowsTheRow(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	pick := map[string]string{promptDecideEval.ID: "none-by-default"}
	for _, tc := range []struct {
		name                  string
		firstPicks, secondPks map[string]string
		wantH1, wantH2        string
	}{
		{"variant row fails over to the body", pick, nil, "none-by-default", ""},
		{"body row fails over to the variant", nil, pick, "", "none-by-default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string][2]string{}
			mockChatJSON(t, func(_ context.Context, host, _, _ string, _ *bool, sys, usr string, opts llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
				got[host] = [2]string{sys, usr}
				if opts.NumPredict != 1 || opts.TopLogprobs != 20 {
					t.Errorf("%s: not a decide call: %+v", host, opts)
				}
				if host == "h1" {
					return nil, &httpx.StatusError{Code: 503}
				}
				return decideResp(map[string]float64{"D": 0.9, "E": 0.1}), nil
			})
			links, err := EvaluateRelationships(context.Background(), nil, twoRowDreamRouter(tc.firstPicks, tc.secondPks), DreamOptions(),
				srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
			if err != nil || len(links) != 1 || links[0].Relationship != "topical" {
				t.Fatalf("links %+v err %v", links, err)
			}
			h1, h2 := got["h1"], got["h2"]
			if h1[1] != h2[1] || h1[1] == "" {
				t.Fatal("the two rows did not get one user prompt")
			}
			rule := "\n\n" + promptguard.Rule(userNonce.FindStringSubmatch(h1[1])[1])
			want := map[string]string{"": decideEvalSystemPrompt + rule, "none-by-default": turnedRound(t, measured(t, "links_P1.txt")) + rule}
			if h1[0] != want[tc.wantH1] {
				t.Errorf("h1 got the wrong text (want variant %q)", tc.wantH1)
			}
			if h2[0] != want[tc.wantH2] {
				t.Errorf("h2 got the wrong text (want variant %q)", tc.wantH2)
			}
		})
	}
}

// TestDailyReportVariantIsTheMeasuredText: plain-prose is the measured T1
// text, the German body's only variant; the English body has none.
func TestDailyReportVariantIsTheMeasuredText(t *testing.T) {
	v := dailySynthesisVariants(promptDailySynthesis)
	if v == nil || v.ID != promptDailySynthesis.ID {
		t.Fatalf("variants of the German body: %+v", v)
	}
	if got, want := v.Systems["plain-prose"], measured(t, "tagesbericht-t1-fliesstext.txt"); got != want {
		t.Errorf("plain-prose is not the measured text:\n got %q\nwant %q", got, want)
	}
	for _, r := range prompts.Variants(promptDailySynthesis.ID) {
		if _, ok := v.Systems[r.Variant]; !ok {
			t.Errorf("registered variant %q has no rendering", r.Variant)
		}
	}
	if v := dailySynthesisVariants(promptDailySynthesisIntl); v != nil {
		t.Errorf("the English body carries variants: %+v", v)
	}
	// The body itself is byte-frozen (it is the legacy surface).
	if body, _ := dailySynthesisPromptFor(""); body != dailySynthesisSystemPrompt {
		t.Error("the German body moved")
	}
}
