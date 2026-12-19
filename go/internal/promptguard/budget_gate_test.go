// Wave H12 constants gate (design/04 §4.7, §7-H12 e/f), rebuilt for #733:
// the per-pipeline budgets are only meaningful for as long as they hold the
// prompt AS IT IS SENT. The gate used to multiply each item cap by its count
// against the budget, in raw runes, while the prompts carry the items through
// Neutralize, EscapeXML and their markup (six runes for a quote, a CGJ per
// ChatML opener, titles and categories the product did not count): at their
// caps the judge prompt rendered 38 567 runes of quotes against 16 000, the
// dream-eval prompt 17 628 of plain prose against 16 000.
//
// No product of raw caps can hold that, so the worst cases are RENDERED now,
// by the builders themselves, in the tests of their packages (this package
// may not import every pipeline it would have to render; the F1 layering
// rule keeps internal/config out entirely). What stays here is the census
// that makes those tests unavoidable: every production file that renders
// foreign text into a prompt (a call of Wrap, GuardText, GuardLine or
// Neutralize) is either a prompt builder with its pass and the tests that
// render its worst case, or named below as no prompt builder with the reason.
// A NEW builder is red here until it says which budget holds it, how, and
// which test renders its worst case; a builder that drops its pass is red
// too.
//
// The daily report's section count is the one part still read from source:
// three of its sections carry no SQL LIMIT at all, and that number is pinned
// the same way H13d pins its two exec exceptions.
//
// No DB, no build tag: runs under `go test -short`.
package promptguard_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/promptguard"
)

// promptPass is how a builder holds its prompt to its budget.
type promptPass string

const (
	// passFit: a run-time budget pass over the rendered items
	// (promptguard.Fit, #733).
	passFit promptPass = "promptguard.Fit("
	// passAssemble: Assemble as the policy over parts that carry each item
	// as it is rendered (distill, #729).
	passAssemble promptPass = "promptguard.Assemble("
	// passRefuse: the rendered prompt is measured against the chain's
	// windows and refused, never cut (recording-translate).
	passRefuse promptPass = "checkRecordingWindow("
	// passCaps: no pass; its rendered worst case at its input caps stays
	// under the ceiling of its role, which the role's largest pipeline holds
	// at run time (the named tests render that worst case).
	passCaps promptPass = ""
)

// promptBuilder is one production file that renders foreign text into a
// prompt.
type promptBuilder struct {
	pipeline string
	budget   string     // the budget constant that holds it
	pass     promptPass // how
	// tests render its worst case through the builder ("<dir>:<TestName>",
	// dir below internal/).
	tests []string
}

// promptBuilders is the closed list of prompt builders, by file below the
// module root.
var promptBuilders = map[string]promptBuilder{
	"internal/llm/synthesize.go": {"query-synthesize", "BudgetSynthesis", passFit,
		[]string{"llm:TestSynthesisBudgetChargesTheRenderedPrompt", "llm:TestSynthesisBudgetSizesProse"}},
	"internal/llm/classify.go": {"sensitivity-audit", "BudgetClassifyAudit", passFit,
		[]string{"llm:TestClassifyPromptStaysInItsBudget", "llm:TestClassifyBudgetKeepsTheCapForProse"}},
	"internal/rrf/rerank.go": {"query-rerank-judge", "BudgetRerankJudge", passFit,
		[]string{"rrf:TestRerankJudgePromptStaysInItsBudget", "rrf:TestRerankJudgeBudgetSizesProse"}},
	"internal/dream/evaluate.go": {"dream-eval", "BudgetDreamEval", passFit,
		[]string{"dream:TestDreamEvalPromptStaysInItsBudget"}},
	"internal/dream/decide_eval.go": {"dream-eval", "BudgetDreamEval", passCaps,
		[]string{"dream:TestDreamRolePromptsStayUnderTheRoleCeiling"}},
	"internal/dream/recurrence.go": {"dream-recurrence", "BudgetDreamEval", passCaps,
		[]string{"dream:TestDreamRolePromptsStayUnderTheRoleCeiling"}},
	"internal/dream/decide_recurrence.go": {"dream-recurrence", "BudgetDreamEval", passCaps,
		[]string{"dream:TestDreamRolePromptsStayUnderTheRoleCeiling"}},
	"internal/dream/keywords.go": {"dream-keywords", "BudgetDreamEval", passCaps,
		[]string{"dream:TestDreamRolePromptsStayUnderTheRoleCeiling"}},
	"internal/dream/validate_temporal.go": {"dream-temporal", "BudgetDreamEval", passFit,
		[]string{"dream:TestTemporalReviewPromptStaysInItsBudget"}},
	"internal/dream/guard_verdict.go": {"guard-verdict", "BudgetGuardVerdict", passFit,
		[]string{"dream:TestGuardVerdictPromptStaysInItsBudget", "dream:TestGuardVerdictBudgetSizesProse"}},
	"internal/dream/synthesize_report.go": {"dream-daily-synthesis", "BudgetDailyReport", passCaps,
		[]string{"dream:TestDailyReportPromptStaysInItsBudget"}},
	"internal/topiclabel/prompt.go": {"cluster-label", "BudgetClusterLabel", passFit,
		[]string{"topiclabel:TestClusterLabelPromptStaysInItsBudget"}},
	"internal/events/distill_extract.go": {"distill-insights", "BudgetDistill", passAssemble,
		[]string{"events:TestDistillBudgetChargesTheNeutralizedText"}},
	"internal/llm/recording_translate.go": {"recording-translate", "", passRefuse,
		[]string{"llm:TestRecordingWindow"}},
}

// notPromptBuilders is the closed list of files that call the guard without
// building a prompt it would have to budget, with the reason.
var notPromptBuilders = map[string]string{
	// A check: a claim or quote that Neutralize would change is refused, the
	// text is not rendered from here.
	"internal/derived/citegate.go": "check, not a prompt",
	// A label the model wrote is refused when Neutralize would change it.
	"internal/topiclabel/guard.go": "check, not a prompt",
	// Renders a derived block's stored content (safeLine), not a prompt.
	"internal/derived/render.go": "block content, not a prompt",
	// web-chat tool results: Neutralize inside the JSON of a tool message.
	// The turn's history budget (chat/engine.go buildHistory) counts the
	// tool message as it goes on the wire, after the guard and the JSON.
	"internal/chat/tools.go": "tool results; the history budget counts the wire form",
	// The goldbench renders gold items an operator chose against a model it
	// measures; no pipeline of ctx, no budget.
	"internal/goldbench/axis_keywords.go": "bench harness, no pipeline",
}

// promptBuilderCall is a call that renders foreign text into a prompt.
var promptBuilderCall = regexp.MustCompile(`\bpromptguard\.(Wrap|GuardText|GuardLine|Neutralize)\(`)

// TestPromptBudgetsCoverPipelineConstants is the census: every file that
// renders foreign text into a prompt is a listed prompt builder whose pass is
// still there and whose worst-case tests exist, or listed as none.
//
// Falsifying mutations: a new file calling promptguard.GuardText; the
// promptguard.Fit call removed from rrf/rerank.go; a listed test renamed.
// Each turns this test red; the worst cases themselves turn the named tests
// red.
func TestPromptBudgetsCoverPipelineConstants(t *testing.T) {
	root := moduleRoot(t)
	found := map[string]bool{}
	err := filepath.Walk(filepath.Join(root, "internal"), func(path string, info os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if promptBuilderCall.MatchString(stripLineComments(string(src))) {
			rel, _ := filepath.Rel(root, path)
			found[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	var bad []string
	for file := range found {
		_, builder := promptBuilders[file]
		_, none := notPromptBuilders[file]
		if !builder && !none {
			bad = append(bad, file+": renders foreign text into a prompt and is in no list — name the budget that holds it, "+
				"its pass and the test that renders its worst case (promptBuilders), or why it builds no prompt")
		}
	}
	for file, b := range promptBuilders {
		if !found[file] {
			bad = append(bad, file+": listed as a prompt builder but renders no foreign text any more — a stale line")
			continue
		}
		src, _ := os.ReadFile(filepath.Join(root, file))
		if b.pass != passCaps && !strings.Contains(stripLineComments(string(src)), string(b.pass)) {
			bad = append(bad, file+": its budget pass "+string(b.pass)+"…) is gone")
		}
		for _, test := range b.tests {
			if !testExists(t, root, test) {
				bad = append(bad, file+": the worst-case test "+test+" does not exist")
			}
		}
	}
	for file := range notPromptBuilders {
		if !found[file] {
			bad = append(bad, file+": listed as no prompt builder but calls the guard no more — a stale line")
		}
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		t.Errorf("prompt budget census:\n\t%s", strings.Join(bad, "\n\t"))
	}
	if len(found) < 15 {
		t.Errorf("only %d files call the guard — the scan lost its anchor", len(found))
	}
}

// testExists reports whether "<dir>:<Name>" names a test function in a
// _test.go file of internal/<dir>.
func testExists(t *testing.T, root, test string) bool {
	t.Helper()
	dir, name, ok := strings.Cut(test, ":")
	if !ok {
		t.Fatalf("malformed test reference %q", test)
	}
	files, err := filepath.Glob(filepath.Join(root, "internal", dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	decl := "func " + name + "(t *testing.T)"
	for _, f := range files {
		if src, rerr := os.ReadFile(f); rerr == nil && strings.Contains(string(src), decl) {
			return true
		}
	}
	return false
}

// stripLineComments drops whole-line comments, so a doc comment that merely
// names a guard function is no call (the H11 call-site test does the same).
func stripLineComments(src string) string {
	lines := strings.Split(src, "\n")
	out := lines[:0]
	for _, l := range lines {
		if !strings.HasPrefix(strings.TrimSpace(l), "//") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// moduleRoot is the module root, verified by its go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve module root: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(root, "go.mod")); serr != nil {
		t.Fatalf("scan root %s is not the module root (no go.mod): %v", root, serr)
	}
	return root
}

// TestRuleReserveCoversRule keeps the rule charge honest: RuleReserve is what
// a static check that does not render the prompt pays for the security
// sentence, so it must actually cover it. Red if Rule's wording ever grows
// past the reserve.
func TestRuleReserveCoversRule(t *testing.T) {
	got := utf8.RuneCountInString(promptguard.CanonicalRule())
	if got > promptguard.RuleReserve {
		t.Errorf("Rule() is %d runes, RuleReserve is %d — the gate under-charges every pipeline",
			got, promptguard.RuleReserve)
	}
}

// TestBudgetWiringCarriesItsTelemetry is the wiring half of probe (g): a
// production file that resolves a chain budget must also stamp the outcome onto
// its llmlog entry. Budget and telemetry travel together — a cap that fires
// invisibly is a cap nobody can hold to account, and the llm_log row is the only
// place a fired cap is ever observable in production.
//
// Source-level on purpose, in the H11 call-site idiom: llmlog.Record is
// fire-and-forget onto a *pgxpool.Pool, so a unit test can call the stamping
// helper directly (TestApplyBudgetTelemetry does) but cannot observe whether
// Synthesize still CALLS it. Measured: deleting that one call left every other
// probe green — this is the case that catches it.
var (
	telemetryCall = regexp.MustCompile(`\bapplyBudgetTelemetry\(`)
	telemetryDecl = regexp.MustCompile(`func applyBudgetTelemetry\(`)
)

func TestBudgetWiringCarriesItsTelemetry(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve module root: %v", err)
	}
	var checked int
	err = filepath.Walk(root, func(path string, info os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		if info.IsDir() {
			switch base := info.Name(); {
			case base == "vendor", base == ".git", base == "node_modules", strings.HasPrefix(base, ".gocache"):
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		text := string(src)
		if !strings.Contains(text, "promptguard.ChainRuneBudget(") {
			return nil
		}
		checked++
		// Declaration vs CALL, the H11 distinction: a file that only DEFINES the
		// stamping helper has not stamped anything. Measured — the first version
		// of this gate counted the `func` line and stayed green on the mutation
		// it exists to catch.
		if telemetryCall.FindAllString(text, -1) == nil ||
			len(telemetryCall.FindAllString(text, -1)) <= len(telemetryDecl.FindAllString(text, -1)) {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s resolves a chain budget but never CALLS applyBudgetTelemetry — "+
				"metadata.promptguard_dropped stays unset and a cap that fires is invisible",
				filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if checked == 0 {
		t.Errorf("no production file resolves a chain budget — the H12 wiring is gone, not merely unstamped")
	}
}

// dailyFetchFunc matches a daily-report section fetcher that scans rows into a
// SLICE. The slice return is the discriminator that matters: an unbounded row
// count is what turns a section into an unbounded prompt. fetchDailyGuardReview
// returns *dailyGuardStat — one aggregate row, at most four printed lines — and
// is correctly NOT in scope.
var dailyFetchFunc = regexp.MustCompile(`(?m)^func (fetchDaily\w+)\([^)]*\) \(\[\]\w+, error\) \{`)

// dailySQLLimit matches an SQL LIMIT with a literal bound inside such a body.
var dailySQLLimit = regexp.MustCompile(`LIMIT (\d+)`)

// wantUnlimitedDailySections pins how many daily-report sections run WITHOUT an
// SQL LIMIT. Today: fetchDailyDecisions, fetchDailyDreamLinks and
// fetchDailyStructuralLinks — all three are GROUP BY aggregations whose row
// count is bounded by a vocabulary (decision labels, relationship classes,
// link_class x origin pairs), not by a clause. For the first two that is a
// real but SMALL bound, and it is the reason they are tolerated rather than
// fixed. The third is small for the shipped block types only: a tenant's own
// types add link classes of their own (up to 64 a type, no cap on the number
// of types), so with them the section has no bound (review of #743;
// dream:TestDailyReportPromptStaysInItsBudget renders the shipped ones).
//
// A FOURTH unlimited section is the drift this number exists to catch: the next
// aggregation added here may well not be vocabulary-bounded, and nothing else
// in the tree would notice.
const wantUnlimitedDailySections = 3

// TestDailyReportUnlimitedSectionCount is probe (f).
//
// Falsifying mutation, and the one the probe was measured against: add a fourth
// `func fetchDailyX(ctx …) ([]dailyXStat, error)` to synthesize_report.go whose
// query carries no LIMIT. The count moves to 4 and this test goes red.
func TestDailyReportUnlimitedSectionCount(t *testing.T) {
	src := readDailyReportSource(t)

	var unlimited, limited []string
	limits := map[string]int{}
	for _, m := range dailyFetchFunc.FindAllStringSubmatchIndex(src, -1) {
		name := src[m[2]:m[3]]
		body := funcBody(src, m[1])
		if lm := dailySQLLimit.FindStringSubmatch(body); lm != nil {
			limited = append(limited, name)
			limits[name] = atoi(lm[1])
			continue
		}
		unlimited = append(unlimited, name)
	}

	if len(unlimited) != wantUnlimitedDailySections {
		t.Errorf("daily report has %d section fetchers without an SQL LIMIT, want %d: %v\n"+
			"A NEW unlimited section needs either a LIMIT or a written reason why its row count is "+
			"bounded by a vocabulary — then raise wantUnlimitedDailySections with that reason.",
			len(unlimited), wantUnlimitedDailySections, unlimited)
	}
	if len(limited) == 0 {
		t.Fatalf("no LIMIT-bounded section found — the scan did not reach the fetchers")
	}
	// The bounded half is rendered, not multiplied (#733): the prompt carries
	// each title and category through clampField, a CGJ per ChatML opener,
	// beside a system prompt the product never counted. The daily report's
	// entry in promptBuilders names the test that renders it at these limits.
	for name, n := range limits {
		t.Logf("bounded section %s: LIMIT %d", name, n)
	}
}

// readDailyReportSource loads internal/dream/synthesize_report.go from the
// module root. Same cut as the H11 call-site test — and it verifies the root
// really is the module root, so a narrowed path fails loudly instead of
// silently scanning nothing.
func readDailyReportSource(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve module root: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(root, "go.mod")); serr != nil {
		t.Fatalf("scan root %s is not the module root (no go.mod): %v", root, serr)
	}
	src, err := os.ReadFile(filepath.Join(root, "internal", "dream", "synthesize_report.go"))
	if err != nil {
		t.Fatalf("read synthesize_report.go: %v", err)
	}
	return string(src)
}

// funcBody returns the source from a function's opening brace to the next
// closing brace at column 0. Sufficient here because gofmt guarantees the
// shape and every fetcher is a top-level function.
func funcBody(src string, from int) string {
	if end := strings.Index(src[from:], "\n}"); end >= 0 {
		return src[from : from+end]
	}
	return src[from:]
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}
