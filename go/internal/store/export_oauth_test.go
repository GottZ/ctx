package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// FamilyStartSQL and SessionStartSQL are the reads of the start of a sign-in.
const (
	FamilyStartSQL  = familyStartSQL + `($1::uuid, $2::uuid)`
	SessionStartSQL = sessionStartSQL
)

// MintAccessToken is mintAccessToken in a transaction of its own.
func MintAccessToken(ctx context.Context, pool *pgxpool.Pool, t OAuthToken, accessTTL time.Duration) (pair *TokenPair, err error) {
	err = pgxdb.Write(ctx, pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
		pair, err = mintAccessToken(ctx, tx, t, accessTTL)
		return err
	})
	return pair, err
}

// RepointWebSession is repointWebSession in a transaction of its own.
func RepointWebSession(ctx context.Context, pool *pgxpool.Pool, sessionID, newAccessToken string) (ok bool, err error) {
	err = pgxdb.Write(ctx, pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
		ok, err = repointWebSession(ctx, tx, sessionID, newAccessToken)
		return err
	})
	return ok, err
}
