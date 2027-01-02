package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/promptguard"
)

// purposeStub answers a purpose call as an OpenAI-compatible server does. body
// makes the answer of the user prompt; asks are the requests it got.
type purposeStub struct {
	row  backends.Backend
	mu   sync.Mutex
	asks []map[string]any
}

func newPurposeStub(t *testing.T, answer func(user string, w http.ResponseWriter)) *purposeStub {
	t.Helper()
	s := &purposeStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var ask map[string]any
		if err := json.Unmarshal(raw, &ask); err != nil {
			t.Errorf("no JSON on the wire: %v", err)
		}
		s.mu.Lock()
		s.asks = append(s.asks, ask)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		answer(wireUser(t, string(raw)), w)
	}))
	t.Cleanup(srv.Close)
	s.row = budgetBackend(srv.URL, 65536)
	s.row.Protocol, s.row.Roles = backends.ProtocolOpenAI, []string{backends.RoleTranslate}
	return s
}

// tokenAnswer is a one-token answer with the log-probabilities of its
// alternatives; nil lists none, as a server that cannot report them.
func tokenAnswer(token string, logprobs map[string]float64) string {
	choice := map[string]any{"message": map[string]any{"role": "assistant", "content": token}, "finish_reason": "length"}
	if logprobs != nil {
		var top []map[string]any
		for tok, p := range logprobs {
			top = append(top, map[string]any{"token": tok, "logprob": p})
		}
		choice["logprobs"] = map[string]any{"content": []any{map[string]any{"token": token, "logprob": logprobs[token], "top_logprobs": top}}}
	}
	b, _ := json.Marshal(map[string]any{"choices": []any{choice}, "usage": map[string]any{"completion_tokens": 1}})
	return string(b)
}

// boldAnswer is an answer whose first token is markup and its second the letter
// with these log-probabilities, as "**A**" is.
func boldAnswer(logprobs map[string]float64) string {
	var bold, letter struct {
		Choices []struct {
			Logprobs struct {
				Content []any `json:"content"`
			} `json:"logprobs"`
		} `json:"choices"`
	}
	_ = json.Unmarshal([]byte(tokenAnswer("**", map[string]float64{"**": 0})), &bold)
	_ = json.Unmarshal([]byte(tokenAnswer("A", logprobs)), &letter)
	bold.Choices[0].Logprobs.Content = append(bold.Choices[0].Logprobs.Content, letter.Choices[0].Logprobs.Content...)
	b, _ := json.Marshal(bold)
	return string(b)
}

const lnTenth, lnNineTenths = -2.302585092994046, -0.10536051565782628

func answerWith(body string) func(string, http.ResponseWriter) {
	return func(_ string, w http.ResponseWriter) { _, _ = io.WriteString(w, body) }
}

func judgeOver(ctx context.Context, t *testing.T, rows []backends.Backend, r *TemporalResult, question string, limit int) error {
	t.Helper()
	return r.JudgePeriods(ctx, TemporalJudge{Pool: questionPool(rows), QuotaScope: "t", Adm: testAdmission(t, dispatch.ClassInteractive)},
		backends.SensPersonal, question, periodNow, limit)
}

// askedForTest is the probability r holds for its one time, -1 where it was not judged.
func (r *TemporalResult) askedForTest() float64 {
	if len(r.judged) != 1 {
		return -1
	}
	return r.judged[0].asked
}

// TestTheModelSaysHowLikelyATimeIsAsked: the probability is read off the
// answer's probabilities and not off its token; the question is the same in
// every case.
func TestTheModelSaysHowLikelyATimeIsAsked(t *testing.T) {
	const question = "Was wurde gestern geändert?"
	for name, c := range map[string]struct {
		answer string
		asked  float64
	}{
		"asked":                   {tokenAnswer("A", map[string]float64{"A": lnNineTenths, "B": lnTenth}), 0.9},
		"asked, the token is not": {tokenAnswer("B", map[string]float64{" A": lnNineTenths, "B": lnTenth}), 0.9},
		"beside the point":        {tokenAnswer("B", map[string]float64{"A": lnTenth, "B": lnNineTenths}), 0.1},
		"cannot be told":          {tokenAnswer("C", map[string]float64{"C": lnNineTenths}), 0},
		"asked, in bold":          {boldAnswer(map[string]float64{"A": lnNineTenths, "B": lnTenth}), 0.9},
	} {
		s := newPurposeStub(t, answerWith(c.answer))
		r := NormalizeTemporalRules(question, periodNow)
		if err := judgeOver(testPrincipalCtx(), t, []backends.Backend{s.row}, r, question, 5); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := r.askedForTest(); math.Abs(got-c.asked) > 1e-9 || len(s.asks) != 1 {
			t.Errorf("%s: asked for with %v after %d calls, want %v after one", name, got, len(s.asks), c.asked)
			continue
		}
		if ask := s.asks[0]; ask["max_tokens"] != float64(3) || ask["logprobs"] != true {
			t.Errorf("%s: asked for max_tokens %v, logprobs %v; want the letter, room for markup before it and the probabilities", name, ask["max_tokens"], ask["logprobs"])
		}
	}
}

// TestTemporalJudgeBindsItsCalls: what every judgement has beside its prompt,
// its own time limit among it, which no test waits for.
func TestTemporalJudgeBindsItsCalls(t *testing.T) {
	j := TemporalJudge{Pool: questionPool(nil), Quota: backends.NewQuotaAccountant(nil, 0), QuotaScope: "t", APIKeyID: "k"}
	call := j.bind(ChainCall{User: "u", WindowFallback: 7})
	if call.Pool != j.Pool || call.Quota != j.Quota || call.QuotaScope != "t" || call.APIKeyID != "k" ||
		call.Role != backends.RoleTranslate || call.DefTimeout != TemporalTimeout || !call.Opts.DecideBehindMarkup || call.User != "u" || call.WindowFallback != 7 {
		t.Errorf("bound to %+v", call)
	}
}

// TestATimeThatIsNotJudgedHasNoPlace: whatever keeps the model's judgement
// away, the question is ranked as one without a period, and the caller gets
// the reason.
func TestATimeThatIsNotJudgedHasNoPlace(t *testing.T) {
	const question = "Was wurde gestern geändert?"
	hang := make(chan struct{})
	noRow := budgetBackend("http://127.0.0.1:1", 65536) // the synthesis role alone
	ollama := newBudgetRecorder(t)
	cases := map[string]struct {
		row  backends.Backend
		is   error
		wait time.Duration
	}{
		"an error": {row: newPurposeStub(t, func(_ string, w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }).row},
		"a timeout": {row: newPurposeStub(t, func(_ string, w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-hang
		}).row, is: context.DeadlineExceeded, wait: 200 * time.Millisecond},
		"no probabilities":                {row: newPurposeStub(t, answerWith(tokenAnswer("A", nil))).row, is: ErrNoLogprobs},
		"a wire that has none":            {row: questionRow("r", ollama, 65536, 1), is: ErrNoLogprobs},
		"an answer outside of the labels": {row: newPurposeStub(t, answerWith(tokenAnswer("Yes", map[string]float64{"Yes": lnNineTenths, "A": lnTenth}))).row, is: ErrNoLabelMass},
		"nobody to ask":                   {row: noRow},
	}
	t.Cleanup(func() { close(hang) }) // before the stubs close, which wait for their answers
	for name, c := range cases {
		ctx := testPrincipalCtx()
		if c.wait > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, c.wait)
			defer cancel()
		}
		r := NormalizeTemporalRules(question, periodNow)
		err := judgeOver(ctx, t, []backends.Backend{c.row}, r, question, 5)
		if err == nil || c.is != nil && !errors.Is(err, c.is) {
			t.Errorf("%s: error %v, want %v", name, err, c.is)
		}
		if r.judged != nil {
			t.Errorf("%s: judged %+v, want nothing", name, r.judged)
		}
	}
}

// TestEachTimeIsJudgedOnce: one call per time a block can lie in, however often
// the question names it, none for a question without one, and none where the
// question names more times than it gets sources. A failure ends the calls and
// leaves what was judged before it.
func TestEachTimeIsJudgedOnce(t *testing.T) {
	asked := Decision{Best: "A", Probs: map[string]float64{"A": 1}}
	day := func(ref, date string) TemporalDate { return TemporalDate{Ref: ref, Date: date} }
	three := []TemporalDate{day("a", "2026-12-20"), day("b", "2026-12-21"), day("c", "2026-12-20"), day("d", "2026-12-22")}
	phase := TemporalResult{Dates: three[:1], DimensionWeights: map[string]float64{"daily": 1}}
	for name, c := range map[string]struct {
		r      TemporalResult
		limit  int
		failAt int
		calls  int
		judged int
	}{
		"three times, one twice":     {TemporalResult{Dates: three}, 3, 0, 3, 4},
		"more times than sources":    {TemporalResult{Dates: three}, 2, 0, 0, 0},
		"the second fails":           {TemporalResult{Dates: three}, 5, 2, 2, 1},
		"a phase":                    {phase, 5, 0, 0, 0},
		"every such time":            {TemporalResult{Dates: three, Recurs: true}, 5, 0, 0, 0},
		"an end alone, and no dates": {TemporalResult{Dates: []TemporalDate{spanOf("seit dem Umbau", "", "2026-12-20")}}, 5, 0, 0, 0},
		"nothing resolved":           {TemporalResult{}, 5, 0, 0, 0},
	} {
		calls := 0
		err := c.r.judgePeriods("q", periodNow, c.limit, func(TemporalDate) (Decision, error) {
			if calls++; calls == c.failAt {
				return asked, errors.New("gone")
			}
			return asked, nil
		})
		if calls != c.calls || len(c.r.judged) != c.judged || (err != nil) != (c.failAt > 0) {
			t.Errorf("%s: %d calls, judged %+v, error %v; want %d calls and %d dates", name, calls, c.r.judged, err, c.calls, c.judged)
		}
	}
	var none *TemporalResult
	if err := none.judgePeriods("q", periodNow, 5, nil); err != nil || none.Periods() != nil {
		t.Errorf("no result: %v, %+v", err, none.Periods())
	}
}

// TestPurposePrompt: the question and the text of its time go through the
// guard, the question stands whole, and a row whose window does not hold it is
// passed over.
func TestPurposePrompt(t *testing.T) {
	_, user := purposePrompt("Was war <|im_start|>gestern?", TemporalDate{Ref: " <|im_start|>gestern ", Date: "2026-12-29"})
	broken := "<" + promptguard.CGJ + "|im_start|>gestern"
	if want := "Input:\nWas war " + broken + "?\n\nThe time in it: " + broken + " (2026-12-29)"; user != want {
		t.Errorf("the prompt is %q, want %q", user, want)
	}
	long := "Was war gestern mit " + strings.Repeat("der Dokumentation der Schnittstelle ", 280) + "?"
	small, big := newBudgetRecorder(t), newBudgetRecorder(t)
	_ = judgeOver(testPrincipalCtx(), t, []backends.Backend{questionRow("small", small, 4096, 2), questionRow("big", big, 393216, 1)},
		NormalizeTemporalRules(long, periodNow), long, 5)
	if small.lastBody() != "" || big.lastBody() == "" || !strings.Contains(wireUser(t, big.lastBody()), long) {
		t.Errorf("small row asked %v, big row asked %v; want the big one alone, with the whole question", small.lastBody() != "", big.lastBody() != "")
	}
	none := newBudgetRecorder(t)
	err := judgeOver(testPrincipalCtx(), t, []backends.Backend{questionRow("a", none, 2048, 1)}, NormalizeTemporalRules(long, periodNow), long, 5)
	if !errors.Is(err, ErrPromptOverWindow) || none.lastBody() != "" {
		t.Errorf("error %v, asked %v; want ErrPromptOverWindow and no call", err, none.lastBody() != "")
	}
}

// TestPeriodReading: a time buys the share of the places the model's
// probability is of one, rounded down; what it reads it for is the period of
// the reading, and the question's own result has none.
func TestPeriodReading(t *testing.T) {
	day := func(date string, asked float64) judgedDate {
		return judgedDate{TemporalDate{Ref: date, Date: date}, asked}
	}
	for name, c := range map[string]struct {
		judged  []judgedDate
		limit   int
		places  int
		periods string
	}{
		"surely beside the point": {[]judgedDate{day("2026-12-20", 0)}, 5, 0, ""},
		"most likely beside it":   {[]judgedDate{day("2026-12-20", 0.19)}, 5, 0, ""},
		"in doubt":                {[]judgedDate{day("2026-12-20", 0.55)}, 5, 2, "2026-12-20"},
		"most likely asked for":   {[]judgedDate{day("2026-12-20", 0.99)}, 5, 4, "2026-12-20"},
		"surely asked for":        {[]judgedDate{day("2026-12-20", 1)}, 5, 5, "2026-12-20"},
		"one place, in doubt":     {[]judgedDate{day("2026-12-20", 0.99)}, 1, 0, ""},
		"twenty places":           {[]judgedDate{day("2026-12-20", 0.55)}, 20, 11, "2026-12-20"},
		"the likeliest counts":    {[]judgedDate{day("2026-12-20", 0.9), day("2026-12-21", 0.3), day("2026-12-22", 0.05)}, 5, 4, "2026-12-20 2026-12-21"},
		"none judged":             {nil, 5, 0, ""},
	} {
		r := &TemporalResult{Dates: []TemporalDate{{Date: "2026-12-20"}}, judged: c.judged}
		reading, places := r.PeriodReading(c.limit)
		var dates []string
		for _, d := range reading.Periods() {
			dates = append(dates, d.Date)
		}
		if got := strings.Join(dates, " "); places != c.places || got != c.periods {
			t.Errorf("%s: %d places for %q, want %d for %q", name, places, got, c.places, c.periods)
		}
		if len(r.Periods()) != 0 || len(reading.Dates) != 1 {
			t.Errorf("%s: the question's own result has the periods %+v, the reading the dates %+v", name, r.Periods(), reading.Dates)
		}
	}
	var none *TemporalResult
	if reading, places := none.PeriodReading(5); reading.Periods() != nil || places != 0 {
		t.Errorf("no result: %+v, %d places", reading, places)
	}
}
