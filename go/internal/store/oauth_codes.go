package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// OAuthCode is one pending authorization code (098, design 03 §3 / wave S1).
// The row carries the INV-A single-key selector (APIKeyID) + the person
// anchor (PrincipalID) — never a key set and never the plaintext key; the
// code itself is stored only as its SHA-256 (code_hash). The S1-transitional
// sealed-key blob is gone since S3 (099 dropped the column): /token mints an
// opaque token from api_key_id and never needs the plaintext key again.
type OAuthCode struct {
	APIKeyID      string
	PrincipalID   string
	ClientID      string // "" → NULL (client_id becomes mandatory in S2/W03-2)
	RedirectURI   string
	CodeChallenge string
	Resource      string // "" → NULL; only ever the VALIDATED canonical MCP resource (S5/W03-6), never raw client input
	ExpiresAt     time.Time
}

// PutOAuthCode persists one pending authorization code under its SHA-256
// (the plaintext code never reaches the DB). scope stays NULL (INV-B: no
// token scope model — authorisation is the full key scope).
func PutOAuthCode(ctx context.Context, pool *pgxpool.Pool, codeHash string, c OAuthCode) error {
	var clientID, resource any // "" must become NULL, not the empty string
	if c.ClientID != "" {
		clientID = c.ClientID
	}
	if c.Resource != "" {
		resource = c.Resource
	}
	_, err := pool.Exec(ctx,
		`INSERT INTO context_oauth_codes
		     (code_hash, api_key_id, principal_id, client_id, redirect_uri, code_challenge, resource, expires_at)
		 VALUES ($1, $2::uuid, $3::uuid, $4, $5, $6, $7, $8)`,
		codeHash, c.APIKeyID, c.PrincipalID, clientID, c.RedirectURI, c.CodeChallenge, resource, c.ExpiresAt,
	)
	if err != nil {
		return fmt.Errorf("oauth codes: put: %w", err)
	}
	return nil
}

// RedeemOAuthCode is one authorization_code grant: it takes the code and mints
// the token that grant answers for it, in one transaction, so a code is spent
// for its token or for a refusal and for nothing else. Before, the take
// committed on its own, and a client that left before the mint had to send its
// user through the authorization again.
//
// grant decides on the taken row (nil: unknown or already taken). Its error is
// returned unchanged and the code stays taken: a wrong verifier must not leave
// the code for another try, nor when its client leaves before the COMMIT
// (refusalContext). A grant whose client leaves before the COMMIT is undone.
func RedeemOAuthCode(ctx context.Context, pool *pgxpool.Pool, codeHash string, withRefresh bool, accessTTL, refreshTTL time.Duration, grant func(*OAuthCode) (OAuthToken, error)) (*TokenPair, error) {
	var pair *TokenPair
	var refused error
	if err := pgxdb.Write(ctx, pool, pgxdb.At("oauth codes: redeem"), func(tx pgx.Tx) error {
		code, err := takeOAuthCode(ctx, tx, codeHash)
		if err != nil {
			return err
		}
		tok, err := grant(code)
		if err != nil {
			refused = err
			rctx, cancel := refusalContext(ctx)
			defer cancel()
			if cerr := tx.Commit(rctx); cerr != nil {
				return fmt.Errorf("oauth codes: redeem: commit refusal: %w", cerr)
			}
			return errTxCommitted
		}
		if withRefresh {
			pair, err = mintTokenPair(ctx, tx, tok, accessTTL, refreshTTL, nil)
		} else {
			pair, err = mintAccessToken(ctx, tx, tok, accessTTL)
		}
		return err
	}); err != nil && !errors.Is(err, errTxCommitted) {
		return nil, err
	}
	return pair, refused
}

// takeOAuthCode atomically consumes the code row (single use): DELETE …
// RETURNING guarantees that of two racing /token calls exactly one gets the
// row — the in-memory map's HA gap, closed (design 03 §5); the second waits
// for the first one's transaction. A miss returns
// (nil, nil). Expiry is checked by the CALLER against ExpiresAt (the row is
// gone either way — a replayed expired code stays a miss).
//
// The code's key is read FOR KEY SHARE before the code is locked: the mint
// after it needs that lock, and a tenant-delete takes the two in this order
// (the key row, then by the cascade its codes). A key that is gone has no code.
func takeOAuthCode(ctx context.Context, tx pgx.Tx, codeHash string) (*OAuthCode, error) {
	var (
		c                  OAuthCode
		clientID, resource *string
	)
	err := tx.QueryRow(ctx,
		`DELETE FROM context_oauth_codes
		  WHERE code_hash = $1
		    AND api_key_id = (SELECT k.id FROM context_api_keys k
		                       WHERE k.id = (SELECT c.api_key_id FROM context_oauth_codes c WHERE c.code_hash = $1)
		                         FOR KEY SHARE)
		 RETURNING api_key_id, principal_id, client_id, redirect_uri, code_challenge, resource, expires_at`,
		codeHash,
	).Scan(&c.APIKeyID, &c.PrincipalID, &clientID, &c.RedirectURI, &c.CodeChallenge, &resource, &c.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // unknown or already consumed — the caller answers invalid_grant
	}
	if err != nil {
		return nil, fmt.Errorf("oauth codes: take: %w", err)
	}
	if clientID != nil {
		c.ClientID = *clientID
	}
	if resource != nil {
		c.Resource = *resource
	}
	return &c, nil
}

// EvictExpiredOAuthCodes deletes codes past their expiry plus a grace hour
// (scheduler janitor tick, design 03 §4 GC). The grace keeps very recent
// expiries around for debugging; correctness never depends on this sweep —
// the expiry check of the grant rejects stale codes regardless.
func EvictExpiredOAuthCodes(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	tag, err := pool.Exec(ctx,
		`DELETE FROM context_oauth_codes WHERE expires_at < now() - interval '1 hour'`)
	if err != nil {
		return 0, fmt.Errorf("oauth codes: evict: %w", err)
	}
	return tag.RowsAffected(), nil
}
