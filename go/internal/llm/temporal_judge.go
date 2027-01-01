package llm

import (
	"context"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TemporalJudge asks the model about the time of a question (issue #980), one
// letter per call, read off the probabilities of its token. What it asks stands
// in the files of its prompts; every call goes the way of ask.
type TemporalJudge struct {
	DB         *pgxpool.Pool
	Pool       *backends.Pool
	Quota      *backends.QuotaAccountant
	QuotaScope string // the caller's home scope
	APIKeyID   string
	// WindowFallback is the window of a row that declares none.
	WindowFallback int
	Adm            Admission
}

// judgedYes is the letter that says yes. In every prompt of a TemporalJudge B
// says no and C that it cannot be told.
const judgedYes = "A"

var judgedLabels = []string{judgedYes, "B", "C"}

// ask makes the call over the chain of the other two calls that send the
// question (translate) and reads the letter. The error is that of the wire or
// the admission, a timeout, or an answer that is none of the letters: no
// judgement, which the callers take for no.
func (j TemporalJudge) ask(ctx context.Context, call ChainCall) (Decision, error) {
	call.Pool, call.Role, call.DefTimeout = j.Pool, backends.RoleTranslate, TemporalTimeout
	call.Opts = DecideOptions()
	call.APIKeyID, call.Quota, call.QuotaScope = j.APIKeyID, j.Quota, j.QuotaScope
	resp, err := call.Do(ctx, j.DB, j.Adm)
	if err != nil {
		return Decision{}, err
	}
	return Decide(resp, judgedLabels)
}
