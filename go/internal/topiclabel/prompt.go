package topiclabel

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/redact"
	"github.com/GottZ/ctx/internal/util"
)

// languageName maps a primary subtag to the English name the instruction uses.
// Unknown subtags pass through — naming the tag is still a better instruction
// than silently switching the model to English.
//
// The subtag reduction itself is util.PrimaryLanguageSubtag: the KEY is shared
// with the daily report by decision E3-01 — one language knob per corpus, and
// a per-tenant language (parked backlog) inherits automatically.
//
// DELIBERATELY NOT MERGED with dream.langName (design D-04, Naht 9). The two
// tables differ in exactly one branch and the difference is the contract:
// ""/"de" maps to "German" here and is UNREACHABLE there (the report takes a
// frozen German prompt for those tags and never consults its table). Merging
// them would make this surface fall through to a passthrough for the default
// corpus language. The prompt SURFACE is not shared for a second reason
// either: this package must not import internal/dream — the label pipeline is
// deliberately independent of the dream router.
func languageName(primary string) string {
	switch primary {
	case "", "de":
		return "German"
	case "en":
		return "English"
	case "tr":
		return "Turkish"
	case "fr":
		return "French"
	case "es":
		return "Spanish"
	case "pt":
		return "Portuguese"
	case "ru":
		return "Russian"
	case "zh":
		return "Chinese"
	case "ja":
		return "Japanese"
	default:
		return primary
	}
}

// systemPromptFor builds the instruction plus the guard rule for one nonce.
//
// The empty language means German — the same "" = German convention
// dream.language already carries, so an untouched deployment keeps writing in
// the language its corpus is in.
func systemPromptFor(lang, nonce string) string {
	return "You name clusters of a knowledge base. Given the titles of the most central blocks of one cluster " +
		"plus its most frequent tags and categories, answer with a SHORT topical name of two to five words in " +
		languageName(util.PrimaryLanguageSubtag(lang)) + ".\n\n" +
		"Rules: name the common SUBJECT, not one of the documents. No sentence, no punctuation at the end, no " +
		"quotes, at most 120 characters. Never copy an identifier, a path, a host name or a key from the input.\n\n" +
		"Answer with JSON and nothing else: {\"label\": \"...\"}\n\n" +
		promptguard.Rule(nonce) +
		clusterHarden
}

// clusterHarden pins the output shape to a single-key object against chatty
// models that add reasoning fields. Byte-identical to the goldbench
// cluster-label-v2 A/B variant and appended in the same position (after the
// guard rule) that the A/B measured. Evidence: parse 0.304→0.391, token-F1
// 0.188→0.221 on a format-breaking model (nemotron35-lightning, same-run A/B
// 2026-08-15); neutral on models that already parse at 1.0.
const clusterHarden = "\n\nReturn exactly one JSON object with the single key \"label\" and no other keys. " +
	"Do not add a \"reasoning\", \"explanation\", \"notes\" or any further field."

// promptClusterLabel is the identity of the label instruction (E04-5). It is
// the one body of the thirteen that is ASSEMBLED rather than declared — five
// literals, the language name, the guard rule and clusterHarden — so the
// identity names the function, not a constant. Version = the date the emitted
// text last changed (206c135c, the clusterHarden promotion); T04-5 rewrote
// the function around util.PrimaryLanguageSubtag afterwards without moving a
// byte of what the model receives.
var promptClusterLabel = prompts.Register(
	"topiclabel.systemPromptFor", "2026-08-16", "github.com/GottZ/ctx/internal/topiclabel")

// promptCore is everything the model sees about one topic.
type promptCore struct {
	Titles     []string `json:"titles"`
	Tags       []string `json:"tags"`
	Categories []string `json:"categories"`
}

// labelInputs are the inputs of systemPromptFor and buildUser that the call
// archive keeps (#680): the label language and the core, rendered with the
// call's nonce.
type labelInputs struct {
	Language string     `json:"language"`
	Core     promptCore `json:"core"`
}

// buildUser assembles the user message: the task line, the separator, and then
// EXACTLY ONE guarded block carrying every byte of corpus text — titles, tags
// and categories alike (the classify doctrine, llm/classify.go). A separator
// reproduced inside a title is then data, not structure.
//
// Titles only, never content (design/01 §5.4): the sensitivity fold is the same
// either way, but the transferred volume differs by orders of magnitude, a
// cluster name is an abstraction OVER titles, and a title is single-line and
// therefore fully normalisable by ClampLine while content legitimately carries
// newlines.
//
// It renders the core it is given, every title of it: the budget pass that
// decides which titles the prompt shows is labelPrompt's, and the call
// archive keeps the core as that pass left it, so this function renders the
// prompt on the wire from the archived inputs.
func buildUser(nonce string, core promptCore) string {
	var body strings.Builder
	body.WriteString("Titles:\n")
	for _, t := range core.Titles {
		body.WriteString(titleLine(t))
	}
	if len(core.Tags) > 0 {
		body.WriteString("\nTags: ")
		body.WriteString(promptguard.ClampLine(strings.Join(core.Tags, ", ")))
		body.WriteString("\n")
	}
	if len(core.Categories) > 0 {
		body.WriteString("\nCategories: ")
		body.WriteString(promptguard.ClampLine(strings.Join(core.Categories, ", ")))
		body.WriteString("\n")
	}
	return "Name the cluster described by the following block titles.\n\n" +
		promptguard.Wrap(nonce, "cluster-core", body.String())
}

// titleLine is a core title's line in the user message before Wrap
// neutralises the block it stands in: one line, so a title cannot forge the
// next one.
func titleLine(t string) string { return "- " + promptguard.ClampLine(t) + "\n" }

// renderTitleLine is a core title's line as the prompt carries it. Wrap
// neutralises the whole block, and that is the sum of neutralising its parts
// one by one: every part ends in "\n", so a token that crossed into the next
// part would hold that line break; the tokens without one ("<|" and the
// marker tags) cannot, and the two with one ("\n\nHuman:", "\n\nAssistant:")
// would need the next part to start with "\nHuman:" or "\nAssistant:" — a
// title line starts with "- ", the tag and category lines with "\nTags: " and
// "\nCategories: ". Pinned by TestClusterLabelTitleLinesAddUpToTheRendering.
func renderTitleLine(t string) string {
	n, _ := promptguard.Neutralize(titleLine(t))
	return n
}

// labelPrompt is the system prompt and the user message of one label call
// with the verdict of their budget pass: shown is the core as the prompt
// shows it, the first of its titles (the last of them possibly cut), and
// "" for the user message when not one title fits.
//
// THE BUDGET MEASURES THE PROMPT AS IT IS SENT (#733). The system prompt and
// everything of the user message but the title lines are fixed; each title
// counts as its line as rendered (renderTitleLine), and promptguard.Fit holds
// the whole to budget, from the last title in the order loadCore reads the
// core: promptguard.BudgetClusterLabel, or what the smallest window of the
// rows that serve the call holds below it (#745). graph_overview.label_prompt_max_titles has no
// upper bound, and 24 titles at the write path's 500-rune cap rendered
// 13 689 runes of prose and 19 929 of ChatML openers. A cut the budget gives
// a title ends in the truncation marker.
func labelPrompt(lang, nonce string, core promptCore, budget int) (system, user string, shown promptCore, rep promptguard.Report) {
	system = systemPromptFor(lang, nonce)
	shown = promptCore{Tags: core.Tags, Categories: core.Categories}
	fixed := utf8.RuneCountInString(system) + utf8.RuneCountInString(buildUser(nonce, shown))
	items := make([]promptguard.Item, len(core.Titles))
	for i, t := range core.Titles {
		items[i] = promptguard.Item{
			Ref:    strconv.Itoa(i + 1),
			Shown:  t,
			Render: renderTitleLine,
			Marker: redact.Truncated,
			Floor:  promptguard.MinCutRunes - utf8.RuneCountInString(redact.Truncated),
		}
	}
	fitted, rep := promptguard.Fit(fixed, items, budget)
	if rep.Err != nil {
		return system, "", shown, rep
	}
	for _, f := range fitted {
		if f.Dropped {
			break // the kept titles are a prefix (promptguard.Fit)
		}
		shown.Titles = append(shown.Titles, f.Text)
	}
	if len(shown.Titles) == 0 {
		return system, "", shown, rep
	}
	return system, buildUser(nonce, shown), shown, rep
}
