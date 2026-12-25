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
