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
// that makes those tests unavoidable (prompt_census_test.go): every
// production function that renders foreign text into a prompt is a prompt
// builder with its budget, its pass, the function that sends it, the way the
// budget follows the window of the rows, and the tests that render its worst
// case, or named below as none with the reason. A NEW builder is red here
// until it says all of that; a builder that drops its pass, or a sender that
// stops asking for the window itself, is red too. So is a function that makes
// a model call and is not listed, whether it goes through the guard or not:
// the query translation sent its question past both until #745, and a census
// of guard users alone could not see it.
//
// The daily report's section count is the one part still read from source:
// three of its sections carry no SQL LIMIT at all, and that number is pinned
// the same way H13d pins its two exec exceptions.
//
// No DB, no build tag: runs under `go test -short`.
package promptguard_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testtree"
)

// promptPass is how a builder holds its prompt to its budget: the name the
// census looks for.
type promptPass string

const (
	// passFit: a run-time budget pass over the rendered items
	// (promptguard.Fit, #733).
	passFit promptPass = "promptguard.Fit"
	// passAssemble: Assemble as the policy over parts that carry each item
	// as it is rendered (distill, #729).
	passAssemble promptPass = "promptguard.Assemble"
	// passRefuse: the rendered prompt is measured against the chain's
	// windows and refused, never cut (recording-translate).
	passRefuse promptPass = "checkRecordingWindow"
	// passWhole: the prompt is sent whole or not at all; the rows whose
	// window does not hold it are left out of the call (llm.HoldingRows, by
	// ChainCall.Do).
	passWhole promptPass = windowOfCall
	// passMessages: the messages of a chat run, cut to the window of the row
	// that gets them (chat.fitWindow).
	passMessages promptPass = "fitWindow"
)

// bySender reports a pass that stands at the call and not in the builder.
func (p promptPass) bySender() bool { return p == passRefuse || p == passWhole }

// The ways a budget follows the window of the rows that serve the call, as the
// sender itself (or the function that makes its call) names it.
const (
	windowRows    = "llm.PromptRows"              // read before the prompt is built
	windowDream   = ".promptBudget"               // the same, through dream.Router
	windowDistill = "distillPromptBudget"         // the same, through the distiller
	windowChain   = "promptguard.ChainRuneBudget" // of the resolved chain (synthesis)
	windowOfCall  = "ChainCall.WindowFallback:"   // row by row at the call
	windowOfRow   = ".fitRow"                     // row by row in the walk (web chat)
	windowRefuse  = string(passRefuse)
)

// censusUse is a function and a name it has to use, times times (0: at least
// once).
type censusUse struct {
	fn, name string
	times    int
}

// censusUses are the functions a name of the lists above stands for and the
// walks every prompt goes through, each with what it has to use for the name
// to keep its meaning; and the functions that hand the operator's window for
// a row that declares none (pool.external_num_ctx_fallback) to the pipelines:
// one that stops doing so changes no prompt of a row with a window, and no
// test of those.
var censusUses = []censusUse{
	{fn: "internal/dream.Router.promptBudget", name: windowRows},
	{fn: "internal/events.distillPromptBudget", name: ".Budget"},
	{fn: "internal/events.distillRows", name: windowRows},
	{fn: "internal/chat.Engine.fitRow", name: ".windowBudget"},
	{fn: "internal/llm.ChainCall.Do", name: "HoldingRows"},
	{fn: "internal/dream.Router.chain", name: "llm.HoldingRows"},
	{fn: "internal/dream.Router.chatMode", name: ".chain"},
	// The guard verdict walks the rows it chose itself, for both of its forms.
	{fn: "internal/dream.Router.verdictCallOf", name: "llm.HoldingRows"},
	{fn: "internal/dream.Router.verdictCallOf", name: "verdictWholeRows"},
	{fn: "internal/dream.askVerdict", name: ".verdictCallOf"},

	{fn: "internal/events.Scheduler.newRouter", name: fallbackKey},
	{fn: "internal/events.Scheduler.labelTopicsOnce", name: fallbackKey},
	{fn: "internal/events.Scheduler.distillTickLocked", name: fallbackKey},
	{fn: "internal/events.Scheduler.auditTenantScope", name: fallbackKey},
	{fn: "internal/handler.ChatHandler.HandleStream", name: fallbackKey},
	{fn: "internal/handler.SynthesizeHandler.windowFallback", name: fallbackKey},
	{fn: "internal/handler.SynthesizeHandler.dailyRouter", name: ".windowFallback"},
	// The translation and the temporal parse; what judges a question's time;
	// the rerank judge.
	{fn: "internal/handler.QueryHandler.HandleQuery", name: fallbackKey, times: 2},
	{fn: "internal/handler.QueryHandler.temporalJudge", name: fallbackKey},
	{fn: "internal/handler.QueryHandler.rankReading", name: fallbackKey},
}

// fallbackKey is the field of the configuration.
const fallbackKey = ".ExternalNumCtxFallback"

// promptBuilder is one function that renders foreign text into a prompt.
type promptBuilder struct {
	pipeline string
	builder  string     // the function that renders the prompt
	sender   string     // the function that asks for the budget
	call     string     // the function that makes the model call, where that is not the sender
	budget   string     // the constant that is its ceiling ("" for none)
	pass     promptPass // how it holds the budget
	window   string     // how the budget follows the window
	// tests render its worst case through the builder ("<dir>:<TestName>",
	// dir below internal/); tested is the function they have to reach where
	// that is not the builder.
	tests  []string
	tested string
}

// promptBuilders is the closed list of prompt builders.
var promptBuilders = []promptBuilder{
	{pipeline: "query-synthesize", builder: "internal/llm.fitSourcesToBudget", sender: "internal/llm.Synthesize",
		budget: "BudgetSynthesis", pass: passFit, window: windowChain,
		tests: []string{"llm:TestSynthesisBudgetChargesTheRenderedPrompt", "llm:TestSynthesisBudgetSizesProse"}},
	{pipeline: "query-translate", builder: "internal/llm.translatePrompt", sender: "internal/llm.TranslateQuery",
		pass: passWhole, window: windowOfCall,
		tests: []string{"llm:TestQuestionPromptsLeaveARowOutThatCannotHoldThem", "llm:TestTranslateMeasuresTheVariantOfTheRow"}},
	{pipeline: "query-temporal", builder: "internal/llm.temporalPrompt", sender: "internal/llm.NormalizeTemporal",
		pass: passWhole, window: windowOfCall,
		tests: []string{"llm:TestQuestionPromptsLeaveARowOutThatCannotHoldThem"}},
	{pipeline: "query-temporal-purpose", builder: "internal/llm.purposePrompt", sender: "internal/llm.TemporalJudge.judgePurpose",
		call: "internal/llm.TemporalJudge.ask", pass: passWhole, window: windowOfCall,
		tests: []string{"llm:TestPurposePrompt"}},
	{pipeline: "query-temporal-topic", builder: "internal/llm.topicPrompt", sender: "internal/llm.TemporalJudge.judgeTopic",
		call: "internal/llm.TemporalJudge.ask", pass: passWhole, window: windowOfCall,
		tests: []string{"llm:TestTopicPrompt"}},
	{pipeline: "sensitivity-audit", builder: "internal/llm.classifyPrompt", sender: "internal/llm.ClassifyBlockBool",
		budget: "BudgetClassifyAudit", pass: passFit, window: windowOfCall,
		tests: []string{"llm:TestClassifyPromptStaysInItsBudget", "llm:TestClassifyBudgetKeepsTheCapForProse", "llm:TestClassifyAsksOnlyARowThatHoldsTheBlock"}},
	{pipeline: "recording-translate", builder: "internal/llm.recordingTranslatePrompt", sender: "internal/llm.TranslateRecordingBlock",
		pass: passRefuse, window: windowRefuse,
		tests: []string{"llm:TestRecordingWindow"}, tested: "internal/llm.checkRecordingWindow"},
	{pipeline: "query-rerank-judge", builder: "internal/rrf.rerankJudgePrompt", sender: "internal/rrf.Rerank",
		budget: "BudgetRerankJudge", pass: passFit, window: windowRows,
		tests: []string{"rrf:TestRerankJudgePromptStaysInItsBudget", "rrf:TestRerankJudgeBudgetSizesProse", "rrf:TestRerankJudgePromptFitsTheLargestWindow"}},
	{pipeline: "dream-eval", builder: "internal/dream.evalPrompt", sender: "internal/dream.evaluateRelationships",
		call: "internal/dream.evalAttempt", budget: "BudgetDreamEval", pass: passFit, window: windowDream,
		tests: []string{"dream:TestDreamEvalPromptStaysInItsBudget", "dream:TestDreamPromptsFitTheLargestWindowOfTheirChain"}},
	{pipeline: "dream-eval (decide)", builder: "internal/dream.buildDecideEvalPrompt", sender: "internal/dream.decideOnePair",
		budget: "BudgetDreamEval", pass: passFit, window: windowDream,
		tests: []string{"dream:TestDreamRolePromptsStayUnderTheRoleCeiling", "dream:TestDreamPromptsFitTheLargestWindowOfTheirChain"}},
	{pipeline: "dream-recurrence", builder: "internal/dream.buildRecurrencePromptWith", sender: "internal/dream.confirmRecurrence",
		budget: "BudgetDreamEval", pass: passFit, window: windowDream,
		tests: []string{"dream:TestDreamRolePromptsStayUnderTheRoleCeiling", "dream:TestDreamPromptsFitTheLargestWindowOfTheirChain"}},
	{pipeline: "dream-recurrence (decide)", builder: "internal/dream.buildDecideRecurrencePrompt", sender: "internal/dream.confirmRecurrenceDecide",
		budget: "BudgetDreamEval", pass: passFit, window: windowDream,
		tests: []string{"dream:TestDreamRolePromptsStayUnderTheRoleCeiling", "dream:TestDreamPromptsFitTheLargestWindowOfTheirChain"}},
	{pipeline: "dream-keywords", builder: "internal/dream.keywordPrompt", sender: "internal/dream.GenerateKeywords",
		budget: "BudgetDreamEval", pass: passFit, window: windowDream,
		tests: []string{"dream:TestDreamRolePromptsStayUnderTheRoleCeiling", "dream:TestDreamPromptsFitTheLargestWindowOfTheirChain"}},
	{pipeline: "dream-temporal", builder: "internal/dream.temporalReviewPrompt", sender: "internal/dream.ValidateTemporal",
		call: "internal/dream.Router.temporalReview", budget: "BudgetDreamEval", pass: passFit, window: windowDream,
		tests: []string{"dream:TestTemporalReviewPromptStaysInItsBudget", "dream:TestTemporalReviewAsksOnlyOnAWindowThatHoldsTheBlock"}},
	{pipeline: "guard-verdict", builder: "internal/dream.guardVerdictPrompt", sender: "internal/dream.Router.verdictCallOf",
		call: "internal/dream.askVerdict", budget: "BudgetGuardVerdict", pass: passFit, window: windowDream,
		tests: []string{"dream:TestGuardVerdictPromptStaysInItsBudget", "dream:TestGuardVerdictBudgetSizesProse", "dream:TestDreamPromptsFitTheLargestWindowOfTheirChain"}},
	{pipeline: "dream-daily-synthesis", builder: "internal/dream.buildDailyPrompt", sender: "internal/dream.generateDailyReportWindow",
		budget: "BudgetDailyReport", pass: passFit, window: windowDream,
		tests: []string{"dream:TestDailyReportPromptStaysInItsBudget", "dream:TestDailyReportIsHeldToItsBudget"}},
	{pipeline: "cluster-label", builder: "internal/topiclabel.labelPrompt", sender: "internal/topiclabel.labelOne",
		call: "internal/topiclabel.ChainCall", budget: "BudgetClusterLabel", pass: passFit, window: windowRows,
		tests: []string{"topiclabel:TestClusterLabelPromptStaysInItsBudget", "topiclabel:TestClusterLabelPromptFitsTheLargestWindow"}},
	{pipeline: "distill-insights", builder: "internal/events.distillBuildPromptWith", sender: "internal/events.Scheduler.distillExtract",
		call: "internal/events.Scheduler.distillCall", budget: "BudgetDistill", pass: passAssemble, window: windowDistill,
		tests: []string{"events:TestDistillBudgetChargesTheNeutralizedText", "events:TestDistillRunSizesItsCallsToTheWindow"}},
	// The tool results of the web chat: the executor renders each, the walk
	// cuts the messages of a run to the window of the row that gets them. No
	// constant ceiling: webchat.tool_result_max_chars and
	// webchat.history_budget_chars are settings.
	{pipeline: "web-chat", builder: "internal/chat.Engine.RunTurn", sender: "internal/chat.Engine.RunTurn",
		call: "internal/chat.Engine.runStream", pass: passMessages, window: windowOfRow,
		tests: []string{"chat:TestFitWindowKeepsWhatATurnNeeds", "chat:TestStreamFitsTheMessagesToEachRow"}, tested: "internal/chat.fitWindow"},
}

// notPromptBuilders is the closed list of functions that use the guard
// without building a prompt a pipeline sends, with the reason.
var notPromptBuilders = map[string]string{
	// The goldbench renders gold items an operator chose against a model it
	// measures, through the Bench shims at the pipelines' ceilings; no
	// pipeline of ctx sends them.
	"internal/goldbench.Run": "bench harness, no pipeline",
	// The synthesis renders through functions its budget pass measures with
	// (fitSourcesToBudget, the listed builder): buildPromptWith sends what the
	// pass kept, the others only measure.
	"internal/llm.buildPromptWith":      "renders what the listed pass kept, through the same functions",
	"internal/llm.synthesisCeiling":     "measures, not a prompt",
	"internal/llm.synthesisFixedRunes":  "measures, not a prompt",
	"internal/llm.shortestSourceRunes":  "measures, not a prompt",
	"internal/llm.fitSourceCutToBudget": "measures, not a prompt",
	// Checks: a claim, a quote or a label Neutralize would change is refused,
	// the text is not rendered from here.
	"internal/derived.CiteGate":        "check, not a prompt",
	"internal/topiclabel.parseLabel":   "check, not a prompt",
	"internal/events.distillBreaksOut": "check, not a prompt",
	// Renders a derived block's stored content (safeLine), not a prompt.
	"internal/derived.RenderBlock": "block content, not a prompt",
}

// wireFuncs are the functions that send a prompt to a model.
var wireFuncs = []string{
	"internal/llm.chatWithFormat", "internal/llm.Chat", "internal/llm.ChatJSON", "internal/llm.ChatStream", "internal/llm.ChatStreamBackend",
	"internal/llm.ChatChain", "internal/llm.ChatChainVia", "internal/llm.ChainCall.Do", "internal/llm.ChatRaw", "internal/llm.ChatRawStream",
	"internal/dream.Router.chat", "internal/dream.Router.chatPlain", "internal/dream.Router.chatSealed", "internal/dream.Router.chatMode",
}

// notPromptCallers is the closed list of functions that call a wire function
// and are no caller of a listed prompt, with the reason.
var notPromptCallers = map[string]string{
	"internal/llm.Chat":                "wire",
	"internal/llm.ChatJSON":            "wire",
	"internal/llm.ChatStreamBackend":   "wire",
	"internal/llm.ChatChain":           "wire",
	"internal/llm.ChainCall.Do":        "wire",
	"internal/llm.ChainCall.chatFunc":  "wire",
	"internal/dream.dreamChat":         "wire",
	"internal/dream.Router.chat":       "wire",
	"internal/dream.Router.chatPlain":  "wire",
	"internal/dream.Router.chatSealed": "wire",
	"internal/dream.Router.chatMode":   "wire",
	// A probe's prompt is a constant of ctx, a few words long.
	"internal/handler.chatProbe": "backend test",
	"internal/handler.loadChat":  "backend load test",
	// The gateway relays the consumer's own body; its walk checks the window
	// (llm.WalkRules.OverWindow).
	"internal/oai.chatCall.attempt":       "consumer's request",
	"internal/oai.chatCall.streamAttempt": "consumer's request",
}

// TestPromptBudgetsCoverPipelineConstants is the census over the module: see
// censusPrompts for what it holds and the lists above for what it knows.
//
// Falsifying mutations, each red here or in TestPromptCensusCatches: a second
// builder in a file that has one, with promptguard.GuardText in it or through
// a local helper; a builder whose pass is a comment; a sender without the
// window; a model call past the guard; a listed test that calls something else.
func TestPromptBudgetsCoverPipelineConstants(t *testing.T) {
	m, err := parseModule(moduleSources(t))
	if err != nil {
		t.Fatal(err)
	}
	if bad := censusPrompts(m, censusLists{builders: promptBuilders, none: notPromptBuilders,
		wire: wireFuncs, notCallers: notPromptCallers, uses: censusUses}); len(bad) > 0 {
		t.Errorf("prompt budget census:\n\t%s", strings.Join(bad, "\n\t"))
	}
	if len(m.prod) < 1000 {
		t.Errorf("only %d functions parsed — the scan lost its anchor", len(m.prod))
	}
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
	err = testtree.WalkDir(root, func(path string, info fs.DirEntry, werr error) error {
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
// of types). Its lines are held by the report's budget pass, which leaves the
// rarest classes out (#745, dream:TestDailyReportLeavesTheRarestClassesOut).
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
