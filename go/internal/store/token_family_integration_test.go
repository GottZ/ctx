//go:build integration

package store_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// afterStatement runs do once, when the first statement that contains sql has
// answered.
type afterStatement struct {
	sql  string
	do   func()
	once sync.Once
}

type afterStatementKey struct{}

func (a *afterStatement) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, afterStatementKey{}, strings.Contains(d.SQL, a.sql))
}

func (a *afterStatement) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if hit, _ := ctx.Value(afterStatementKey{}).(bool); hit {
		a.once.Do(a.do)
	}
}

// familyFixture logs web sessions in and works on their token families.
type familyFixture struct {
	pool           *pgxpool.Pool
	dsn            string
	key, principal string
}

func newFamilyFixture(t *testing.T) *familyFixture {
	t.Helper()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	f := &familyFixture{pool: pool, dsn: dsn}
	_, f.key = pwPruneTenantKey(t, pool, "token-family", "family")
	if err := pool.QueryRow(context.Background(), `SELECT principal_id::text FROM context_api_keys WHERE id = $1`, f.key).Scan(&f.principal); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *familyFixture) login(ctx context.Context, t *testing.T) (refresh, session string) {
	t.Helper()
	pair, err := store.MintTokenPair(ctx, f.pool, store.OAuthToken{APIKeyID: f.key, PrincipalID: f.principal, Audiences: []string{"a"}, IssuedVia: "login"}, time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	session, err = store.CreateWebSession(ctx, f.pool, pair.AccessToken, f.principal, "csrf", "ua", "")
	if err != nil {
		t.Fatal(err)
	}
	return pair.RefreshToken, session
}

func (f *familyFixture) rotate(ctx context.Context, pool *pgxpool.Pool, refresh, session string) (*store.TokenPair, store.RotateOutcome, error) {
	pair, outcome, _, err := store.RotateWebSession(ctx, pool, refresh, session, time.Hour, 24*time.Hour, 90*24*time.Hour)
	return pair, outcome, err
}

// live counts the unrevoked tokens of the family refresh belongs to.
func (f *familyFixture) live(t *testing.T, refresh string) int {
	t.Helper()
	return countRows(t, f.pool, `SELECT count(*)::int FROM context_access_tokens WHERE revoked_at IS NULL AND refresh_family =
		(SELECT refresh_family FROM context_access_tokens WHERE token_hash = $1)`, store.TokenHash(refresh))
}

// tracedPool is a second pool whose first statement that contains sql runs do
// once it has answered.
func (f *familyFixture) tracedPool(ctx context.Context, t *testing.T, sql string, do func()) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = &afterStatement{sql: sql, do: do}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// The end of a token family (a logout, or the replay of a rotated refresh
// token) beside a rotation of it leaves none of its tokens live, whichever of
// the two comes first: also the two the rotation is about to write.
func TestTheEndOfATokenFamilyBesideItsRotation(t *testing.T) {
	const (
		taken = "RETURNING id, api_key_id, principal_id" // the rotation has taken its token
		gone  = "DELETE FROM context_web_sessions"       // the logout has done its work
	)
	for _, tc := range []struct {
		name string
		end  func(context.Context, *familyFixture, *pgxpool.Pool, string, string) error
	}{
		{"logout", func(ctx context.Context, f *familyFixture, pool *pgxpool.Pool, _, session string) error {
			return store.DestroyWebSession(ctx, pool, session)
		}},
		{"replay", func(ctx context.Context, f *familyFixture, pool *pgxpool.Pool, first, session string) error {
			_, outcome, err := f.rotate(ctx, pool, first, session)
			if err == nil && outcome != store.RotateReuse {
				t.Errorf("the replay: outcome %v, want the theft signal", outcome)
			}
			return err
		}},
	} {
		t.Run(tc.name+" during the rotation", func(t *testing.T) {
			f := newFamilyFixture(t)
			ctx := testdb.HangGuard(t)
			first, session := f.login(ctx, t)
			pair, _, err := f.rotate(ctx, f.pool, first, session)
			if err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			rotator := f.tracedPool(ctx, t, taken, func() {
				go func() { ended <- tc.end(ctx, f, f.pool, first, session) }()
				if !waitLockWaiters(f.pool, 1) {
					t.Error("the end of the family does not wait for the rotation")
				}
			})
			if _, outcome, err := f.rotate(ctx, rotator, pair.RefreshToken, session); err != nil || outcome != store.Rotated {
				t.Errorf("the rotation: %v, %v", outcome, err)
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Errorf("the end of the family: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("the end of the family never came")
			}
			if n := f.live(t, first); n != 0 {
				t.Errorf("%d tokens of the ended family are live", n)
			}
		})
	}
	t.Run("rotation during the logout", func(t *testing.T) {
		f := newFamilyFixture(t)
		ctx := testdb.HangGuard(t)
		refresh, session := f.login(ctx, t)
		type answer struct {
			pair    *store.TokenPair
			outcome store.RotateOutcome
			err     error
		}
		rotated := make(chan answer, 1)
		leaver := f.tracedPool(ctx, t, gone, func() {
			go func() {
				pair, outcome, err := f.rotate(ctx, f.pool, refresh, session)
				rotated <- answer{pair, outcome, err}
			}()
			if !waitLockWaiters(f.pool, 1) {
				t.Error("the rotation does not wait for the logout")
			}
		})
		if err := store.DestroyWebSession(ctx, leaver, session); err != nil {
			t.Errorf("the logout: %v", err)
		}
		select {
		case a := <-rotated:
			if a.err != nil || a.pair != nil || a.outcome == store.Rotated {
				t.Errorf("a rotation after the logout: %+v", a)
			}
		case <-ctx.Done():
			t.Fatal("the rotation never came")
		}
		if n := f.live(t, refresh); n != 0 {
			t.Errorf("%d tokens live after the logout", n)
		}
	})
}

// The rotation of a family, its logout and the token sweep at once. The sweep
// deletes the expired access token and by the cascade the session that points
// at it, so it goes from the token to the session as the rotation does: none of
// the three may hold the session while it waits for a token. A logout that
// found its session leaves nothing of the family live.
func TestRotationLogoutAndSweepAtOnce(t *testing.T) {
	f := newFamilyFixture(t)
	ctx := testdb.HangGuard(t)
	for round := range 40 {
		refresh, session := f.login(ctx, t)
		// Every other browser comes back after more than a week: the sweep is
		// due for its access token, its refresh token still lives.
		due := round%2 == 0
		if due {
			if _, err := f.pool.Exec(ctx, `UPDATE context_access_tokens SET expires_at = now() - interval '8 days'
				WHERE id = (SELECT access_token_id FROM context_web_sessions WHERE id = $1)`, session); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for name, run := range map[string]func() error{
			"rotation": func() error { _, _, err := f.rotate(ctx, f.pool, refresh, session); return err },
			"logout":   func() error { return store.DestroyWebSession(ctx, f.pool, session) },
			"sweep":    func() error { _, err := store.EvictExpiredOAuthTokens(ctx, f.pool); return err },
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := run(); err != nil {
					t.Errorf("round %d: %s: %v", round, name, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if n := f.live(t, refresh); n != 0 && !due {
			t.Errorf("round %d: %d tokens live after the logout", round, n)
		}
	}
}

// passDays lets days go by for every token and session.
func (f *familyFixture) passDays(ctx context.Context, t *testing.T, days int) {
	t.Helper()
	for _, sql := range []string{
		`UPDATE context_access_tokens SET created_at = created_at - make_interval(days => $1),
			expires_at = expires_at - make_interval(days => $1), revoked_at = revoked_at - make_interval(days => $1)`,
		`UPDATE context_web_sessions SET created_at = created_at - make_interval(days => $1)`,
	} {
		if _, err := f.pool.Exec(ctx, sql, days); err != nil {
			t.Fatal(err)
		}
	}
}

// A sign-in ends 90 days after it began, however often it is refreshed and with
// the token sweep beside it. The sweep deletes the first tokens on day 40, and
// the cap still counts from them.
// A release before this one wrote the time of the rotation into created_at. A
// family it rotated counts from the oldest row the sweep has left of it when
// this release rotates it first, and keeps that start.
func TestTheFamilyCapOutlivesTheTokenSweep(t *testing.T) {
	const capDays = 90
	for _, tc := range []struct {
		name     string
		client   bool // an OAuth client instead of a browser
		every    int  // days between two refreshes
		older    int  // the last day the older release rotated on
		from     int  // the day the cap counts from
		signedIn int  // the last day a refresh succeeds
	}{
		{"a browser", false, 5, 0, 0, 85},
		{"a client away for longer than the sweep's grace", true, 20, 0, 0, 80},
		{"an older release while the first tokens are there", false, 5, 20, 0, 85},
		{"an older release until day 15 is the oldest left", false, 5, 45, 15, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFamilyFixture(t)
			ctx := testdb.HangGuard(t)
			token := store.OAuthToken{APIKeyID: f.key, PrincipalID: f.principal, Audiences: []string{"a"}, IssuedVia: "login"}
			if tc.client {
				client, _, err := store.RegisterOAuthClient(ctx, f.pool, store.RegisterOAuthClientSpec{Label: "family"})
				if err != nil {
					t.Fatal(err)
				}
				token.ClientID, token.IssuedVia = client.ClientID, "oauth"
			}
			first, err := store.MintTokenPair(ctx, f.pool, token, time.Hour, 30*24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			rotate := func(refresh string) (*store.TokenPair, store.RotateOutcome, error) {
				return store.RotateRefreshToken(ctx, f.pool, refresh, token.ClientID, time.Hour, 30*24*time.Hour, capDays*24*time.Hour)
			}
			if !tc.client {
				session, err := store.CreateWebSession(ctx, f.pool, first.AccessToken, f.principal, "csrf", "ua", "")
				if err != nil {
					t.Fatal(err)
				}
				rotate = func(refresh string) (*store.TokenPair, store.RotateOutcome, error) {
					pair, outcome, repointed, err := store.RotateWebSession(ctx, f.pool, refresh, session, time.Hour, 30*24*time.Hour, capDays*24*time.Hour)
					if outcome == store.Rotated && !repointed {
						t.Error("the rotation lost its session")
					}
					return pair, outcome, err
				}
			}
			refresh, last, left := first.RefreshToken, 0, time.Duration(0)
			for day := tc.every; day <= 2*capDays; day += tc.every {
				f.passDays(ctx, t, tc.every)
				if _, err := store.EvictExpiredOAuthTokens(ctx, f.pool); err != nil {
					t.Fatal(err)
				}
				pair, outcome, err := rotate(refresh)
				if err != nil {
					t.Fatal(err)
				}
				if outcome != store.Rotated {
					break
				}
				if day <= tc.older {
					if _, err := f.pool.Exec(ctx, `UPDATE context_access_tokens SET created_at = now() WHERE token_hash IN ($1, $2)`,
						store.TokenHash(pair.AccessToken), store.TokenHash(pair.RefreshToken)); err != nil {
						t.Fatal(err)
					}
				}
				refresh, last, left = pair.RefreshToken, day, time.Until(pair.RefreshExpires)
			}
			if last != tc.signedIn {
				t.Errorf("the last refresh that succeeds is on day %d, want day %d", last, tc.signedIn)
			}
			if toCap := time.Duration(tc.from+capDays-last) * 24 * time.Hour; left > toCap+time.Hour {
				t.Errorf("the last refresh token lives for %v, the cap is %v away", left, toCap)
			}
			if n := countRows(t, f.pool, `SELECT count(*)::int FROM context_access_tokens WHERE token_hash = $1`, store.TokenHash(first.RefreshToken)); n != 0 {
				t.Error("the sweep left the first refresh token: the test proves nothing")
			}
		})
	}
}

// Who knows the value of a refresh token and not its client holds nobody up:
// the attempt is a miss that neither waits for the lock of the family nor takes
// it, here while a rotation of the family has it.
func TestAForeignClientTakesNoFamilyLock(t *testing.T) {
	f := newFamilyFixture(t)
	ctx := testdb.HangGuard(t)
	client, _, err := store.RegisterOAuthClient(ctx, f.pool, store.RegisterOAuthClientSpec{Label: "family", RedirectURIs: []string{"https://client.example/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, owner, presented string }{
		{"another client", client.ClientID, "ctx_other"},
		{"no client", client.ClientID, ""},
		{"a client for a login's token", "", client.ClientID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair, err := store.MintTokenPair(ctx, f.pool, store.OAuthToken{APIKeyID: f.key, PrincipalID: f.principal, ClientID: tc.owner, Audiences: []string{"a"}, IssuedVia: "oauth"}, time.Hour, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			foreign, held := make(chan struct{}), false
			holder := f.tracedPool(ctx, t, "pg_advisory_xact_lock", func() {
				held = true
				go func() {
					defer close(foreign)
					if p, outcome, err := store.RotateRefreshToken(ctx, f.pool, pair.RefreshToken, tc.presented, time.Hour, 24*time.Hour, 90*24*time.Hour); p != nil || outcome != store.RotateMiss || err != nil {
						t.Errorf("the foreign client: %v, %v, %v", p, outcome, err)
					}
				}()
				for {
					select {
					case <-foreign:
						return
					case <-ctx.Done():
						t.Error("the foreign client never came")
						return
					case <-time.After(5 * time.Millisecond):
					}
					if countRows(t, f.pool, `SELECT count(*)::int FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
						AND classid = hashtext('ctx:token-family')::oid`) > 0 {
						t.Error("the foreign client waits for the lock of the family")
						return
					}
				}
			})
			if _, outcome, err := store.RotateRefreshToken(ctx, holder, pair.RefreshToken, tc.owner, time.Hour, 24*time.Hour, 90*24*time.Hour); err != nil || outcome != store.Rotated {
				t.Errorf("the rotation: %v, %v", outcome, err)
			}
			if !held {
				t.Fatal("the rotation took no lock of its family")
			}
			<-foreign
		})
	}
}
