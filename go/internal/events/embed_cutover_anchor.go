package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/schemacontract"
)

// The schema contract and the rollback anchor (issue #693): the confirm
// records in verify_report.rollback_anchor which objects it left on _old
// names, the cleanup stamps that record, and the confirm, the rollback and the
// cleanup each run a fresh contract check after their commit. The contract
// expects the recorded objects from the one to the other
// (schemacontract/anchor.go).

// recordRollbackAnchor writes what the confirm's swap left for the rollback:
// the two _old columns, and the indexes of renamed, the pairs {name before,
// _old name} this swap renamed onto the anchor. An optional index that did not
// exist (cutoverOptionalIndexes) left nothing and is not in it. Runs in the
// swap transaction, after the status CAS: the row is its own.
func recordRollbackAnchor(ctx context.Context, tx pgx.Tx, migrationID string, renamed [][2]string) error {
	a := schemacontract.RollbackAnchor{Columns: anchorObjects(cutoverColumnRenames)}
	for _, r := range renamed {
		st, err := readRuntimeIndex(ctx, tx, r[1])
		if err != nil {
			return fmt.Errorf("embed-cutover: rollback anchor: read %s: %w", r[1], err)
		}
		a.Indexes = append(a.Indexes, schemacontract.AnchorObject{Name: r[1], Of: r[0], Definition: st.def})
	}
	body, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("embed-cutover: rollback anchor: marshal: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE context_embed_migrations SET verify_report = jsonb_set(verify_report, '{rollback_anchor}', $2::jsonb) WHERE id = $1::uuid`,
		migrationID, string(body)); err != nil {
		return fmt.Errorf("embed-cutover: record the rollback anchor: %w", err)
	}
	return nil
}

// dropPendingIndexAtConfirm drops the runtime pending index of the migration
// (idx_embedding_next_pending) in the swap transaction, which holds the
// runtime index lock and context_blocks exclusively. The migration picks
// nothing any more, and the index would follow the renamed columns. The arm
// dropped it in its first cycle after the confirm (dropMigrationPendingIndex,
// which stays for an abort); until then it was an object the contract does not
// know, and the check after the confirm would have found it.
func dropPendingIndexAtConfirm(ctx context.Context, tx pgx.Tx) error {
	st, err := readRuntimeIndex(ctx, tx, migrationPendingIndexName)
	if err != nil {
		return fmt.Errorf("embed-cutover: read %s: %w", migrationPendingIndexName, err)
	}
	if !st.exists {
		return nil
	}
	if _, err := tx.Exec(ctx, `DROP INDEX `+st.qualifiedName(migrationPendingIndexName)); err != nil {
		return fmt.Errorf("embed-cutover: drop %s: %w", migrationPendingIndexName, err)
	}
	return nil
}

// rollbackAnchorUnchanged is the rollback's check that what stands under the
// _old names is what the confirm left (ErrRollbackAnchorChanged): the renames
// go by name alone and would put any object of the name back into service. The
// preflight runs it, and the swap tx again before its first write. An optional
// index that is gone (cutoverOptionalIndexes) does not refuse;
// missingOldResources asks for the others.
func rollbackAnchorUnchanged(ctx context.Context, q schemacontract.Querier) error {
	flaws, err := schemacontract.RollbackAnchorFlaws(ctx, q, anchorObjects(cutoverColumnRenames), anchorObjects(cutoverIndexRenames))
	if err != nil {
		return fmt.Errorf("embed-cutover: rollback: read the _old resources: %w", err)
	}
	if len(flaws) == 0 {
		return nil
	}
	named := make([]string, len(flaws))
	for i, f := range flaws {
		named[i] = f.Name + ": " + f.Detail
		if cutoverOptionalIndexes[f.Name] {
			named[i] += " (dropping it is enough for the rollback, which then ends without this index)"
		}
	}
	return fmt.Errorf("%w: %s", ErrRollbackAnchorChanged, strings.Join(named, "; "))
}

// anchorObjects are the pairs of renames that end on a name of the anchor.
func anchorObjects(renames [][2]string) []schemacontract.AnchorObject {
	var out []schemacontract.AnchorObject
	for _, r := range renames {
		if isAnchorName(r[1]) {
			out = append(out, schemacontract.AnchorObject{Name: r[1], Of: r[0]})
		}
	}
	return out
}

// isAnchorName reports whether a rename target is a name of the anchor.
func isAnchorName(name string) bool { return strings.HasSuffix(name, "_old") }

// endRollbackAnchor stamps the record of a migration whose anchor is gone and
// reports whether it did: the record is not stamped yet and context_blocks has
// no object of the anchor left. The last statement of the cleanup's
// transaction. A migration confirmed by a release before issue #693 has no
// record and gets one that holds the stamp alone, so that the contract stops
// reading its anchor from the catalog.
func endRollbackAnchor(ctx context.Context, db pgxdb.Execer, migrationID string) (bool, error) {
	tag, err := db.Exec(ctx,
		`UPDATE context_embed_migrations
		    SET verify_report = COALESCE(verify_report, '{}') || jsonb_build_object('rollback_anchor',
		            COALESCE(verify_report->'rollback_anchor', '{}') || jsonb_build_object('cleaned_up_at', now()))
		  WHERE id = $1::uuid AND status = 'done'
		    AND NOT COALESCE(verify_report->'rollback_anchor' ? 'cleaned_up_at', false)
		    AND NOT EXISTS (SELECT 1 FROM pg_attribute
		                     WHERE attrelid = 'context_blocks'::regclass AND attname = ANY($2) AND NOT attisdropped)
		    AND NOT EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		                     WHERE i.indrelid = 'context_blocks'::regclass AND c.relname = ANY($3))`,
		migrationID, cutoverOldColumnNames, cutoverOldIndexNames)
	if err != nil {
		return false, fmt.Errorf("embed-cutover: stamp the rollback anchor's cleanup: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// endLostAnchor is the cleanup of an anchor that is gone already, dropped by
// hand or by the cleanup of a release before issue #693: it only stamps the
// record, without which the contract would miss the anchor for good. false
// when a part of the anchor stands or the record is stamped.
func endLostAnchor(ctx context.Context, db *pgxpool.Pool, migrationID string) (bool, error) {
	var ended bool
	err := pgxdb.Write(ctx, db, pgxdb.Stages{
		Begin:  "embed-cutover: begin cleanup of a lost anchor",
		Commit: "embed-cutover: commit cleanup of a lost anchor",
	}, func(tx pgx.Tx) (err error) {
		ended, err = endRollbackAnchor(ctx, tx, migrationID)
		return err
	})
	if err != nil || !ended {
		return false, err
	}
	slog.Info("embed-cutover: cleanup found the rollback anchor gone and recorded its end", "migration_id", migrationID)
	recheckSchemaContract(ctx, db, migrationID)
	return true, nil
}

// recheckSchemaContract refreshes the stored contract report after a step that
// committed: the confirm, the rollback and the cleanup change which objects
// the contract expects, and /health answers from the stored report, which
// would keep the state before the step until the next re-check
// (contract.recheck_interval; with 0 until a restart or a ctx contract). It
// runs to its end when the caller goes away, the step being committed, and its
// failure is no failure of the step: the report says unchecked then. Another
// ctxd instance refreshes its own report at its next re-check.
func recheckSchemaContract(ctx context.Context, db *pgxpool.Pool, migrationID string) {
	if _, err := schemacontract.RunCheckAfterChange(context.WithoutCancel(ctx), db); err != nil {
		slog.Error("embed-cutover: the schema-contract check after the step failed", "migration_id", migrationID, "error", err)
	}
}
