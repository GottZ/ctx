package llm

import (
	"maps"
	"slices"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
)

// The builder inputs the call archive keeps of the llm package's chain
// calls (issue #680): per call site the arguments its builder renders the
// prompt from, so that a later build renders the same case again. Each type
// names its builder.

// translateInputs are the inputs of the query translation (translatePrompt):
// the system prompt is the constant translationSystemPrompt (or a variant's
// body, named on the attempt), the user prompt the query through the guard.
type translateInputs struct {
	Query string `json:"query"`
}

// temporalInputs are the inputs of the temporal normalisation
// (temporalPrompt, Now read in Zone): the template with that calendar, and
// the query through the guard. Zone is the name of Now's location
// (query.timezone, time.LoadLocation; for "Local" the zone's own name,
// callarchive.ZoneName): JSON keeps Now's offset, not its
// zone, and buildCalendar's AddDate steps over a change of the zone's
// offset by the zone's rules — a reading a week before such a change at
// midnight renders another calendar at the fixed offset (#716).
type temporalInputs struct {
	Query string    `json:"query"`
	Now   time.Time `json:"now"`
	Zone  string    `json:"zone"`
}

// classifyInputs are the inputs of classifyPrompt (the system prompt is the
// constant classifySystemPrompt). Budget is the rune budget the call's rows
// gave its pass (#745); a row from before it, without the key, was rendered
// at the pipeline's ceiling.
type classifyInputs struct {
	Question string `json:"question"`
	Title    string `json:"title"`
	Content  string `json:"content"`
	Budget   int    `json:"budget"`
}

// synthesisInputs are the inputs of buildPromptWith for every rendering a
// synthesis call may send: the query, the temporal dates, the clock reading,
// and per rendering — "" for the body, else the variant's name — the
// sources its budget pass kept, their cut and the runes of content the
// pass's cut keeps of them. The body's text is the one the call's prompt
// identity names (selectSystemPrompt), a variant's the one its name does
// (synthesisVariants). Now needs no zone: the builder only formats its
// date, which the offset JSON keeps decides.
type synthesisInputs struct {
	Query         string                        `json:"query"`
	TemporalDates []TemporalDate                `json:"temporal_dates,omitempty"`
	Now           time.Time                     `json:"now"`
	Renderings    map[string]synthesisRendering `json:"renderings"`
}

// synthesisRendering is one rendering's part of synthesisInputs.
type synthesisRendering struct {
	Sources   []synthesisSourceInput `json:"sources"`
	SourceCut int                    `json:"source_cut"`
	// Keeps are the runes of content the budget pass keeps of the sources,
	// by index, as buildPromptWith takes them: before the marker for a cut,
	// all of them for a source rendered whole, -1 for a source at its cut;
	// absent when no source was trimmed (#723). A prefix length since #733:
	// the rooms this field carried before (key "rooms", a length with the
	// marker) were measured on raw text.
	Keeps []int `json:"keeps,omitempty"`
}

// synthesisSourceInput is a Source as buildPromptWith reads it, with its id
// and scope for the reader.
type synthesisSourceInput struct {
	ID        string  `json:"id"`
	Scope     string  `json:"scope"`
	Title     string  `json:"title"`
	Category  string  `json:"category"`
	Content   string  `json:"content"`
	Score     float64 `json:"score"`
	AgeDays   int     `json:"age_days"`
	Untrusted bool    `json:"untrusted,omitempty"`
	// RerankRelevance and RRFScoreOriginal are the values the answer's
	// confidence label read when a reranker ranked it (ClassifySources): the
	// cross-encoder's relevance, and the score before a reranker. The builder
	// renders neither. Absent without a reranker (RRFScoreOriginal: or the
	// gravity's pre-boost score).
	RerankRelevance  *float64 `json:"rerank_relevance,omitempty"`
	RRFScoreOriginal *float64 `json:"rrf_score_original,omitempty"`
}

// synthesisArchive is the call archive's part of a synthesis call over
// builds (the body "" and every variant the chain's rows pick); nil while
// the archive does not record (the copy costs a call nothing then), and nil
// when a source's scope is unknown: a row must name the scope of every
// block it shows, or the tenant decision and the offboarding would miss
// one.
func synthesisArchive(query string, dates []TemporalDate, now time.Time, nonce string, builds map[string]synthesisBuild) *Archive {
	if !callarchive.Enabled() {
		return nil
	}
	in := synthesisInputs{Query: query, TemporalDates: dates, Now: now,
		Renderings: make(map[string]synthesisRendering, len(builds))}
	var scopes []string
	for _, name := range slices.Sorted(maps.Keys(builds)) {
		b := builds[name]
		r := synthesisRendering{SourceCut: b.cut, Keeps: b.keeps, Sources: make([]synthesisSourceInput, len(b.sources))}
		for i, s := range b.sources {
			if s.Scope == "" {
				return nil
			}
			r.Sources[i] = synthesisSourceInput{ID: s.ID, Scope: s.Scope, Title: s.Title, Category: s.Category,
				Content: s.Content, Score: s.Score, AgeDays: s.AgeDays, Untrusted: s.Untrusted, RerankRelevance: s.RerankRelevance, RRFScoreOriginal: s.RRFScoreOriginal}
			scopes = append(scopes, s.Scope)
		}
		in.Renderings[name] = r
	}
	return &Archive{Inputs: in, Nonces: []string{nonce}, Scopes: scopes}
}

// synthesisBlockIDs are the ids of every source any rendering of builds
// carries.
func synthesisBlockIDs(builds map[string]synthesisBuild) []string {
	var ids []string
	for _, b := range builds {
		for _, s := range b.sources {
			ids = append(ids, s.ID)
		}
	}
	return ids
}
