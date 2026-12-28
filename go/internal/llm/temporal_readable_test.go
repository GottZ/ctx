package llm

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

// TestParseTemporalResponseKeepsWhatItsReadersRead: every reader of
// TemporalResult.Dates takes an entry for a time the question names (the
// filter of superseded blocks stops at the first one, the gravity reads only
// the first one, the synthesis prompt prints each), so an entry of the model
// that names none is no reference. An entry that names only its end is one.
func TestParseTemporalResponseKeepsWhatItsReadersRead(t *testing.T) {
	const yesterday = `{"ref":"gestern","date":"2026-12-26","end":null,"dir":"past"}`
	end, today, november := "2026-12-26", "2026-12-27", "2025-11-30"
	day := TemporalDate{Ref: "gestern", Date: "2026-12-26", Dir: "past"}
	for _, tt := range []struct {
		name, dates string
		want        []TemporalDate
	}{
		{name: "no date", dates: `{"ref":"recently","date":null,"end":null,"dir":"past"}`},
		{name: "the key left out", dates: `{"ref":"recently"}`},
		{name: "an empty date", dates: `{"ref":"recently","date":"","end":null,"dir":"past"}`},
		{name: "a word for the date", dates: `{"ref":"recently","date":"unknown","end":null,"dir":"past"}`},
		{name: "the prompt's placeholder", dates: `{"ref":"recently","date":"YYYY-MM-DD","end":null,"dir":"past"}`},
		{name: "a month for the day", dates: `{"ref":"im März","date":"2026-03","end":null,"dir":"past"}`},
		{name: "a day the calendar does not have", dates: `{"ref":"Ende Februar","date":"2026-02-30","end":null,"dir":"past"}`},
		{name: "a year 0 of zeros", dates: `{"ref":"damals","date":"0000-00-00","end":null,"dir":"past"}`},
		{name: "neither a date nor an end that is one", dates: `{"ref":"seit Kurzem","date":null,"end":"null","dir":"range"}`},

		{name: "an end without a start", dates: `{"ref":"since the migration","date":null,"end":"2026-12-27","dir":"range"}`,
			want: []TemporalDate{{Ref: "since the migration", End: &today, Dir: "range"}}},
		{name: "a past end without a start", dates: `{"ref":"since the fire until the end of November","date":null,"end":"2025-11-30","dir":"until"}`,
			want: []TemporalDate{{Ref: "since the fire until the end of November", End: &november, Dir: DirUntil}}},
		{name: "an end and a word for the start", dates: `{"ref":"seit dem Umbau","date":"unknown","end":"2026-12-27","dir":"range"}`,
			want: []TemporalDate{{Ref: "seit dem Umbau", End: &today, Dir: "range"}}},
		{name: "an end without a start before a date", dates: `{"ref":"seit dem Umbau","date":null,"end":"2026-12-27","dir":"range"},` + yesterday,
			want: []TemporalDate{{Ref: "seit dem Umbau", End: &today, Dir: "range"}, day}},
		{name: "a date", dates: yesterday, want: []TemporalDate{day}},
		{name: "a date behind an entry without one", want: []TemporalDate{day},
			dates: `{"ref":"beim letzten Neustart","date":null,"end":null,"dir":"past"},` + yesterday},
		{name: "a date before an entry without one", want: []TemporalDate{day},
			dates: yesterday + `,{"ref":"beim letzten Neustart","date":null,"end":null,"dir":"past"}`},
		{name: "a window of one day", dates: `{"ref":"gestern","date":"2026-12-26","end":"2026-12-26","dir":"past"}`,
			want: []TemporalDate{{Ref: "gestern", Date: "2026-12-26", End: &end, Dir: "past"}}},
		{name: "a window", dates: `{"ref":"Ende Dezember","date":"2026-12-21","end":"2026-12-26","dir":"past"}`,
			want: []TemporalDate{{Ref: "Ende Dezember", Date: "2026-12-21", End: &end, Dir: "past"}}},
		{name: "null written as a word for the end", dates: `{"ref":"gestern","date":"2026-12-26","end":"null","dir":"past"}`, want: []TemporalDate{day}},
		{name: "an empty end", dates: `{"ref":"gestern","date":"2026-12-26","end":"","dir":"past"}`, want: []TemporalDate{day}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseTemporalResponse(`{"dates":[`+tt.dates+`]}`, "q", parserDay)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == nil {
				if got != nil {
					t.Errorf("the question counts as temporal: %+v", got)
				}
				return
			}
			if got == nil || !reflect.DeepEqual(got.Dates, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestParseTemporalResponseWeighsTheDateItKeeps: the weights come from the
// first entry that stays, the one the gravity reads.
func TestParseTemporalResponseWeighsTheDateItKeeps(t *testing.T) {
	got, err := parseTemporalResponse(`{"dates":[{"ref":"neulich","date":null,"end":null,"dir":"past"},`+
		`{"ref":"am Dienstag","date":"2026-12-22","end":null,"dir":"past"}]}`, "was war neulich am dienstag", parserDay)
	if err != nil || got == nil || got.DimensionWeights["weekday"] != 0.4 {
		t.Errorf("err %v, result %+v", err, got)
	}
}

// TestNormalizeTemporalVagueQuestion is eval.sh's T03, "What embedding changes
// happened recently?": the model finds the reference and no date for it, and
// the question stays without one. As a temporal question it kept the blocks
// its successors had replaced, and the synthesis prompt said "recently = ".
func TestNormalizeTemporalVagueQuestion(t *testing.T) {
	const answer = `{"dates":[{"ref":"recently","date":null,"end":null,"dir":"past"}]}`
	model := newWireRecorder(t, "```json\n"+answer+"\n```")
	got, err := NormalizeTemporal(testPrincipalCtx(), nil, translatePool(model.backend(backends.ProtocolOpenAI)), nil, "", backends.SensPersonal,
		"What embedding changes happened recently?", time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), "", 0, testAdmission(t, dispatch.ClassInteractive))
	if err != nil || got != nil {
		t.Errorf("result %+v, err %v", got, err)
	}
	var dates []TemporalDate
	if got != nil {
		dates = got.Dates
	}
	if system, _ := BuildPrompt("q", nil, dates, SynthesisSettings{}); strings.Contains(system, "The user's query references these dates") {
		t.Error("the synthesis prompt names a date the question has not")
	}
}

// TestParseTemporalResponseSinceAnEvent: "since the rebuild" has an end, today,
// and a start the model cannot know. The question asks for the course of
// things up to that end, so it stays temporal; the start stays unnamed, and
// no reader takes the end for the day of the reference.
func TestParseTemporalResponseSinceAnEvent(t *testing.T) {
	for _, end := range []string{"2026-12-27", "2026-11-15", "2027-01-01"} {
		// A Sunday, a Sunday and a Friday: with the end for its date the entry
		// would weigh the weekday of the question.
		weekday := map[string]string{"2026-12-27": "Sonntag", "2026-11-15": "Sonntag", "2027-01-01": "Freitag"}[end]
		got, err := parseTemporalResponse(`{"dates":[{"ref":"seit dem Umbau","date":null,"end":"`+end+`","dir":"range"}]}`, "was hat sich seit dem umbau am "+weekday+" geändert", parserDay)
		if err != nil || got == nil || len(got.Dates) != 1 {
			t.Fatalf("end %s: the question is not temporal: %+v, err %v", end, got, err)
		}
		if want := map[string]float64{"linear": 1}; !reflect.DeepEqual(got.DimensionWeights, want) {
			t.Errorf("end %s: weights %v, want %v", end, got.DimensionWeights, want)
		}
		if fts, want := TemporalToFTSExpansion(got.Dates), end+" OR "+end[:7]; fts != want {
			t.Errorf("end %s: full-text terms %q, want %q", end, fts, want)
		}
		system, _ := BuildPrompt("q", nil, got.Dates, SynthesisSettings{})
		if want := "these dates: seit dem Umbau =  to " + end + ". Use this"; !strings.Contains(system, want) {
			t.Errorf("end %s: the synthesis prompt does not say %q", end, want)
		}
	}
}
