// Keyset provisioning (Achse 02 C-3, manage action keyset-provision): the
// scopes and the keys of one set — say the groups of one community — created
// in ONE transaction under the tenant row's lock, with the checks scope-create
// and api-key-create make one at a time (the tenant owns every scope a key
// names, max_scopes, max_keys, write_scopes ⊆ allowed_scopes ∪ {home_scope}).
// Either the whole set exists afterwards or nothing of it does.
//
// The store knows no community, no bot and no group: labels, scopes and
// rights come from the caller as they are. The handler resolves the request's
// scope names to full '<slug>:<name>' names of the binding tenant first; this
// file decides only what the tenant row and the rows under it say.
package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// KeysetKey is one key of a set. Its scopes are full scope names of the
// binding tenant. The key is minted with the role member (like
// api-key-create: a provisioned key administers nothing) and with exactly the
// allowed_scopes and write_scopes named — nil is the empty set here, never the
// default tenant's implicit 'shared'.
type KeysetKey struct {
	Label          string
	HomeScope      string
	AllowedScopes  []string
	WriteScopes    []string
	ScopeNarrowing string // auth.ScopeNarrowingOptional or auth.ScopeNarrowingRequired
	// ReplaceLabel deactivates, in the same transaction, the tenant's active
	// keys that carry Label, before the set's keys are counted and minted.
	ReplaceLabel bool
	// ReplaceIDs are the ids of the keys of Label the caller verified (issue
	// #601): the set deactivates these and no other, and is refused while the
	// label has another active key. Each is a UUID (the handler checks) and a
	// key of the tenant with Label; one that is inactive already counts as
	// replaced. Empty: no key of the label may be active. Not read beside
	// ReplaceLabel.
	ReplaceIDs []string
	// ClientRef is the caller's own reference, stored on the key (migration
	// 209) and listed by ListApiKeys; ctx compares it with nothing. Empty:
	// none.
	ClientRef string
}

// KeysetScope is one scope of the set's scope list: created by this call, or
// already the tenant's.
type KeysetScope struct {
	Scope   string
	Created bool
}

// MintedKey is one key of the set and its plaintext — the only place the
// plaintext exists (only its hash is stored).
type MintedKey struct {
	Key       ApiKey
	Plaintext string
}

// Keyset is what ProvisionKeyset created: the scope list and the keys, both in
// the order of the call.
type Keyset struct {
	Scopes []KeysetScope
	Keys   []MintedKey
}

// ErrKeysetScopeOutsideTenant: a scope of the set — in the scope list or
// named by a key — belongs to another tenant, or a key names a scope the
// tenant does not own and the set does not create. Foreign and unknown are
// one answer, so the call is no oracle for other tenants' scopes.
var ErrKeysetScopeOutsideTenant = errors.New("store: not a scope of this tenant")

// ErrKeysetLabelProtected: replace_label or replace_ids would deactivate an
// active owner, admin or server-admin key of the tenant. The set's keys are
// member keys; replacing such a key would revoke it past the owner rules of
// api-key-delete (only an owner revokes an owner key, never the last one; only
// a server-admin revokes a server-admin key). Refused, whoever calls.
var ErrKeysetLabelProtected = errors.New("store: the set would replace an active key that is not a member key")

// ErrKeysetLabelTaken: a key of the set without replace_label carries a label
// that an active key of the tenant, which its replace_ids does not name,
// already carries. Two active keys of one label would leave a client that
// binds a key by its label (whoami.label) to either of them; a set that means
// to take a label over names replace_label, or the keys it verified in
// replace_ids. A deactivated key of the label does not count (a set after a
// revoke goes through). Refused, whoever calls; nothing of the set is written.
var ErrKeysetLabelTaken = errors.New("store: an active key of the tenant already carries the label")

// KeysetReplaceIDRefusal: replace_ids of the set's key with Label names ID,
// which is no key of the tenant with that label. Another label's key, another
// tenant's and an unknown id are one answer, so the call is no oracle for
// other tenants' keys. Nothing of the set is written.
type KeysetReplaceIDRefusal struct {
	Label string
	ID    string
}

func (e *KeysetReplaceIDRefusal) Error() string {
	return "store: replace_ids names a key that is not one of the tenant with the label: " + e.ID
}

// KeysetLabelRefusal names every label of the set an ErrKeysetLabelTaken is
// about, sorted — the caller's own labels, never a key's value.
type KeysetLabelRefusal struct {
	Err    error
	Labels []string
}

func (e *KeysetLabelRefusal) Error() string {
	return e.Err.Error() + ": " + strings.Join(e.Labels, ", ")
}
func (e *KeysetLabelRefusal) Unwrap() error { return e.Err }

// KeysetRefusal carries which scope or label a refusal is about
// (ErrKeysetScopeOutsideTenant, ErrKeysetLabelProtected) — the caller's own
// input, never another tenant's row.
type KeysetRefusal struct {
	Err     error
	Subject string
}

func (e *KeysetRefusal) Error() string { return e.Err.Error() + ": " + e.Subject }
func (e *KeysetRefusal) Unwrap() error { return e.Err }

// KeysetQuotaError: the set would take the tenant past max_scopes or
// max_keys. It unwraps to ErrScopeQuotaExceeded or ErrKeyQuotaExceeded.
// Count is the tenant's count before the set (keys: its active keys after the
// set's replacements), Requested what the set adds.
type KeysetQuotaError struct {
	Keys      bool // false: max_scopes, true: max_keys
	Limit     int
	Count     int
	Requested int
}

func (e *KeysetQuotaError) Error() string {
	return fmt.Sprintf("%v: limit %d, count %d, requested %d", e.Unwrap(), e.Limit, e.Count, e.Requested)
}

func (e *KeysetQuotaError) Unwrap() error {
	if e.Keys {
		return ErrKeyQuotaExceeded
	}
	return ErrScopeQuotaExceeded
}

// ProvisionKeyset creates the missing scopes of scopes, then the keys of keys,
// for tenantID in one transaction (Achse 02 C-3):
//
//  1. Lock the tenant row (FOR UPDATE — the lock every scope and key write of
//     the tenant takes first: AssignTenantScopeTx, MintKeyWithQuota,
//     UpdateApiKey, DeleteApiKey) and read status, max_scopes and max_keys
//     from it under the lock. Absent ⇒ ErrTenantNotFound, offboarding ⇒
//     ErrTenantOffboarding.
//  2. A key without replace_label may not carry a label an active key of the
//     tenant carries that its replace_ids does not name (KeysetLabelRefusal,
//     ErrKeysetLabelTaken), and every id of replace_ids is a key of the tenant
//     with the label (KeysetReplaceIDRefusal) — checked before anything of the
//     set is written; a deactivated key does not count.
//  3. Every scope of the list is the tenant's (kept) or nobody's (created);
//     every scope a key names is the tenant's or created by the set
//     (ErrKeysetScopeOutsideTenant otherwise). The tenant's scope count plus
//     the new ones may not pass max_scopes (KeysetQuotaError). The new
//     scopes' groups of migration 176 are locked in sorted order before the
//     one INSERT of all of them.
//  4. The tenant's active keys with a label of replace_label, and those
//     replace_ids names, are deactivated — all member keys, or
//     ErrKeysetLabelProtected.
//  5. The tenant's active keys (after 4) plus the set may not pass max_keys.
//  6. Each key through insertApiKeyTx, the one INSERT path of a key: its own
//     principal, role member, the audit row of the stamp.
//
// Every value a decision reads is read after the lock, in a statement of its
// own (READ COMMITTED: a write that held the lock is seen). A failure anywhere
// — a refusal of steps 2 to 5, a key insertApiKeyTx refuses (write_scopes ⊄
// allowed_scopes ∪ {home_scope}, a scope_narrowing other than optional and
// required), a database error — rolls the whole set back.
func ProvisionKeyset(ctx context.Context, pool *pgxpool.Pool, tenantID string, scopes []string, keys []KeysetKey, stamp AuditStamp) (Keyset, error) {
	var out Keyset
	err := pgxdb.Write(ctx, pool,
		pgxdb.Stages{Begin: "store: keyset begin", Commit: "store: keyset commit"},
		func(tx pgx.Tx) error {
			maxScopes, maxKeys, err := lockKeysetTenant(ctx, tx, tenantID)
			if err != nil {
				return err
			}
			if err := stampAudit(ctx, tx, stamp); err != nil {
				return err
			}
			if err := keysetLabelsTakenTx(ctx, tx, tenantID, keys); err != nil {
				return err
			}
			if err := keysetReplaceIDsTx(ctx, tx, tenantID, keys); err != nil {
				return err
			}
			listed, err := keysetScopesTx(ctx, tx, tenantID, scopes, keys, maxScopes)
			if err != nil {
				return err
			}
			if err := keysetReplaceTx(ctx, tx, tenantID, keys); err != nil {
				return err
			}
			if err := keysetKeyQuotaTx(ctx, tx, tenantID, len(keys), maxKeys); err != nil {
				return err
			}
			minted := make([]MintedKey, 0, len(keys))
			for i, k := range keys {
				key, plain, err := insertApiKeyTx(ctx, tx, k.Label, k.HomeScope,
					nonNilScopes(k.AllowedScopes), nonNilScopes(k.WriteScopes), tenantID, "member", k.ScopeNarrowing, k.ClientRef)
				if err != nil {
					// The index, not the label: a failure line names no
					// value of the request (adminWriteFailed).
					return fmt.Errorf("keys[%d]: %w", i, err)
				}
				minted = append(minted, MintedKey{Key: key, Plaintext: plain})
			}
			out = Keyset{Scopes: listed, Keys: minted}
			return nil
		})
	if err != nil {
		return Keyset{}, err
	}
	return out, nil
}

// nonNilScopes turns nil into the empty set, so insertApiKeyTx stores exactly
// what the set names (its nil means "the default tenant's {shared}").
func nonNilScopes(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// lockKeysetTenant takes the tenant row's lock and reads, under it, what the
// set is decided on: the status and both structural limits (nil = unlimited).
func lockKeysetTenant(ctx context.Context, tx pgx.Tx, tenantID string) (maxScopes, maxKeys *int, err error) {
	var status string
	if err = tx.QueryRow(ctx,
		`SELECT status, max_scopes, max_keys FROM context_tenants WHERE id = $1::uuid FOR UPDATE`,
		tenantID).Scan(&status, &maxScopes, &maxKeys); err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return nil, nil, ErrTenantNotFound
		}
		return nil, nil, fmt.Errorf("store: keyset tenant lock: %w", err)
	}
	// A tenant whose delete has begun takes no scope and no key (issue #555,
	// the rule of AssignTenantScopeTx): the row lock waits for the delete's
	// mark, so this is the status the delete acts on.
	if status == tenantStatusOffboarding {
		return nil, nil, ErrTenantOffboarding
	}
	return maxScopes, maxKeys, nil
}

// embedExcludedGroupLockSQL is the exclusive advisory lock of one embed_excluded
// group, the key migration 176 hashes ('ctx:embed_excluded:grp:' || group).
const embedExcludedGroupLockSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:embed_excluded:grp:' || $1::text))`

// keysetScopesTx decides the set's scopes under the tenant lock and creates
// the missing ones of the list: one lookup of every scope the set names, one
// count against max_scopes when the set adds any, one INSERT of all new ones.
func keysetScopesTx(ctx context.Context, tx pgx.Tx, tenantID string, scopes []string, keys []KeysetKey, maxScopes *int) ([]KeysetScope, error) {
	named := append([]string(nil), scopes...)
	for _, k := range keys {
		named = append(named, k.HomeScope)
		named = append(named, k.AllowedScopes...)
		named = append(named, k.WriteScopes...)
	}
	owner := make(map[string]bool, len(named)) // scope → owned by tenantID
	rows, err := tx.Query(ctx,
		`SELECT scope, tenant_id = $2::uuid FROM context_tenant_scopes WHERE scope = ANY($1::text[])`,
		named, tenantID)
	if err != nil {
		return nil, fmt.Errorf("store: keyset scope lookup: %w", err)
	}
	for rows.Next() {
		var (
			s   string
			own bool
		)
		if err := rows.Scan(&s, &own); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: keyset scope lookup: %w", err)
		}
		owner[s] = own
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: keyset scope lookup: %w", err)
	}

	listed := make([]KeysetScope, 0, len(scopes))
	var create []string
	creates := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		own, exists := owner[s]
		switch {
		case exists && own:
			listed = append(listed, KeysetScope{Scope: s})
		case exists:
			return nil, &KeysetRefusal{Err: ErrKeysetScopeOutsideTenant, Subject: s}
		default:
			listed = append(listed, KeysetScope{Scope: s, Created: true})
			create = append(create, s)
			creates[s] = true
		}
	}
	for _, s := range named[len(scopes):] {
		if !owner[s] && !creates[s] {
			return nil, &KeysetRefusal{Err: ErrKeysetScopeOutsideTenant, Subject: s}
		}
	}
	if len(create) == 0 {
		return listed, nil
	}
	if maxScopes != nil {
		var cnt int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM context_tenant_scopes WHERE tenant_id = $1::uuid`, tenantID).Scan(&cnt); err != nil {
			return nil, fmt.Errorf("store: keyset scope count: %w", err)
		}
		if cnt+len(create) > *maxScopes {
			return nil, &KeysetQuotaError{Limit: *maxScopes, Count: cnt, Requested: len(create)}
		}
	}
	// Assigning a scope fires the trigger of migration 176
	// (context_tenant_scopes_embed_excluded), which takes the advisory locks
	// of the row's groups — 's:<scope>' and 't:<tenant>' — in sorted order,
	// the one order every writer of these groups keeps. Row by row, a set
	// would take 's:<second scope>' after 't:<tenant>', against that order,
	// and deadlock with a transaction that holds 's:<second scope>' and waits
	// for 't:<tenant>' (40P01, TestKeysetTakesTheScopeGroupsInOrder). So the
	// groups of all new scopes are taken here first, in sorted order; the
	// trigger finds them held and takes 't:<tenant>' after them.
	groups := make([]string, len(create))
	for i, s := range create {
		groups[i] = "s:" + s
	}
	sort.Strings(groups)
	b := &pgx.Batch{}
	for _, g := range groups {
		b.Queue(embedExcludedGroupLockSQL, g)
	}
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return nil, fmt.Errorf("store: keyset scope group locks: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO context_tenant_scopes (scope, tenant_id) SELECT s, $2::uuid FROM unnest($1::text[]) AS s`,
		create, tenantID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrScopeExists // unreachable under the lock but for a scope of no tenant's prefix
		}
		return nil, fmt.Errorf("store: keyset scope insert: %w", err)
	}
	return listed, nil
}

// The statements on the labels of a set compare label under COLLATE "C", the
// form idx_api_keys_tenant_label (migration 209, active keys) is built on, so
// each reads the keys of these labels and not every key of the tenant (issue
// #598). Equality is bytewise either way: the database's collation is
// deterministic.

// keysetLabelsTakenSQL lists, sorted bytewise (COLLATE "C", the same order on
// every database), the labels of a set that an active key of the tenant
// already carries, the keys of $3 left out. $3 is an array, never NULL: an id
// compared with a NULL array is unknown, and every taken label would pass.
const keysetLabelsTakenSQL = `SELECT coalesce(array_agg(DISTINCT label::text COLLATE "C" ORDER BY label::text COLLATE "C"), '{}'::text[])
  FROM context_api_keys
 WHERE tenant_id = $1::uuid AND active AND label COLLATE "C" = ANY($2::text[]) AND id <> ALL($3::uuid[])`

// keysetLabelsTakenTx refuses the set when a key of it without replace_label
// carries a label that an active key of the tenant already carries and that
// the set does not name in replace_ids (ErrKeysetLabelTaken, every such label
// named). It reads under the tenant lock, which every key write of the tenant
// takes first, so a key of the label committed by a concurrent set or
// api-key-create is seen; and it runs before the set writes anything. Without
// it two runs of one set — two machines, a repeated first run — would leave
// two active keys of one label.
//
// The ids of the whole set are left out at once: one named under another
// label than its own hides its label here and is refused by
// keysetReplaceIDsTx.
func keysetLabelsTakenTx(ctx context.Context, tx pgx.Tx, tenantID string, keys []KeysetKey) error {
	labels, ids := []string{}, []string{}
	for _, k := range keys {
		if !k.ReplaceLabel {
			labels = append(labels, k.Label)
			ids = append(ids, k.ReplaceIDs...)
		}
	}
	if len(labels) == 0 {
		return nil
	}
	var taken []string
	if err := tx.QueryRow(ctx, keysetLabelsTakenSQL, tenantID, labels, ids).Scan(&taken); err != nil {
		return fmt.Errorf("store: keyset label check: %w", err)
	}
	if len(taken) > 0 {
		return &KeysetLabelRefusal{Err: ErrKeysetLabelTaken, Labels: taken}
	}
	return nil
}

// keysetReplaceIDsSQL is the first pair of a label ($2) and an id ($3, in the
// order of the call) that is no key of the tenant.
const keysetReplaceIDsSQL = `SELECT q.label, q.id::text
  FROM unnest($2::text[], $3::uuid[]) WITH ORDINALITY AS q(label, id, ord)
 WHERE NOT EXISTS (SELECT 1 FROM context_api_keys k WHERE k.id = q.id AND k.tenant_id = $1::uuid AND k.label = q.label)
 ORDER BY q.ord LIMIT 1`

// keysetReplaceIDsTx refuses the set when an id of replace_ids is not a key of
// the tenant with the label of the set's key that names it
// (KeysetReplaceIDRefusal): the caller verified something else than what the
// set would deactivate. The key may be inactive — somebody deactivated it
// after the caller's check, and the set needs no more.
func keysetReplaceIDsTx(ctx context.Context, tx pgx.Tx, tenantID string, keys []KeysetKey) error {
	labels, ids := keysetReplaceIDs(keys)
	if len(ids) == 0 {
		return nil
	}
	var ref KeysetReplaceIDRefusal
	err := tx.QueryRow(ctx, keysetReplaceIDsSQL, tenantID, labels, ids).Scan(&ref.Label, &ref.ID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("store: keyset replace_ids check: %w", err)
	}
	return &ref
}

// keysetReplaceIDs is every id the set's replace_ids name, each beside the
// label of the key that names it.
func keysetReplaceIDs(keys []KeysetKey) (labels, ids []string) {
	for _, k := range keys {
		if k.ReplaceLabel {
			continue
		}
		for _, id := range k.ReplaceIDs {
			labels, ids = append(labels, k.Label), append(ids, id)
		}
	}
	return labels, ids
}

// keysetProtectedSQL is the first of the labels that an active key of the
// tenant carries which is no member key or a server-admin key.
const keysetProtectedSQL = `SELECT min(label) FROM context_api_keys
  WHERE tenant_id = $1::uuid AND active AND label COLLATE "C" = ANY($2::text[])
    AND (tenant_role <> 'member' OR is_admin)`

// keysetReplaceLabelsSQL and keysetReplaceKeysSQL deactivate the tenant's
// active keys of a list of labels, and those of a list of ids.
const (
	keysetReplaceLabelsSQL = `UPDATE context_api_keys SET active = false, updated_at = now()
  WHERE tenant_id = $1::uuid AND active AND label COLLATE "C" = ANY($2::text[])`
	keysetReplaceKeysSQL = `UPDATE context_api_keys SET active = false, updated_at = now()
  WHERE tenant_id = $1::uuid AND active AND id = ANY($2::uuid[])`
)

// keysetReplaceTx deactivates the tenant's active keys whose label a key of
// the set replaces (replace_label) and those the set names (replace_ids),
// after checking under the tenant lock that each of them is a member key that
// is no server-admin key. The check goes by label for both: after
// keysetLabelsTakenTx the active keys of a label with replace_ids are the
// named ones.
func keysetReplaceTx(ctx context.Context, tx pgx.Tx, tenantID string, keys []KeysetKey) error {
	var labels []string
	for _, k := range keys {
		if k.ReplaceLabel {
			labels = append(labels, k.Label)
		}
	}
	idLabels, ids := keysetReplaceIDs(keys)
	if len(labels)+len(ids) == 0 {
		return nil
	}
	var protected *string
	if err := tx.QueryRow(ctx, keysetProtectedSQL, tenantID, append(idLabels, labels...)).Scan(&protected); err != nil {
		return fmt.Errorf("store: keyset replace check: %w", err)
	}
	if protected != nil {
		return &KeysetRefusal{Err: ErrKeysetLabelProtected, Subject: *protected}
	}
	if len(labels) > 0 {
		if _, err := tx.Exec(ctx, keysetReplaceLabelsSQL, tenantID, labels); err != nil {
			return fmt.Errorf("store: keyset replace: %w", err)
		}
	}
	if len(ids) > 0 {
		if _, err := tx.Exec(ctx, keysetReplaceKeysSQL, tenantID, ids); err != nil {
			return fmt.Errorf("store: keyset replace by id: %w", err)
		}
	}
	return nil
}

// keysetKeyQuotaTx counts the tenant's active keys under the lock (after the
// set's replacements, which it sees in this statement's snapshot) and refuses
// a set that would pass max_keys — the active-only count of MintKeyWithQuota.
func keysetKeyQuotaTx(ctx context.Context, tx pgx.Tx, tenantID string, n int, maxKeys *int) error {
	if maxKeys == nil || n == 0 {
		return nil
	}
	var cnt int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM context_api_keys WHERE tenant_id = $1::uuid AND active = true`, tenantID).Scan(&cnt); err != nil {
		return fmt.Errorf("store: keyset key count: %w", err)
	}
	if cnt+n > *maxKeys {
		return &KeysetQuotaError{Keys: true, Limit: *maxKeys, Count: cnt, Requested: n}
	}
	return nil
}
