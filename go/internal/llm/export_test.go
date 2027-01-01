package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// PrincipalCtxForTest exposes the package-internal authenticated-caller ctx to
// the external llm_test package (integration tests). MW4 removed every
// principal parameter — interactive is granted ONLY through the principal
// hook that TestMain installs for this binary, so external tests needing an
// interactive lease must use this ctx rather than reconstructing fields.
func PrincipalCtxForTest() context.Context { return testPrincipalCtx() }

// DayDatesForTest exposes the days the rules read off a text in the two day
// forms (findDayDates) to the differential test against store.ExtractDates,
// which the external package can import (store depends on llm).
func DayDatesForTest(s string) []time.Time {
	ds := findDayDates(s)
	out := make([]time.Time, len(ds))
	for i, d := range ds {
		out[i] = d.day
	}
	return out
}

// MaxYearsAheadForTest exposes how many years after the current one a bare
// year may name as a window's edge (maxYearsAhead) to the external test that
// holds the years of a year edge against the write side's window.
const MaxYearsAheadForTest = maxYearsAhead

// TemporalSystemForTest is the temporal normalisation's system prompt for
// now (NormalizeTemporal's builder), for the call archive's tests (#680):
// the archived inputs render the prompt the call sent.
func TemporalSystemForTest(now time.Time) string {
	return fmt.Sprintf(temporalPromptTemplate, buildCalendar(now))
}

// RenderSynthesisForTest renders a synthesis prompt with the body of
// settings' prompt version from archived inputs (buildPromptWith, #680).
func RenderSynthesisForTest(s SynthesisSettings, nonce string, now time.Time, query string, sources []Source, keeps []int, dates []TemporalDate, cut int) (system, user string) {
	body, _ := selectSystemPrompt(s)
	return buildPromptWith(synthesisVariant{body: body}, nonce, now, query, sources, keeps, dates, cut)
}

// ClassifyPromptForTest is the audit question's prompt (classifySystemPrompt
// and buildClassifyUser) for the call archive's tests (#680).
func ClassifyPromptForTest(question, title, content string) (system, user string) {
	return classifySystemPrompt, buildClassifyUser(question, title, content)
}

// TemporalJudgementForTest renders the prompt of a call of TemporalJudge from
// its archived inputs; pipeline names the call.
func TemporalJudgementForTest(pipeline string, inputs []byte) (system, user string, err error) {
	if pipeline == "query-temporal-purpose" {
		var in purposeInputs
		err = json.Unmarshal(inputs, &in)
		system, user = purposePrompt(in.Query, in.Time)
		return system, user, err
	}
	var in topicInputs
	err = json.Unmarshal(inputs, &in)
	system, user = topicPrompt(in.Query, in.Periods, in.Entries)
	return system, user, err
}
