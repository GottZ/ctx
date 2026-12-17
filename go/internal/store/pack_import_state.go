// The server-side state of a ctx-pack/1 window import (migration 205,
//
// `begin` accepts a manifest, decides the pack identity and writes one
// pack_imports row; every `window` reads that row (which manifest, how many
// windows, how many arrived); `finish` decides completeness on the row AND on
// the store — never on the client's own report ("die Antwort ist die Wahrheit,
// nicht die Erfolgsmeldung").
//
// Both identity decisions run INSIDE the per-pack advisory-lock transaction:
// resolve + version rules + row write (begin) are one atomic step, so two
// concurrent first begins of one pack cannot both resolve "no identity" and
// mint two pack_uuids. finish locks the import row, counts and
// completes under one transaction, and the complete UPDATE is bound to the
// manifest_sha256 / pack_version / windows_done the handler read, so a begin
// N+2 that commits before finish cannot be completed with N+1's hashes.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// marshalManifest is the JSONB form of a manifest's blocks array: exactly the
// shape pack.json carries and packfmt.ManifestHash hashes (a slice of
// {file, sha256} structs, fixed field order, no maps).
func marshalManifest(entries []packfmt.ManifestEntry) ([]byte, error) {
	b, err := json.Marshal(entries)
	if err != nil {
		return nil, fmt.Errorf("store: pack import: marshal manifest: %w", err)
	}
	return b, nil
}

// unmarshalManifest reads the blocks array back out of the row.
func unmarshalManifest(raw []byte, out *[]packfmt.ManifestEntry) error {
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("store: pack import: unmarshal manifest: %w", err)
	}
	return nil
}

// PackImport states (pack_imports.state, migration 205).
const (
	PackImportOpen     = "open"
	PackImportComplete = "complete"
)

// The mark metadata keys read or written by the import state path. pack_name
// and pack_uuid live in blocks.go (packNameKey/packUUIDKey) next to the write
// gates that match them; the remaining mark keys are declared here.
const (
	packVersionKey        = "pack_version"
	packIDKey             = "pack_id"
	packSHA256Key         = "pack_sha256"
	packManifestSHA256Key = "pack_manifest_sha256"
)

// PackImport is one row of pack_imports: the accepted manifest, its window
// count, the windows that arrived and the operator sensitivity bound at begin.
type PackImport struct {
	UUID           string
	Scope          string
	Name           string
	Version        int
	ManifestSHA256 string
	Manifest       []packfmt.ManifestEntry
	WindowsTotal   int
	WindowsDone    int
	BlocksExpected int
	State          string
	Sensitivity    string
}

// packIdentityState is what begin needs to know about the pack identity bound
// to (scope, pack_name): the current uuid, every uuid that disagrees (a
// mismatch when len > 1), the stored version and the manifest root of that
// version. HasIdentity=false means no import row and no marked block exists —
// a fresh first import.
type packIdentityState struct {
	UUID           string
	UUIDs          []string
	Version        int
	ManifestSHA256 string
	HasIdentity    bool
}

type packImportRowRef struct {
	uuid     string
	version  int
	manifest string
}

// packIdentityQuerier is the handle resolvePackIdentity needs: one row for the
// probes and Query for the import rows. pgx.Tx satisfies it; the resolution
// runs inside the begin transaction.
type packIdentityQuerier interface {
	pgxdb.Rower
	pgxdb.Querier
}

// ErrPackImportState is the refusal of a step whose import is not in the state
// it needs: no row for the uuid, an import already complete, every window
// already delivered (`windows_done` reached `windows_total`), or a finish
// whose row changed since the handler read it. The handler answers it as 409 —
// the payload is fine, the state conflicts.
var ErrPackImportState = errors.New("store: pack import: the import is not in a state this step can use")

// packImportLockSQL is the per-identity advisory lock of `begin`: one key per
// (scope, pack name), so two concurrent begins of one pack cannot both find no
// marked block and mint two identities. Two hashtext keys, like the supersedes
// scope lock; '|' cannot occur in a scope or a pack name, so the pair cannot
// collide with another (scope, name) pair.
const packImportLockSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:pack-import:' || $1), hashtext($2))`

// The refusal kinds of begin, decided under the advisory lock.
const (
	PackBeginRefuseIdentityMismatch  = "identity_mismatch"
	PackBeginRefuseVersionRegression = "version_regression"
	PackBeginRefuseVersionImmutable  = "version_immutable"
	PackBeginRefuseVersionJump       = "version_jump"
	PackBeginRefuseAdoptUnambiguous  = "adopt_unambiguous_identity"
)

// PackBeginRefusal is a begin refusal decided under the per-pack advisory lock.
// The handler maps Kind to the documented rejection class (409) and builds
// the message from the fields.
type PackBeginRefusal struct {
	Kind           string
	UUIDs          []string
	Version        int
	ManifestSHA256 string
}

// PackBeginInput is everything begin needs to decide identity, version and the
// import row in ONE transaction.
type PackBeginInput struct {
	Scope              string
	Name               string
	Version            int
	ManifestSHA256     string
	Manifest           []packfmt.ManifestEntry
	WindowsTotal       int
	BlocksExpected     int
	Sensitivity        string
	AdoptNewIdentity   bool
	ConfirmVersionJump bool
	DryRun             bool
}

// PackBeginResult is begin's decision: the bound (or freshly minted) pack_uuid,
// whether the operator's --adopt-new-identity rotated it, or a refusal.
type PackBeginResult struct {
	UUID    string
	Adopted bool
	Refusal *PackBeginRefusal
}

// BeginPackImport is begin's one transaction: lock the (scope, pack name)
// advisory key, resolve the bound identity and apply the version rules under
// that lock, mint or reuse the pack_uuid, and (unless DryRun) write the import
// row in the same transaction. Identity resolution outside the lock allowed
// two parallel first begins to mint two pack_uuids.
func BeginPackImport(ctx context.Context, pool *pgxpool.Pool, in PackBeginInput) (PackBeginResult, error) {
	manifest, err := marshalManifest(in.Manifest)
	if err != nil {
		return PackBeginResult{}, err
	}
	sens := in.Sensitivity
	if sens == "" {
		sens = "credentials"
	}
	var out PackBeginResult
	err = pgxdb.Write(ctx, pool, pgxdb.At("store: begin pack import"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, packImportLockSQL, in.Scope, in.Name); err != nil {
			return fmt.Errorf("store: pack import: begin lock: %w", err)
		}
		ident, err := resolvePackIdentity(ctx, tx, in.Scope, in.Name)
		if err != nil {
			return err
		}
		adopt := false
		packUUID := ""
		switch {
		case len(ident.UUIDs) > 1:
			if !in.AdoptNewIdentity {
				out.Refusal = &PackBeginRefusal{Kind: PackBeginRefuseIdentityMismatch, UUIDs: ident.UUIDs}
				return nil
			}
			// Adopt: fresh uuid, old blocks archived and old rows replaced in
			// the same transaction below; the version rules are NOT applied
			// because this is a first import under the new identity.
			adopt = true
			packUUID = uuid.NewString()
		case ident.HasIdentity:
			// adopt_new_identity only has a job when the live rows disagree
			// about the pack_uuid. On an unambiguous identity the flag used to
			// be a silent no-op (the update ran as if the flag were absent);
			// A clear refusal is required instead, before anything is
			// written (dry-run included).
			if in.AdoptNewIdentity {
				out.Refusal = &PackBeginRefusal{Kind: PackBeginRefuseAdoptUnambiguous}
				return nil
			}
			// Version rules on the bound identity: a
			// downgrade is a regression, the same version is immutable (a
			// second manifest under one version is a lie about provenance),
			// and a jump over more than one version needs the operator's
			// confirmation.
			if in.Version < ident.Version {
				out.Refusal = &PackBeginRefusal{
					Kind: PackBeginRefuseVersionRegression, Version: ident.Version,
				}
				return nil
			}
			if in.Version == ident.Version && ident.ManifestSHA256 != "" &&
				in.ManifestSHA256 != ident.ManifestSHA256 {
				out.Refusal = &PackBeginRefusal{
					Kind: PackBeginRefuseVersionImmutable, Version: ident.Version,
					ManifestSHA256: ident.ManifestSHA256,
				}
				return nil
			}
			if in.Version > ident.Version+1 && !in.ConfirmVersionJump {
				out.Refusal = &PackBeginRefusal{
					Kind: PackBeginRefuseVersionJump, Version: ident.Version,
				}
				return nil
			}
			packUUID = ident.UUID
		default:
			// Fresh identity, and ident.UUIDs empty.
			packUUID = uuid.NewString()
		}
		out.UUID, out.Adopted = packUUID, adopt
		if in.DryRun {
			return nil
		}
		row := PackImport{
			UUID:           packUUID,
			Scope:          in.Scope,
			Name:           in.Name,
			Version:        in.Version,
			ManifestSHA256: in.ManifestSHA256,
			Manifest:       in.Manifest,
			WindowsTotal:   in.WindowsTotal,
			BlocksExpected: in.BlocksExpected,
			Sensitivity:    sens,
		}
		if adopt {
			return openPackImportAdoptTx(ctx, tx, row, manifest)
		}
		return openPackImportTx(ctx, tx, row, manifest)
	})
	if err != nil {
		return PackBeginResult{}, err
	}
	return out, nil
}

// openPackImportTx writes (or re-opens) the import row of row.UUID: the
// accepted manifest, its window count and blocks_expected, windows_done reset
// to 0, state 'open' and the operator's sensitivity. A re-begin of an
// interrupted import therefore resumes with the same windows — a re-sent
// window that changes nothing costs nothing (unchanged).
//
// The caller (BeginPackImport) already holds the per-(scope, pack name)
// advisory lock. ON CONFLICT's WHERE refuses a row whose uuid is reused for
// another scope or another pack name (ErrPackImportState) — an identity is
// bound to its (scope, name). The UNIQUE (scope, pack_name, pack_version) is
// the second half: a second identity for one (scope, name, version) cannot be
// created even if a caller bypassed the identity resolver.
func openPackImportTx(ctx context.Context, tx pgx.Tx, row PackImport, manifest []byte) error {
	tag, err := tx.Exec(ctx,
		`INSERT INTO pack_imports
		   (pack_uuid, scope, pack_name, pack_version, manifest_sha256, manifest,
		    windows_total, windows_done, blocks_expected, state, sensitivity)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6::jsonb, $7, 0, $8, 'open', $9)
		 ON CONFLICT (pack_uuid) DO UPDATE SET
		     pack_version    = EXCLUDED.pack_version,
		     manifest_sha256 = EXCLUDED.manifest_sha256,
		     manifest        = EXCLUDED.manifest,
		     windows_total   = EXCLUDED.windows_total,
		     blocks_expected = EXCLUDED.blocks_expected,
		     windows_done    = 0,
		     state           = 'open',
		     sensitivity     = EXCLUDED.sensitivity,
		     updated_at      = now()
		   WHERE pack_imports.scope = EXCLUDED.scope AND pack_imports.pack_name = EXCLUDED.pack_name`,
		row.UUID, row.Scope, row.Name, row.Version, row.ManifestSHA256, manifest,
		row.WindowsTotal, row.BlocksExpected, row.Sensitivity)
	if err != nil {
		return fmt.Errorf("store: pack import: begin row: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrPackImportState
	}
	return nil
}

// openPackImportAdoptTx is begin's --adopt-new-identity half: EVERY live marked
// block of packName in scope is archived and every import row of that (scope,
// packName) is replaced by the fresh identity row, atomically. The old blocks
// keep their mark (provenance survives an identity rotation), so a later
// reader can still say which pack and version they came from; the new import
// starts as a first import under row.UUID. The caller holds the advisory lock.
func openPackImportAdoptTx(ctx context.Context, tx pgx.Tx, row PackImport, manifest []byte) error {
	if err := LockSupersedesScope(ctx, tx, row.Scope); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE context_blocks
		    SET is_archived = true, updated_at = now()
		  WHERE scope = $1 AND NOT is_archived
		    AND metadata->>'`+packNameKey+`' = $2`,
		row.Scope, row.Name); err != nil {
		return fmt.Errorf("store: pack import: adopt archive blocks: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM pack_imports WHERE scope = $1 AND pack_name = $2`,
		row.Scope, row.Name); err != nil {
		return fmt.Errorf("store: pack import: adopt delete old rows: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO pack_imports
		   (pack_uuid, scope, pack_name, pack_version, manifest_sha256, manifest,
		    windows_total, windows_done, blocks_expected, state, sensitivity)
		 VALUES ($1::uuid, $2, $3, $4, $5, $6::jsonb, $7, 0, $8, 'open', $9)`,
		row.UUID, row.Scope, row.Name, row.Version, row.ManifestSHA256, manifest,
		row.WindowsTotal, row.BlocksExpected, row.Sensitivity); err != nil {
		return fmt.Errorf("store: pack import: adopt insert row: %w", err)
	}
	return nil
}

// resolvePackIdentity decides which pack_uuid begin is bound to. The order is
// deliberate: LIVE marked blocks of this pack name first (an identity is bound
// to its live rows; archived blocks of an adopted predecessor must not turn
// every later update into a mismatch), then the pack_imports row (a scope
// whose pack was removed still has its identity row, so a re-import
// reactivates that identity), then archived marked blocks (a pack seeded
// without an import row). More than one disagreeing uuid in the deciding layer
// is returned in UUIDs and begin answers 409 pack_identity_mismatch.
func resolvePackIdentity(ctx context.Context, q packIdentityQuerier, scope, packName string) (packIdentityState, error) {
	var live, archived []string
	if err := q.QueryRow(ctx,
		`SELECT COALESCE(array_agg(DISTINCT metadata->>'`+packUUIDKey+`' ORDER BY metadata->>'`+packUUIDKey+`'), '{}')
		   FROM context_blocks
		  WHERE scope = $1 AND NOT is_archived
		    AND metadata->>'`+packNameKey+`' = $2
		    AND metadata->>'`+packUUIDKey+`' IS NOT NULL
		    AND metadata->>'`+packUUIDKey+`' <> ''`,
		scope, packName,
	).Scan(&live); err != nil {
		return packIdentityState{}, fmt.Errorf("store: pack identity live probe: %w", err)
	}
	rows, err := q.Query(ctx,
		`SELECT pack_uuid::text, pack_version, manifest_sha256
		   FROM pack_imports
		  WHERE scope = $1 AND pack_name = $2
		  ORDER BY updated_at DESC, pack_version DESC`,
		scope, packName)
	if err != nil {
		return packIdentityState{}, fmt.Errorf("store: pack identity row probe: %w", err)
	}
	var refs []packImportRowRef
	for rows.Next() {
		var r packImportRowRef
		if err := rows.Scan(&r.uuid, &r.version, &r.manifest); err != nil {
			rows.Close()
			return packIdentityState{}, fmt.Errorf("store: pack identity row scan: %w", err)
		}
		refs = append(refs, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return packIdentityState{}, fmt.Errorf("store: pack identity row iterate: %w", err)
	}
	rows.Close()
	if err := q.QueryRow(ctx,
		`SELECT COALESCE(array_agg(DISTINCT metadata->>'`+packUUIDKey+`' ORDER BY metadata->>'`+packUUIDKey+`'), '{}')
		   FROM context_blocks
		  WHERE scope = $1 AND is_archived
		    AND metadata->>'`+packNameKey+`' = $2
		    AND metadata->>'`+packUUIDKey+`' IS NOT NULL
		    AND metadata->>'`+packUUIDKey+`' <> ''`,
		scope, packName,
	).Scan(&archived); err != nil {
		return packIdentityState{}, fmt.Errorf("store: pack identity archived probe: %w", err)
	}

	distinctRefs := func() []string {
		seen := map[string]bool{}
		var out []string
		for _, r := range refs {
			if !seen[r.uuid] {
				seen[r.uuid] = true
				out = append(out, r.uuid)
			}
		}
		return out
	}
	refFor := func(uuid string) (packImportRowRef, bool) {
		for _, r := range refs {
			if r.uuid == uuid {
				return r, true
			}
		}
		return packImportRowRef{}, false
	}

	switch {
	case len(live) > 1:
		return packIdentityState{UUIDs: live, HasIdentity: true}, nil
	case len(live) == 1:
		uuid := live[0]
		for _, r := range refs {
			if r.uuid != uuid {
				// Live blocks say one identity, the import row another: the
				// same disagreement, named with both.
				return packIdentityState{UUIDs: []string{uuid, r.uuid}, HasIdentity: true}, nil
			}
		}
		st := packIdentityState{UUID: uuid, HasIdentity: true}
		if ref, ok := refFor(uuid); ok {
			st.Version, st.ManifestSHA256 = ref.version, ref.manifest
		} else {
			v, h, err := packMarkVersionHash(ctx, q, scope, uuid)
			if err != nil {
				return packIdentityState{}, err
			}
			st.Version, st.ManifestSHA256 = v, h
		}
		return st, nil
	default:
		refUUIDs := distinctRefs()
		if len(refUUIDs) > 1 {
			return packIdentityState{UUIDs: refUUIDs, HasIdentity: true}, nil
		}
		if len(refUUIDs) == 1 {
			uuid := refUUIDs[0]
			st := packIdentityState{UUID: uuid, HasIdentity: true}
			if ref, ok := refFor(uuid); ok {
				st.Version, st.ManifestSHA256 = ref.version, ref.manifest
			}
			return st, nil
		}
		if len(archived) > 1 {
			return packIdentityState{UUIDs: archived, HasIdentity: true}, nil
		}
		if len(archived) == 1 {
			uuid := archived[0]
			v, h, err := packMarkVersionHash(ctx, q, scope, uuid)
			if err != nil {
				return packIdentityState{}, err
			}
			return packIdentityState{UUID: uuid, Version: v, ManifestSHA256: h, HasIdentity: true}, nil
		}
		return packIdentityState{}, nil
	}
}

// packMarkVersionHash reads the highest pack_version of a marked uuid in scope
// and the manifest root recorded at that version — the fallback when blocks
// exist without a pack_imports row.
func packMarkVersionHash(ctx context.Context, q pgxdb.Rower, scope, uuid string) (int, string, error) {
	var version int
	var hash string
	if err := q.QueryRow(ctx,
		`SELECT COALESCE(max(CASE WHEN metadata->>'`+packVersionKey+`' ~ '^[0-9]+$'
		                          THEN (metadata->>'`+packVersionKey+`')::int ELSE 0 END), 0),
		        COALESCE((array_agg(metadata->>'`+packManifestSHA256Key+`'
		                    ORDER BY (CASE WHEN metadata->>'`+packVersionKey+`' ~ '^[0-9]+$'
		                                   THEN (metadata->>'`+packVersionKey+`')::int ELSE 0 END) DESC,
		                             updated_at DESC)
		                  FILTER (WHERE metadata->>'`+packManifestSHA256Key+`' IS NOT NULL))[1], '')
		   FROM context_blocks
		  WHERE scope = $1 AND metadata->>'`+packUUIDKey+`' = $2`,
		scope, uuid).Scan(&version, &hash); err != nil {
		return 0, "", fmt.Errorf("store: pack identity version probe: %w", err)
	}
	return version, hash, nil
}

// PackTypeRegistered reports whether the receiver instance has the `pack` block
// type registered (migration 204, the `_global` row of context_block_types) —
// the type-registration gate: without it begin must refuse 422 unknown_type before anything
// is written.
func PackTypeRegistered(ctx context.Context, q pgxdb.Rower) (bool, error) {
	var ok bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM context_block_types WHERE name = 'pack' AND scope = '_global')`,
	).Scan(&ok); err != nil {
		return false, fmt.Errorf("store: pack type registration: %w", err)
	}
	return ok, nil
}

// LoadPackImport reads the import row of uuid. found false for an unknown
// uuid — the handler gates the key's write scope before reading state, and
// answers an unknown uuid with the same scope_denied as a non-writable one so
// the route is no oracle over which pack_uuids exist.
func LoadPackImport(ctx context.Context, q pgxdb.Rower, uuid string) (PackImport, bool, error) {
	var row PackImport
	var manifest []byte
	err := q.QueryRow(ctx,
		`SELECT pack_uuid::text, scope, pack_name, pack_version, manifest_sha256, manifest,
		        windows_total, windows_done, blocks_expected, state, sensitivity
		   FROM pack_imports
		  WHERE pack_uuid = $1::uuid`,
		uuid,
	).Scan(&row.UUID, &row.Scope, &row.Name, &row.Version, &row.ManifestSHA256, &manifest,
		&row.WindowsTotal, &row.WindowsDone, &row.BlocksExpected, &row.State, &row.Sensitivity)
	if errors.Is(err, pgx.ErrNoRows) {
		return PackImport{}, false, nil
	}
	if err != nil {
		return PackImport{}, false, fmt.Errorf("store: pack import: load: %w", err)
	}
	if err := unmarshalManifest(manifest, &row.Manifest); err != nil {
		return PackImport{}, false, err
	}
	return row, true, nil
}

// MarkWindowDone counts one delivered window and returns the new count. It
// refuses (ErrPackImportState) an import that is not open and one whose every
// window is already in — the `windows_done < windows_total` guard is
// decided in the statement so two concurrent windows cannot both
// pass it.
func MarkWindowDone(ctx context.Context, pool *pgxpool.Pool, uuid string) (int, error) {
	var done int
	err := pgxdb.Write(ctx, pool, pgxdb.At("store: pack import: window done"), func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`UPDATE pack_imports
			    SET windows_done = windows_done + 1, updated_at = now()
			  WHERE pack_uuid = $1::uuid AND state = 'open' AND windows_done < windows_total
			  RETURNING windows_done`,
			uuid,
		).Scan(&done)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPackImportState
		}
		if err != nil {
			return fmt.Errorf("store: pack import: window done: %w", err)
		}
		return nil
	})
	return done, err
}

// PackFinishInput is what the handler read before calling finish; the store
// binds the completion to these values (manifest_sha256, pack_version,
// windows_done), so a concurrent begin N+2 between the handler's read and the
// finish transaction cannot complete the newer row with N+1's hashes.
type PackFinishInput struct {
	UUID           string
	Scope          string
	ManifestSHA256 string
	Version        int
	WindowsDone    int
}

// PackFinishResult is finish's locked verdict: the row as read under FOR
// UPDATE, the present-block count of that manifest, and the archived blocks of
// this finish (empty unless this call completed the import).
type PackFinishResult struct {
	Found          bool
	UUID           string
	Scope          string
	Name           string
	Version        int
	ManifestSHA256 string
	WindowsTotal   int
	WindowsDone    int
	BlocksExpected int
	State          string
	Sensitivity    string
	Present        int
	Complete       bool
	Archived       []ArchivedBlock
}

// FinishPackImport is finish's one transaction: lock the scope's supersedes
// lock and the import row FOR UPDATE, bind the locked row to the values the
// handler read, count the live manifest blocks in the SAME transaction, and —
// when complete — mark the row complete with the complete UPDATE bound to
// manifest_sha256/pack_version/windows_done and archive absent blocks. A row
// changed since the handler read it (a concurrent begin N+2, another window)
// answers ErrPackImportState instead of completing with stale hashes.
func FinishPackImport(ctx context.Context, pool *pgxpool.Pool, in PackFinishInput) (PackFinishResult, error) {
	var res PackFinishResult
	err := pgxdb.Write(ctx, pool, pgxdb.At("store: finish pack import"), func(tx pgx.Tx) error {
		if err := LockSupersedesScope(ctx, tx, in.Scope); err != nil {
			return err
		}
		var manifestRaw []byte
		err := tx.QueryRow(ctx,
			`SELECT pack_uuid::text, scope, pack_name, pack_version, manifest_sha256, manifest,
			        windows_total, windows_done, blocks_expected, state, sensitivity
			   FROM pack_imports
			  WHERE pack_uuid = $1::uuid
			  FOR UPDATE`,
			in.UUID,
		).Scan(&res.UUID, &res.Scope, &res.Name, &res.Version, &res.ManifestSHA256, &manifestRaw,
			&res.WindowsTotal, &res.WindowsDone, &res.BlocksExpected, &res.State, &res.Sensitivity)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: pack import: finish load: %w", err)
		}
		res.Found = true
		if res.Scope != in.Scope || res.ManifestSHA256 != in.ManifestSHA256 ||
			res.Version != in.Version || res.WindowsDone != in.WindowsDone {
			return ErrPackImportState
		}
		var entries []packfmt.ManifestEntry
		if err := unmarshalManifest(manifestRaw, &entries); err != nil {
			return err
		}
		hashes := make([]string, 0, len(entries))
		for _, e := range entries {
			hashes = append(hashes, e.SHA256)
		}
		present, err := packBlocksPresentForManifest(ctx, tx, res.Scope, res.UUID, hashes)
		if err != nil {
			return err
		}
		res.Present = present
		complete := res.WindowsDone >= res.WindowsTotal && res.Present == res.BlocksExpected
		res.Complete = complete
		if complete && res.State == PackImportOpen {
			archived, err := completePackImportTx(ctx, tx, res.UUID, res.Scope,
				in.ManifestSHA256, in.Version, in.WindowsDone, hashes)
			if err != nil {
				return err
			}
			res.Archived = archived
			res.State = PackImportComplete
		}
		return nil
	})
	if err != nil {
		return PackFinishResult{}, err
	}
	return res, nil
}

// completePackImportTx marks the import complete and — in the SAME transaction
// — archives every live block of this pack_uuid in this scope whose recorded
// block hash is NOT in hashes: a block of version N absent from N+1. The
// UPDATE is bound to state='open', manifest_sha256, pack_version and
// windows_done: a begin N+2 that slipped in before finish changes those
// columns and makes RowsAffected 0 (ErrPackImportState) instead of completing
// the newer version with the older hashes.
func completePackImportTx(ctx context.Context, tx pgx.Tx, uuid, scope, manifestSHA256 string,
	version, windowsDone int, hashes []string,
) ([]ArchivedBlock, error) {
	if hashes == nil {
		hashes = []string{}
	}
	tag, err := tx.Exec(ctx,
		`UPDATE pack_imports
		    SET state = 'complete', updated_at = now()
		  WHERE pack_uuid = $1::uuid AND state = 'open'
		    AND manifest_sha256 = $2 AND pack_version = $3
		    AND windows_done = $4 AND windows_done >= windows_total`,
		uuid, manifestSHA256, version, windowsDone)
	if err != nil {
		return nil, fmt.Errorf("store: pack import: complete row: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrPackImportState
	}
	rows, err := tx.Query(ctx,
		`UPDATE context_blocks
		    SET is_archived = true, updated_at = now()
		  WHERE scope = $2 AND NOT is_archived
		    AND metadata->>'`+packUUIDKey+`' = $1
		    AND COALESCE(metadata->>'`+packSHA256Key+`', '') <> ALL($3::text[])
		  RETURNING id::text, category, title, COALESCE(metadata->>'`+packIDKey+`', '')`,
		uuid, scope, hashes)
	if err != nil {
		return nil, fmt.Errorf("store: pack import: archive absent blocks: %w", err)
	}
	var archived []ArchivedBlock
	for rows.Next() {
		var a ArchivedBlock
		if err := rows.Scan(&a.ID, &a.Category, &a.Title, &a.PackID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: pack import: archive scan: %w", err)
		}
		archived = append(archived, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: pack import: archive iterate: %w", err)
	}
	rows.Close()
	return archived, nil
}

// ScopeTenant returns the tenant that owns scope (a row in
// context_tenant_scopes, migration 113): its id and slug. found false for a
// scope no tenant owns. The import's scope convention is
// "<tenant-slug>:pack-<name>" and a pack scope belongs to its tenant; a scope
// outside that registry cannot carry the convention; the scope must exist,
// and a tenant admin may only act on a scope
// its own tenant owns.
func ScopeTenant(ctx context.Context, q pgxdb.Rower, scope string) (tenantID, slug string, found bool, err error) {
	err = q.QueryRow(ctx,
		`SELECT t.id::text, t.slug
		   FROM context_tenant_scopes ts
		   JOIN context_tenants t ON t.id = ts.tenant_id
		  WHERE ts.scope = $1`,
		scope,
	).Scan(&tenantID, &slug)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("store: pack import: scope owner: %w", err)
	}
	return tenantID, slug, true, nil
}
