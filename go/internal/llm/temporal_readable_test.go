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
// that names none is no reference.
func TestParseTemporalResponseKeepsWhatItsReadersRead(t *testing.T) {
	const yesterday = `{"ref":"gestern","date":"2026-12-26","end":null,"dir":"past"}`
	end := "2026-12-26"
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
		{name: "an end without a start", dates: `{"ref":"since the migration","date":null,"end":"2026-12-27","dir":"range"}`},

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
			got, err := parseTemporalResponse(`{"dates":[`+tt.dates+`]}`, "q")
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
// first entry with a date, the one the gravity reads.
func TestParseTemporalResponseWeighsTheDateItKeeps(t *testing.T) {
	got, err := parseTemporalResponse(`{"dates":[{"ref":"neulich","date":null,"end":null,"dir":"past"},`+
		`{"ref":"am Dienstag","date":"2026-12-22","end":null,"dir":"past"}]}`, "was war neulich am dienstag")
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
	if got != nil {
		if system, _ := BuildPrompt("q", nil, got.Dates, SynthesisSettings{}); strings.Contains(system, "recently = ") {
			t.Error("the synthesis prompt names a date that is none")
		}
	}
}
