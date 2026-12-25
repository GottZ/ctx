package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Opaque-token prefixes (099, design 03 §3): the prefix is what makes a token
// distinguishable from a raw (pure-hex) api key at the middleware entrance —
// api keys never carry one (api_keys.go hex.EncodeToString), so the branch in
// resolveCredential is collision-free by construction.
const (
	// AccessTokenPrefix marks opaque access tokens (valid at /mcp).
	AccessTokenPrefix = "ctxt_"
	// RefreshTokenPrefix marks refresh tokens (NEVER valid at /mcp; minted
	// from S4 on, the constant exists so the middleware can reject the class
	// explicitly instead of falling through to the raw-key path).
	RefreshTokenPrefix = "ctxr_"
)

// OAuthToken is the mint input for one token family (099, waves S3/S4). The
// rows carry the INV-A single-key selector (APIKeyID) + the person anchor
// (PrincipalID) — never a key set. Scope stays advisory (INV-B: authorisation
// is always the full key scope via ctx_auth_by_id, design 03 §5). Lifetimes
// are passed per mint (E-TTL config values), not carried here.
type OAuthToken struct {
	APIKeyID    string
	PrincipalID string
	ClientID    string   // "" → NULL
	Audiences   []string // RFC 8707; always contains the ctx-MCP resource
	Scope       string   // "" → NULL
	IssuedVia   string   // 'oauth' | 'login'
}

// TokenHash is the DB lookup form of an opaque token — the plaintext never
// reaches the DB (design 03 §3). Hashed over the FULL presented string
// including the ctxt_/ctxr_ prefix.
func TokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// liveClientPredicate is the context_access_tokens row filter "the token's
// OAuth client is still active" (GHSA 2026-10-31 §9c): login tokens
// (client_id NULL) always pass; an OAuth token passes only while its
// context_oauth_clients row exists with active = true. DeleteOAuthClient
// revokes a client's tokens in its own transaction; this predicate is the
// read-side guarantee for rows that predate that (a client deactivated by
// an older binary, or by hand in psql).
const liveClientPredicate = `(context_access_tokens.client_id IS NULL OR EXISTS (
		      SELECT 1 FROM context_oauth_clients c
		       WHERE c.client_id = context_access_tokens.client_id AND c.active = true))`

// LookupAccessToken resolves a presented ctxt_ token to its INV-A single-key
// selector. Fail-closed by predicate: unknown hash, wrong type, revoked,
// expired, bound to an inactive/unknown OAuth client (liveClientPredicate)
// — and, when requiredAudience is non-empty, a row whose audiences do NOT
// contain it (RFC 8707 membership check at /mcp, S5/W03-6) — are all the
// same miss ("", false, nil); the caller answers 401 without an oracle.
// An empty requiredAudience skips the audience gate: without a configured
// canonical issuer there is no trustworthy expected value (rows were minted
// with an r.Host-derived audience), and inventing one would 401 every
// legitimate token. The key/principal gates themselves live downstream in
// ctx_auth_by_id (one gate location, design 03 §4).
func LookupAccessToken(ctx context.Context, pool *pgxpool.Pool, token, requiredAudience string) (apiKeyID string, ok bool, err error) {
	err = pool.QueryRow(ctx,
		`SELECT api_key_id
		   FROM context_access_tokens
		  WHERE token_hash = $1
		    AND token_type = 'access'
		    AND revoked_at IS NULL
		    AND expires_at > now()
		    AND ($2 = '' OR $2 = ANY(audiences))
		    AND `+liveClientPredicate,
		TokenHash(token), requiredAudience,
	).Scan(&apiKeyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("oauth tokens: lookup: %w", err)
	}
	return apiKeyID, true, nil
}

// newOpaqueToken generates one prefixed opaque token (32B crypto/rand hex).
func newOpaqueToken(prefix string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("oauth tokens: rand: %w", err)
	}
	return prefix + hex.EncodeToString(raw), nil
}

// TokenPair is the /token response substance of one mint or rotation (S4):
// a fresh access token plus the refresh token that continues its family.
// AccessTTL is the NOMINAL lifetime for the wire's expires_in (RFC 6749
// §5.1) — deriving it from AccessExpires-now would answer 3599 for a 1h
// token depending on scheduling.
type TokenPair struct {
	AccessToken    string
	RefreshToken   string
	AccessTTL      time.Duration
	AccessExpires  time.Time
	RefreshExpires time.Time
}

// RotateOutcome classifies a rotation attempt (S4, design 03 §4). Only Rotated
// carries a pair; everything else answers invalid_grant upstream — with NO
// distinction on the wire (no oracle for which check failed).
type RotateOutcome int

const (
	// RotateMiss — unknown, expired, wrong-client or capped-out refresh:
	// no theft signal, no side effect beyond a capped family's hygiene revoke.
	RotateMiss RotateOutcome = iota
	// RotateReuse — the presented refresh was ALREADY rotated/revoked: the
	// theft signal. The whole family is revoked as the detection response.
	RotateReuse
	// Rotated — success; the old refresh is dead, the pair is fresh.
	Rotated
)

// MintTokenPair mints the access+refresh row pair of one NEW token family
// (authorization_code grant at /token, or Achse 05 login): two rows, one
// fresh refresh_family, refresh parent_id NULL (the family anchor). Both
// rows share the INV-A single-key selector and all issuance attributes.
// The family absolute cap (E-TTL 90d) is measured from the created_at of these
// rows — RotateRefreshToken hands it on and enforces it on every rotation.
//
// It is for a sign-in: somebody has just shown a credential. New tokens for a
// session that already exists come from MintSessionTokenPair or a rotation,
// which keep the start of its sign-in.
func MintTokenPair(ctx context.Context, pool *pgxpool.Pool, t OAuthToken, accessTTL, refreshTTL time.Duration) (*TokenPair, error) {
	var pair *TokenPair
	if err := pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "oauth tokens: begin mint pair", Commit: "oauth tokens: commit mint pair"},
		func(tx pgx.Tx) error {
			var err error
			pair, err = mintTokenPair(ctx, tx, t, accessTTL, refreshTTL, nil)
			return err
		}); err != nil {
		return nil, err
	}
	return pair, nil
}

// familyStartSQL, completed by a family and its key, reads when the sign-in of a
// token family began: the oldest created_at and not the presented row's, as a
// release that did not hand the start on may have written that one, with older
// rows still there.
//
// All rows of a family have the key it was minted for, and tokens have an index
// on the key. The index on the family holds the refresh rows only, and the
// oldest row left may be an access token.
const familyStartSQL = `SELECT min(created_at) FROM context_access_tokens WHERE (refresh_family, api_key_id) = `

// sessionStartSQL reads when the sign-in of web session $1 began.
const sessionStartSQL = `SELECT (` + familyStartSQL + `(ws.refresh_family, t.api_key_id))
	  FROM context_web_sessions ws
	  JOIN context_access_tokens t ON t.id = ws.access_token_id
	 WHERE ws.id = $1`

// MintSessionTokenPair mints a pair of a NEW token family for the sign-in that
// web session sessionID belongs to: its user chose a key, and showed no
// credential for it. So the pair carries the start of that sign-in, and the
// family cap (capAge) counts on from there. ok is false, and nothing is
// written, when the sign-in is over: the cap is reached, or the session is gone.
func MintSessionTokenPair(ctx context.Context, pool *pgxpool.Pool, sessionID string, t OAuthToken, accessTTL, refreshTTL, capAge time.Duration) (pair *TokenPair, ok bool, err error) {
	err = pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "oauth tokens: begin mint session pair", Commit: "oauth tokens: commit mint session pair"},
		func(tx pgx.Tx) error {
			var start time.Time
			err := tx.QueryRow(ctx, sessionStartSQL, sessionID).Scan(&start)
			if errors.Is(err, pgx.ErrNoRows) {
				return pgxdb.ErrRollback
			}
			if err != nil {
				return fmt.Errorf("oauth tokens: session start: %w", err)
			}
			left := capAge - time.Since(start)
			if left <= 0 {
				return pgxdb.ErrRollback
			}
			pair, err = mintTokenPair(ctx, tx, t, accessTTL, min(refreshTTL, left), &start)
			return err
		})
	if errors.Is(err, pgxdb.ErrRollback) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return pair, true, nil
}

// mintTokenPair is MintTokenPair in the caller's transaction. start is when the
// sign-in began, nil for one that begins now.
func mintTokenPair(ctx context.Context, tx pgx.Tx, t OAuthToken, accessTTL, refreshTTL time.Duration, start *time.Time) (*TokenPair, error) {
	access, err := newOpaqueToken(AccessTokenPrefix)
	if err != nil {
		return nil, err
	}
	refresh, err := newOpaqueToken(RefreshTokenPrefix)
	if err != nil {
		return nil, err
	}
	family := uuid.NewString()
	now := time.Now()
	pair := &TokenPair{
		AccessToken:    access,
		RefreshToken:   refresh,
		AccessTTL:      accessTTL,
		AccessExpires:  now.Add(accessTTL),
		RefreshExpires: now.Add(refreshTTL),
	}

	var clientID, scope any
	if t.ClientID != "" {
		clientID = t.ClientID
	}
	if t.Scope != "" {
		scope = t.Scope
	}
	for _, row := range []struct {
		hash, typ string
		expires   time.Time
	}{
		{TokenHash(access), "access", pair.AccessExpires},
		{TokenHash(refresh), "refresh", pair.RefreshExpires},
	} {
		if _, err := tx.Exec(ctx,
			`INSERT INTO context_access_tokens
			     (token_hash, token_type, api_key_id, principal_id, client_id, audiences, scope, refresh_family, issued_via, expires_at, created_at)
			 VALUES ($1, $2, $3::uuid, $4::uuid, $5, $6, $7, $8::uuid, $9, $10, COALESCE($11::timestamptz, now()))`,
			row.hash, row.typ, t.APIKeyID, t.PrincipalID, clientID, t.Audiences, scope, family, t.IssuedVia, row.expires, start,
		); err != nil {
			return nil, fmt.Errorf("oauth tokens: mint pair (%s): %w", row.typ, err)
		}
	}
	return pair, nil
}

// mintAccessToken mints a lone access row — no refresh token, no family
// (refresh_family NULL): the authorization_code grant for a client whose
// registered grant_types lack refresh_token (RFC 7591 §2 grant_types is the
// contract; RFC 6749 §5.1 makes refresh_token OPTIONAL in the response). The
// returned pair carries an empty RefreshToken. Revocation stays the same as
// for pair rows: key soft-revoke and principal deactivation gate it in
// ctx_auth_by_id, expiry bounds it.
func mintAccessToken(ctx context.Context, tx pgx.Tx, t OAuthToken, accessTTL time.Duration) (*TokenPair, error) {
	access, err := newOpaqueToken(AccessTokenPrefix)
	if err != nil {
		return nil, err
	}
	pair := &TokenPair{
		AccessToken:   access,
		AccessTTL:     accessTTL,
		AccessExpires: time.Now().Add(accessTTL),
	}
	var clientID, scope any
	if t.ClientID != "" {
		clientID = t.ClientID
	}
	if t.Scope != "" {
		scope = t.Scope
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO context_access_tokens
		     (token_hash, token_type, api_key_id, principal_id, client_id, audiences, scope, issued_via, expires_at)
		 VALUES ($1, 'access', $2::uuid, $3::uuid, $4, $5, $6, $7, $8)`,
		TokenHash(access), t.APIKeyID, t.PrincipalID, clientID, t.Audiences, scope, t.IssuedVia, pair.AccessExpires,
	); err != nil {
		return nil, fmt.Errorf("oauth tokens: mint access: %w", err)
	}
	return pair, nil
}

// RotateRefreshToken performs one refresh_token grant (S4, design 03 §4):
// atomic take of the presented refresh, reuse detection with family revoke,
// and the mint of the successor pair — all inside one transaction.
//
// The take predicate carries the client binding (client_id must equal the
// row's — OAuth 2.1 §6 refresh binding, analogous to the S2 code binding):
// a wrong-client presentation is a plain miss WITHOUT side effects, so a
// third party who only sniffed the token value cannot revoke the victim's
// family by spraying client_ids (no oracle, no DoS). Reuse detection fires
// on a hash+client match whose row is already rotated/revoked — that IS the
// theft signal (either the thief re-used it after the victim rotated, or
// the victim re-used it after the thief did; indistinguishable, so the
// family dies either way and the human re-authorizes).
//
// The family absolute cap (E-TTL, capAge from the start of the family) bounds
// how long rolling rotation can keep a family alive: a capped-out family is
// revoked (hygiene) and the attempt is a miss. Every rotated row carries the
// start of its family in created_at (when it was written is in its id, a
// uuidv7), so the token that is presented knows it: no other row of the family
// has to outlive the sweep (EvictExpiredOAuthTokens), which deletes the first
// ones long before the cap.
//
// Both revokes stand once they are decided, whether or not the client waits
// for the answer (refusalContext), and they leave no token of a rotation
// beside them live (lockFamilySQL).
func RotateRefreshToken(ctx context.Context, pool *pgxpool.Pool, presented, clientID string, accessTTL, refreshTTL, capAge time.Duration) (*TokenPair, RotateOutcome, error) {
	return rotateRefreshToken(ctx, pool, presented, clientID, accessTTL, refreshTTL, capAge, nil)
}

// RotateWebSession is RotateRefreshToken for the refresh cookie of a web
// session (a login's token, which has no client) and repoints the session onto
// the new access token in the same transaction (repointWebSession). In one of
// its own, a client that left between the two had spent its refresh token with
// the session still on the old one, and its next refresh looked like a theft
// and revoked the family. repointed is false for a session of another family
// or none; the rotation stands then, as it always did.
func RotateWebSession(ctx context.Context, pool *pgxpool.Pool, presented, sessionID string, accessTTL, refreshTTL, capAge time.Duration) (pair *TokenPair, outcome RotateOutcome, repointed bool, err error) {
	pair, outcome, err = rotateRefreshToken(ctx, pool, presented, "", accessTTL, refreshTTL, capAge, func(tx pgx.Tx, pair *TokenPair) error {
		var err error
		repointed, err = repointWebSession(ctx, tx, sessionID, pair.AccessToken)
		return err
	})
	return pair, outcome, repointed, err
}

// lockFamilySQL, completed by the row that names the family, lets one
// transaction at a time work on a token family: a rotation, which writes the
// next pair, and what ends the family (a logout, the revoke for a replayed
// refresh token). A revoke updates the rows that were committed when its
// statement began. Beside a rotation it waited for the token that one had
// taken, and the pair written meanwhile stayed live.
//
// It is an advisory lock and not the lock of the session's row: rows are locked
// from the token to the session, by a rotation (take, repoint) and by every
// delete of a token (the sweep, a key's or a tenant's, through the cascade),
// and a logout that held the session and waited for a token would close a lock
// cycle with them. It is taken before any row, so its holder never waits for
// one who waits for it, and in a statement of its own, so the next one sees
// what the holder before committed.
//
// The sweep (EvictExpiredOAuthTokens) works on many families and takes the lock
// of none, so what holds one can still meet a deadlock with it. Its transaction
// is rolled back whole then and runs once more, if the client still waits for
// it: rotateRefreshToken, DestroyWebSession.
const lockFamilySQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:token-family'), hashtext(refresh_family::text)) FROM `

// rotateRefreshToken is RotateRefreshToken; then, when set, is the last step of
// the transaction of a successful rotation.
func rotateRefreshToken(ctx context.Context, pool *pgxpool.Pool, presented, clientID string, accessTTL, refreshTTL, capAge time.Duration, then func(pgx.Tx, *TokenPair) error) (*TokenPair, RotateOutcome, error) {
	pair, outcome, err := rotateRefreshTokenOnce(ctx, pool, presented, clientID, accessTTL, refreshTTL, capAge, then)
	if pgxdb.SerializationConflict(err) { // beside the sweep, see lockFamilySQL
		return rotateRefreshTokenOnce(ctx, pool, presented, clientID, accessTTL, refreshTTL, capAge, then)
	}
	return pair, outcome, err
}

func rotateRefreshTokenOnce(ctx context.Context, pool *pgxpool.Pool, presented, clientID string, accessTTL, refreshTTL, capAge time.Duration, then func(pgx.Tx, *TokenPair) error) (*TokenPair, RotateOutcome, error) {
	var (
		pair    *TokenPair
		outcome = RotateMiss
	)
	if err := pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "oauth tokens: begin rotate", Commit: "oauth tokens: commit rotate"},
		func(tx pgx.Tx) error {
			var presentedClient any
			if clientID != "" {
				presentedClient = clientID
			}

			// With the client binding of the take: who only knows the token's
			// value holds nobody up.
			if _, err := tx.Exec(ctx, lockFamilySQL+`context_access_tokens
				  WHERE token_hash = $1
				    AND token_type = 'refresh'
				    AND client_id IS NOT DISTINCT FROM $2`,
				TokenHash(presented), presentedClient); err != nil {
				return fmt.Errorf("oauth tokens: lock family: %w", err)
			}

			// Atomic take: of two racing rotations exactly one gets the row. The
			// client binding sits IN the predicate (see doc above).
			var (
				oldID, apiKeyID, principalID, family string
				rowClient, scope                     *string
				audiences                            []string
				issuedVia                            string
			)
			err := tx.QueryRow(ctx,
				`UPDATE context_access_tokens
				    SET revoked_at = now()
				  WHERE token_hash = $1
				    AND token_type = 'refresh'
				    AND client_id IS NOT DISTINCT FROM $2
				    AND revoked_at IS NULL
				    AND expires_at > now()
				    AND `+liveClientPredicate+`
				 RETURNING id, api_key_id, principal_id, client_id, audiences, scope, refresh_family, issued_via`,
				TokenHash(presented), presentedClient,
			).Scan(&oldID, &apiKeyID, &principalID, &rowClient, &audiences, &scope, &family, &issuedVia)
			if errors.Is(err, pgx.ErrNoRows) {
				// No live take — distinguish theft (already rotated/revoked) from a
				// plain miss. The reuse probe carries the SAME client binding.
				var reuseFamily string
				err = tx.QueryRow(ctx,
					`SELECT refresh_family
					   FROM context_access_tokens
					  WHERE token_hash = $1
					    AND token_type = 'refresh'
					    AND client_id IS NOT DISTINCT FROM $2
					    AND revoked_at IS NOT NULL`,
					TokenHash(presented), presentedClient,
				).Scan(&reuseFamily)
				if errors.Is(err, pgx.ErrNoRows) {
					// (nil, RotateMiss, nil) before any commit — pgxdb.ErrRollback
					// keeps that miss a rollback, and outcome stays RotateMiss.
					return pgxdb.ErrRollback
				}
				if err != nil {
					return fmt.Errorf("oauth tokens: reuse probe: %w", err)
				}
				rctx, cancel := refusalContext(ctx)
				defer cancel()
				if _, err := tx.Exec(rctx,
					`UPDATE context_access_tokens SET revoked_at = now()
					  WHERE refresh_family = $1::uuid AND revoked_at IS NULL`, reuseFamily); err != nil {
					return fmt.Errorf("oauth tokens: family revoke: %w", err)
				}
				// The reuse exit commits HERE: its commit failure carries its own
				// wording, which one Stages pair cannot hold beside the tail
				// commit's. errTxCommitted stops the helper committing again.
				if cerr := tx.Commit(rctx); cerr != nil {
					return fmt.Errorf("oauth tokens: commit family revoke: %w", cerr)
				}
				outcome = RotateReuse
				return errTxCommitted
			}
			if err != nil {
				return fmt.Errorf("oauth tokens: take refresh: %w", err)
			}

			// Family absolute cap (E-TTL 90d).
			var familyStart time.Time
			if err := tx.QueryRow(ctx, familyStartSQL+`($1::uuid, $2::uuid)`, family, apiKeyID).Scan(&familyStart); err != nil {
				return fmt.Errorf("oauth tokens: family anchor: %w", err)
			}
			capEnd := familyStart.Add(capAge)
			if !time.Now().Before(capEnd) {
				rctx, cancel := refusalContext(ctx)
				defer cancel()
				if _, err := tx.Exec(rctx,
					`UPDATE context_access_tokens SET revoked_at = now()
					  WHERE refresh_family = $1::uuid AND revoked_at IS NULL`, family); err != nil {
					return fmt.Errorf("oauth tokens: cap revoke: %w", err)
				}
				// Same shape as the reuse exit: own commit wording, own stop.
				if cerr := tx.Commit(rctx); cerr != nil {
					return fmt.Errorf("oauth tokens: commit cap revoke: %w", cerr)
				}
				return errTxCommitted // capped out — re-authorize; no theft signal
			}

			access, err := newOpaqueToken(AccessTokenPrefix)
			if err != nil {
				return err
			}
			refresh, err := newOpaqueToken(RefreshTokenPrefix)
			if err != nil {
				return err
			}
			now := time.Now()
			refreshExpires := now.Add(refreshTTL)
			if refreshExpires.After(capEnd) {
				refreshExpires = capEnd // rolling TTL never outlives the family cap
			}
			pair = &TokenPair{
				AccessToken:    access,
				RefreshToken:   refresh,
				AccessTTL:      accessTTL,
				AccessExpires:  now.Add(accessTTL),
				RefreshExpires: refreshExpires,
			}
			var scopeVal, clientVal any
			if rowClient != nil {
				clientVal = *rowClient
			}
			if scope != nil {
				scopeVal = *scope
			}
			for _, row := range []struct {
				hash, typ string
				expires   time.Time
			}{
				{TokenHash(access), "access", pair.AccessExpires},
				{TokenHash(refresh), "refresh", pair.RefreshExpires},
			} {
				if _, err := tx.Exec(ctx,
					`INSERT INTO context_access_tokens
					     (token_hash, token_type, api_key_id, principal_id, client_id, audiences, scope, refresh_family, parent_id, issued_via, expires_at, created_at)
					 VALUES ($1, $2, $3::uuid, $4::uuid, $5, $6, $7, $8::uuid, $9::uuid, $10, $11, $12)`,
					row.hash, row.typ, apiKeyID, principalID, clientVal, audiences, scopeVal, family, oldID, issuedVia, row.expires, familyStart,
				); err != nil {
					return fmt.Errorf("oauth tokens: mint rotated (%s): %w", row.typ, err)
				}
			}
			outcome = Rotated
			if then != nil {
				return then(tx, pair)
			}
			return nil
		}); err != nil && !errors.Is(err, pgxdb.ErrRollback) && !errors.Is(err, errTxCommitted) {
		return nil, RotateMiss, err
	}
	return pair, outcome, nil
}

// EvictExpiredOAuthTokens deletes token rows 7 days past expiry (scheduler
// janitor tick, design 03 §4 GC). Correctness never depends on this sweep —
// LookupAccessToken's expires_at predicate rejects stale tokens regardless,
// and the family cap does not count from a row that is gone (RotateRefreshToken).
// The long grace deliberately keeps expired/revoked REFRESH rows around:
// S4's reuse-detection (replayed rotated refresh → family revoke) needs the
// rotated row to still exist as evidence; S4 revisits the retention split.
func EvictExpiredOAuthTokens(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	tag, err := pool.Exec(ctx,
		`DELETE FROM context_access_tokens WHERE expires_at < now() - interval '7 days'`)
	if err != nil {
		return 0, fmt.Errorf("oauth tokens: evict: %w", err)
	}
	return tag.RowsAffected(), nil
}
