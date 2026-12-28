package llm

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

// cutAnswer is an answer in the shape the temporal prompt asks for, with what
// a reader of its beginning can trip over: brackets, quotes and escapes in the
// strings, and text beyond ASCII.
const cutAnswer = `{"dates":[{"ref":"a]b}\"],\"query\":\"","date":"2026-03-01","end":"2026-03-31","dir":"past"},` +
	`{"ref":"\u00fcberm\\orgen {[","date":"2026-12-28","end":null,"dir":"future"},` +
	`{"ref":"Übermut 🕰","date":"2026-05-07","end":null,"dir":"past"}],"query":"im \"März\" ]} 🕰 {\"dates\":[]}"}`

var cutAnswerDates = func() []TemporalDate {
	end := "2026-03-31"
	return []TemporalDate{{Ref: `a]b}"],"query":"`, Date: "2026-03-01", End: &end, Dir: "past"},
		{Ref: `überm\orgen {[`, Date: "2026-12-28", Dir: "future"}, {Ref: "Übermut 🕰", Date: "2026-05-07", Dir: "past"}}
}()

// TestParseTemporalResponseCutAnywhere: whatever byte the provider cuts the
// answer behind, the parser yields all of its dates or an error, never some of
// them, and yields them from the byte on that closes the field. The dates come
// first, and the question behind them, which nothing reads, is what fills the
// output cap (issue #950).
func TestParseTemporalResponseCutAnywhere(t *testing.T) {
	closed := strings.Index(cutAnswer, `}],"query"`) + 2
	for _, tt := range []struct {
		name, before string
	}{
		{name: "bare"},
		{name: "in a fence", before: "```json\n"},
		{name: "in a fence without a language", before: "```\n"},
	} {
		for n := range len(cutAnswer) + 1 {
			got, err := parseTemporalResponse(tt.before+cutAnswer[:n], "q", parserDay)
			if n < closed {
				if err == nil {
					t.Errorf("%s, cut behind byte %d, inside the dates: result %+v and no error", tt.name, n, got)
				}
				continue
			}
			if err != nil || got == nil || !reflect.DeepEqual(got.Dates, cutAnswerDates) {
				t.Errorf("%s, cut behind byte %d, after the dates: err %v, result %+v", tt.name, n, err, got)
			}
		}
	}
}

// TestParseTemporalResponseThatIsNoWholeJSON: the dates of such an answer
// count when their field is closed at the top of its object and stands there
// once; what else the model wrote does not make dates.
func TestParseTemporalResponseThatIsNoWholeJSON(t *testing.T) {
	const (
		day    = `{"ref":"gestern","date":"2026-12-26","end":null,"dir":"past"}`
		dates  = `"dates":[` + day + `]`
		other  = `"dates":[{"ref":"morgen","date":"2026-12-28","end":null,"dir":"future"}]`
		unread = "error"
		none   = "no reference"
	)
	for _, tt := range []struct {
		name, raw, want string
	}{
		{name: "the question first, then the dates", raw: `{"query":"was war gestern",` + dates + `,"note":"cut he`, want: "2026-12-26"},
		{name: "the question first, cut in it", raw: `{"query":"was war gestern \"dates\":[` + day, want: unread},
		{name: "the question first, cut in the dates", raw: `{"query":"was war gestern","dates":[` + day, want: unread},
		{name: "cut in the second entry", raw: `{"dates":[` + day + `,{"ref":"morgen","date":"2026-12-28"`, want: unread},
		{name: "cut between two entries", raw: `{"dates":[` + day + `,`, want: unread},
		{name: "cut behind the last entry", raw: `{"dates":[` + day, want: unread},

		{name: "no dates, cut in the question", raw: `{"dates":[],"query":"Bitte prüfe`, want: none},
		{name: "null for the dates, cut in the question", raw: `{"dates":null,"query":"Bitte prüfe`, want: none},
		{name: "an entry without a day, cut in the question", raw: `{"dates":[{"ref":"neulich","date":null}],"query":"Bitte prüfe`, want: none},

		{name: "the dates twice, cut behind both", raw: `{` + dates + `,` + other + `,"query":"was`, want: unread},
		{name: "the dates twice, cut in the second", raw: `{` + dates + `,"dates":[{"ref":"mor`, want: unread},
		{name: "the dates twice, the second in capitals", raw: `{` + dates + `,"Dates":[{"ref":"mor`, want: unread},
		{name: "dates of an object inside", raw: `{"result":{` + dates + `},"query":"was`, want: unread},
		{name: "no list", raw: `{"dates":"2026-12-26","query":"was`, want: unread},
		{name: "a number for a day", raw: `{"dates":[{"ref":"gestern","date":20261226}],"query":"was`, want: unread},
		{name: "a list for the object", raw: `[{` + dates + `},{"query":"was`, want: unread},
		{name: "prose before the JSON", raw: `The question names a day. {` + dates + `,"query":"was`, want: unread},
		{name: "nothing", raw: ``, want: unread},

		// What json.Unmarshal takes is read as before: of two fields the last.
		{name: "whole, the dates twice", raw: `{` + dates + `,` + other + `,"query":"was"}`, want: "2026-12-28"},
		{name: "whole, a number for the question", raw: `{` + dates + `,"query":5}`, want: unread},
		{name: "a number for the question, and a cut behind it", raw: `{` + dates + `,"query":5,"note":"cut he`, want: "2026-12-26"},

		{name: "an escape JSON does not have, in the question", raw: `{` + dates + `,"query":"siehe C:\Daten"}`, want: unread},
		{name: "such an escape, then the dates again", raw: `{` + dates + `,"query":"siehe C:\Daten","dates":[],"note":"cut`, want: unread},
		{name: "an escape JSON does not have, in the question, and a cut behind it", raw: `{` + dates + `,"query":"siehe C:\Daten auf`, want: unread},

		// A list closed too early is not all of the dates, and an object with
		// something behind it may be one the model quotes.
		{name: "text behind the JSON", raw: `{` + dates + `,"query":"was"} The question names a day.`, want: unread},
		{name: "a second answer behind the first", raw: `{` + dates + `,"query":"was"}{` + other + `,"query":"was"}`, want: unread},
		{name: "a quoted object, then the answer, cut", raw: `{` + dates + `} was in the question. {` + other + `,"query":"wa`, want: unread},
		{name: "the list closed behind the first entry", raw: `{"dates":[` + day + `],{"ref":"morgen","date":"2026-12-28"}],"query":"was"}`, want: unread},
		{name: "the list closed behind the first entry, cut there", raw: `{"dates":[` + day + `],{`, want: unread},
		{name: "text behind the list", raw: `{` + dates + ` and so on`, want: unread},
		{name: "a bracket too many behind the list", raw: `{` + dates + `],"query":"was"}`, want: unread},
		{name: "a fenced object in the question", raw: "{" + dates + ",\"query\":\"was tut ```{\\\"a\\\":1}``` seit", want: "2026-12-26"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseTemporalResponse(tt.raw, "q", parserDay)
			is := unread
			switch {
			case err == nil && got == nil:
				is = none
			case err == nil && len(got.Dates) == 1:
				is = got.Dates[0].Date
			case err == nil:
				is = "several"
			}
			if is != tt.want {
				t.Errorf("%s, want %s (result %+v, err %v)", is, tt.want, got, err)
			}
		})
	}
}

// TestParseTemporalResponseLeavesWholeJSONToUnmarshal: an answer that is whole JSON
// is what json.Unmarshal makes of it, entries and error, whatever is in it: the
// step that reads a cut answer (closedDates, withoutCalendarGuesses) has no
// part in it. want is the parser without that step.
func TestParseTemporalResponseLeavesWholeJSONToUnmarshal(t *testing.T) {
	const question = "Was ging beim letzten Umbau schief, und was war gestern?"
	want := func(raw string) (*TemporalResult, string) {
		if m := jsonFenceRe.FindStringSubmatch(raw); len(m) > 1 {
			raw = m[1]
		}
		if !json.Valid([]byte(raw)) && !strings.HasPrefix(raw, "```") {
			t.Fatalf("the case is no whole JSON: %s", raw)
		}
		var r TemporalResult
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return nil, fmt.Sprintf("llm: temporal: invalid JSON: %v: %s", err, raw)
		}
		if r.Dates = datedReferences(r.Dates); len(r.Dates) == 0 {
			return nil, ""
		}
		for i := range r.Dates {
			if !fallbackDirs[r.Dates[i].Dir] {
				r.Dates[i].Dir = ""
			}
		}
		r.DimensionWeights = DeriveDimensionWeights(question, r.Dates)
		return &r, ""
	}
	const (
		guess = `{"ref":"beim letzten Umbau","date":"2026-12-14","end":"2026-12-20","dir":"past"}`
		day   = `{"ref":"gestern","date":"2026-12-26","end":null,"dir":"past"}`
	)
	dates := []string{`[` + guess + `]`, `[` + guess + `,` + day + `]`, `[{"ref":"seit dem letzten Umbau","date":null,"end":"2026-12-27","dir":"range"}]`, `[]`, `null`,
		`[` + day + `,{"ref":"morgen","date":20261228}]`, `[` + day + `,{"ref":"morgen","date":"2026-12-28","end":5}]`, `[{"ref":7,"date":"2026-12-26"}]`,
		`[` + day + `,"morgen"]`, `"2026-12-26"`, day, `5`, `[` + guess + `],"dates":[` + day + `]`, `[` + day + `],"Dates":5`}
	rest := []string{``, `,"query":"was"`, `,"query":5`, `,"query":null`, `,"query":["was"]`, `,"query":{"dates":[]}`, `,"dimension_weights":{"linear":"1"}`,
		`,"dimension_weights":[1]`, `,"note":5`, `,"note":{"a":[1,2]},"query":false`}
	var answers []string
	for _, d := range dates {
		for _, r := range rest {
			answers = append(answers, `{"dates":`+d+r+`}`, `{"query":5,"dates":`+d+r+`}`)
		}
	}
	answers = append(answers, `[{"dates":[`+day+`]}]`, `[`+day+`]`, `[]`, `{}`, `"gestern"`, `5`, `null`, `{"result":{"dates":[`+day+`]}}`)
	refused := 0
	for _, a := range answers {
		for _, raw := range []string{a, "```json\n" + a + "\n```", "```\n" + a + "\n```", "Hier:\n```json\n" + a + "\n```\nFertig."} {
			if !strings.HasPrefix(a, "{") && strings.HasPrefix(raw, "Hier") {
				continue // the fence of an array stays, and the text around it is no JSON
			}
			wantRes, wantErr := want(raw)
			got, err := parseTemporalResponse(raw, question, parserDay)
			gotErr := ""
			if err != nil {
				gotErr = err.Error()
				refused++
			}
			if gotErr != wantErr || !reflect.DeepEqual(got, wantRes) {
				t.Errorf("%s\n got %+v, %q\nwant %+v, %q", raw, got, gotErr, wantRes, wantErr)
			}
		}
	}
	if refused == 0 || refused == 4*len(answers) {
		t.Errorf("%d answers refused: the cases do not cover both", refused)
	}
}

// TestParseTemporalResponseCutAnswerWithAnEndAlone: of an answer cut behind its
// dates, the entry that names only its end stays as in a whole one, though its
// ref says "last", and the week looked up for the thing beside it goes. The
// whole answer keeps all three.
func TestParseTemporalResponseCutAnswerWithAnEndAlone(t *testing.T) {
	const (
		question = "Was hat sich seit dem letzten Umbau geändert? Beim letzten Umbau fehlte der Plan, und gestern war es laut."
		answer   = `{"dates":[{"ref":"seit dem letzten Umbau","date":null,"end":"2026-12-27","dir":"range"},` +
			`{"ref":"beim letzten Umbau","date":"2026-12-14","end":"2026-12-20","dir":"past"},` +
			`{"ref":"gestern","date":"2026-12-26","end":null,"dir":"past"}],"query":"Was hat sich seit dem let`
	)
	today, sunday := "2026-12-27", "2026-12-20"
	since, guess, day := TemporalDate{Ref: "seit dem letzten Umbau", End: &today, Dir: "range"},
		TemporalDate{Ref: "beim letzten Umbau", Date: "2026-12-14", End: &sunday, Dir: "past"}, TemporalDate{Ref: "gestern", Date: "2026-12-26", Dir: "past"}
	for _, tt := range []struct {
		name, raw string
		want      []TemporalDate
	}{
		{name: "cut", raw: answer, want: []TemporalDate{since, day}},
		{name: "whole", raw: answer + `zten"}`, want: []TemporalDate{since, guess, day}},
	} {
		got, err := parseTemporalResponse(tt.raw, question, parserDay)
		if err != nil || got == nil || !reflect.DeepEqual(got.Dates, tt.want) {
			t.Errorf("%s: result %+v, err %v, want %+v", tt.name, got, err, tt.want)
		}
	}
}

// TestNormalizeTemporalReadsTheDatesOfACutAnswer: on every wire, one call
// brings the dates of a question whose repetition runs into the output cap,
// and an answer cut inside its dates brings none and no second call.
func TestNormalizeTemporalReadsTheDatesOfACutAnswer(t *testing.T) {
	question, err := json.Marshal(checkpointQuestion)
	if err != nil {
		t.Fatal(err)
	}
	const dates = `{"dates":[{"ref":"beim Umzug Anfang Mai 2026","date":"2026-05-01","end":"2026-05-10","dir":"past"},{"ref":"gestern","date":"2026-12-26","end":null,"dir":"past"}]`
	for _, wire := range []struct {
		protocol backends.Protocol
		stop     string
	}{
		{backends.ProtocolOllama, "length"}, {backends.ProtocolOpenAI, "length"}, {backends.ProtocolAnthropic, "max_tokens"}, {backends.ProtocolOpenAI, ""},
	} {
		for _, tt := range []struct {
			name, content string
			dates         int
		}{
			{name: "cut in the question", content: dates + `,"query":` + string(question[:900]), dates: 2},
			{name: "cut in the dates", content: dates[:len(dates)-1]},
		} {
			t.Run(string(wire.protocol)+" "+wire.stop+", "+tt.name, func(t *testing.T) {
				row, calls := countedRow(t, answeringRow(t, wire.protocol, tt.content, wire.stop, 300))
				got, err := normalizeOver(t, row, checkpointQuestion)
				if n := calls.Load(); n != 1 {
					t.Errorf("%d calls, want 1", n)
				}
				if tt.dates == 0 {
					if err == nil || got != nil || !strings.Contains(err.Error(), "cut at its output cap (300 tokens, cap ") {
						t.Errorf("result %+v, err %v", got, err)
					}
					return
				}
				if err != nil || got == nil || len(got.Dates) != tt.dates || got.Dates[0].Date != "2026-05-01" || !got.Cut {
					t.Errorf("result %+v, err %v", got, err)
				}
			})
		}
	}
}
