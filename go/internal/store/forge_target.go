package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ForgeDefaultAPIBase is the API base the forge client sends to when a
// project's forge config names none.
const ForgeDefaultAPIBase = "https://api.github.com"

// ErrForgeTargetChanged: the project's forge config names another target
// than the one the caller read (LockForgeTarget).
var ErrForgeTargetChanged = errors.New("the project's forge config changed since it was read")

// forgeTarget answers what a forge token set for c is sent to and used on,
// in one normal form. A token belongs to the target it was set for:
//
//   - the API base as the client addresses it (forge.apiBase: the string
//     without trailing slashes, the API path appended): the scheme, the host
//     in lower case, the port (the scheme's default when none is named) and
//     the path without trailing slashes. The path counts as well as the
//     origin: on one host, another path can be another forge behind a
//     proxy. An empty api_base is ForgeDefaultAPIBase, as the client reads it;
//   - the repository, owner and repo in lower case (GitHub takes both names
//     without regard to case): a PAT reaches every repository its owner can,
//     and the sync pulls what it reads into the project's scope and pushes
//     the scope's issues back with it — another repository of the same host
//     is another target;
//   - the kind, empty read as github, as the sync reads it.
//
// ok=false: the api_base does not parse, a target no token is for.
func forgeTarget(c ForgeConfig) (target string, ok bool) {
	base := c.APIBase
	if base == "" {
		base = ForgeDefaultAPIBase
	}
	// Trimmed before the parse, as the client trims before it appends: a
	// path net/url has to escape loses its raw form in the parse, and a
	// trailing %2F would then read as a '/' and go.
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil {
		return "", false
	}
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	kind := c.Kind
	if kind == "" {
		kind = "github"
	}
	return strings.Join([]string{
		kind, u.Scheme, strings.ToLower(u.Hostname()), port, u.EscapedPath(),
		strings.ToLower(c.Owner), strings.ToLower(c.Repo),
	}, "\x00"), true
}

// SameForgeTarget reports whether a token set for the forge value a is for
// the target of b (forgeTarget). An unchanged value is; another value that
// does not read cleanly (ReadForgeConfig) names no target a token is for.
func SameForgeTarget(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	ca, errA := ReadForgeConfig(a)
	cb, errB := ReadForgeConfig(b)
	if errA != nil || errB != nil {
		return false
	}
	ta, okA := forgeTarget(ca)
	tb, okB := forgeTarget(cb)
	return okA && okB && ta == tb
}

// LockForgeTarget takes the request's gate (holdRequestKey), the project
// tenant's gate (holdProjectTenant: a tenant whose delete has begun is
// ErrTenantOffboarding) and the project row, and answers
// ErrForgeTargetChanged when the row's forge config names
// another target than seen, the value the caller read before it opened tx,
// or when the project is gone. The token's writer (forge.SyncManager.SetToken)
// calls it first, before the sealed secret's row: every writer of the token
// takes the two gates, then the project row, then the secret row
// (dropsForgeToken, DeleteProject), so they queue on the project row instead
// of each holding a row the other waits for. Without it a PATCH that changed
// the target in between (UpdateProject drops a token there) would get a
// token set for the target the caller read, and a project deleted in
// between a secret no project names.
func LockForgeTarget(ctx context.Context, tx pgx.Tx, projectID string, seen json.RawMessage) error {
	if err := holdProjectWriterKey(ctx, tx, projectID); err != nil {
		return err
	}
	if err := holdProjectTenant(ctx, tx, projectID); err != nil {
		return err
	}
	var stored json.RawMessage
	err := tx.QueryRow(ctx, `SELECT forge FROM context_projects WHERE id = $1::uuid FOR UPDATE`, projectID).Scan(&stored)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrForgeTargetChanged
	case err != nil:
		return fmt.Errorf("store: lock project forge: %w", err)
	case !SameForgeTarget(stored, seen):
		return ErrForgeTargetChanged
	}
	return nil
}

// ProjectToken reads a project's token for a sync run: the sealed row its
// token_secret names, nil when it names none. The project row and the secret
// are read in one statement, so the token is the one the row holds with its
// forge config as of that read; when that config names another target than
// seen, the value the run read, the answer is ErrForgeTargetChanged — with
// a token or without one (a PATCH that dropped the token leaves none), and
// when the project is gone. Before, the run took its forge config from the
// row its caller had read and the token by its name later: a PATCH to
// another target and a token set for it in between sent the new target's
// token to the old one.
func ProjectToken(ctx context.Context, pool *pgxpool.Pool, projectID string, seen json.RawMessage) (*SealedSecret, error) {
	var (
		stored     json.RawMessage
		scope      string
		name       *string
		nonce, sec []byte
	)
	err := pool.QueryRow(ctx,
		`SELECT p.forge, p.scope, p.token_secret, s.nonce, s.ciphertext
		   FROM context_projects p
		   LEFT JOIN context_secrets s ON s.scope = p.scope AND s.name = p.token_secret
		  WHERE p.id = $1::uuid`, projectID).Scan(&stored, &scope, &name, &nonce, &sec)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrForgeTargetChanged
	case err != nil:
		return nil, fmt.Errorf("store: project token: %w", err)
	case !SameForgeTarget(stored, seen):
		return nil, ErrForgeTargetChanged
	case name == nil || *name == "":
		return nil, nil
	case len(sec) == 0:
		return nil, fmt.Errorf("secrets: no such secret in scope %q — create it first", scope)
	}
	return &SealedSecret{Name: *name, Scope: scope, Nonce: nonce, Ciphertext: sec}, nil
}
