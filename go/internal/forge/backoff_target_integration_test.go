//go:build integration

// The backoff of a sync is the forge's it ran against (issue #509).
//
//	go test -tags=integration ./internal/forge/ -run TestABackoffIsOfTheForgeTheRunWentTo -count=1 -v
package forge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// limitedListing runs meanwhile and answers the issue listing with a rate limit.
type limitedListing struct {
	Forge
	meanwhile func()
}

func (f limitedListing) ListIssuesSince(context.Context, RepoRef, time.Time, string) (IssuePage, error) {
	f.meanwhile()
	return IssuePage{}, &RateLimitError{Message: "github rate limit", RetryAfter: 2 * time.Hour}
}

func TestABackoffIsOfTheForgeTheRunWentTo(t *testing.T) {
	name := "renamed here"
	for _, tc := range []struct {
		name    string
		patch   func(e i491Env, setToken func(string) error) error
		backoff bool
	}{
		{"nothing changed", func(i491Env, func(string) error) error { return nil }, true},
		{"the project got another name", func(e i491Env, _ func(string) error) error {
			_, _, err := store.UpdateProject(context.Background(), e.pool, e.proj.ID, &name, nil, "")
			return err
		}, true},
		{"forge names another repository", func(e i491Env, _ func(string) error) error {
			_, _, err := store.UpdateProject(context.Background(), e.pool, e.proj.ID, nil, []byte(`{"kind":"github","owner":"o","repo":"r2","api_base":"https://ghe.example.com"}`), "")
			return err
		}, false},
		// The token the run was limited with is another one's wait (issue #839).
		{"the project got another token", func(_ i491Env, setToken func(string) error) error { return setToken("another token") }, false},
		{"a project without a token got one", func(_ i491Env, setToken func(string) error) error { return setToken("a first token") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, m := notTakenEnv(t, "pot")
			// As the API sets it: a later token has the same name.
			setToken := func(token string) error {
				proj, err := store.GetProjectByID(context.Background(), e.pool, e.proj.ID)
				if err != nil {
					return err
				}
				return m.SetToken(context.Background(), *proj, token)
			}
			if err := setToken("token"); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(tc.name, "without a token") {
				if _, err := e.pool.Exec(context.Background(), `UPDATE context_projects SET token_secret = NULL WHERE id = $1::uuid`, e.proj.ID); err != nil {
					t.Fatal(err)
				}
			}
			inner := m.newForge
			m.newForge = func(token string) Forge {
				return limitedListing{inner(token), func() {
					if err := tc.patch(e, setToken); err != nil {
						t.Errorf("the PATCH: %v", err)
					}
				}}
			}
			st, err := e.i509RunOn(m)
			n, until, last := e.i474Backoff(t)
			if err == nil || !st.Aborted || last != "rate limited" {
				t.Errorf("the run: %+v %v, last_error %q", st, err, last)
			}
			if (until != nil) != tc.backoff || (n == 1) != tc.backoff || st.BackoffSet != tc.backoff {
				t.Errorf("the project waits until %v (backoff_n %d, the run says %v), want a backoff: %v", until, n, st.BackoffSet, tc.backoff)
			}
			if until != nil && time.Until(*until) < time.Hour {
				t.Errorf("the backoff ends at %v, want the two hours the forge named", until)
			}
		})
	}
}
