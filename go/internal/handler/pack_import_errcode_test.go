package handler

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/store"
)

// TestPackImportStateRejectMapsOnlyIdentityConstraint pins the identity-constraint mapping:
// a 23505 is the pack_identity_mismatch class (with the --adopt-new-identity
// advice) only when it is uq_pack_imports_identity. A unique violation of the
// block slot index (parking/writing) is not an identity mismatch; the window
// path maps that one to 409 write_conflict.
func TestPackImportStateRejectMapsOnlyIdentityConstraint(t *testing.T) {
	other := &pgconn.PgError{
		Code:           "23505",
		ConstraintName: "uq_context_category_title_scope",
		Detail:         `Key (category, title, scope)=(reference, pack-import-park-x, acme:pack-x) already exists.`,
	}
	if rej := packImportStateReject(fmt.Errorf("park: %w", other), "window"); rej != nil {
		t.Fatalf("block slot 23505 mapped to %+v, want nil", rej)
	}
	// The store's own mapping of a block slot violation is
	// ErrPackImportSlotLost; the state mapper must still leave it to the
	// window's 409 write_conflict branch even though the pg error is wrapped.
	slotLost := fmt.Errorf("%w: park slot %s: %w", store.ErrPackImportSlotLost, "id", other)
	if rej := packImportStateReject(slotLost, "window"); rej != nil {
		t.Fatalf("ErrPackImportSlotLost mapped to %+v, want nil (falls through to 409 write_conflict)", rej)
	}
	if rej := packImportStateReject(errors.New("unrelated"), "window"); rej != nil {
		t.Fatalf("unrelated error mapped to %+v, want nil", rej)
	}

	importIdentity := &pgconn.PgError{
		Code:           "23505",
		ConstraintName: "uq_pack_imports_identity",
		Detail:         `Key (scope, pack_name, pack_version)=(acme:pack-x, x, 1) already exists.`,
	}
	rej := packImportStateReject(fmt.Errorf("begin: %w", importIdentity), "begin")
	if rej == nil || rej.Status != http.StatusConflict || rej.Code != "pack_identity_mismatch" {
		t.Fatalf("identity constraint mapped to %+v, want 409 pack_identity_mismatch", rej)
	}

	if rej := packImportStateReject(store.ErrPackImportState, "window"); rej == nil ||
		rej.Status != http.StatusConflict || rej.Code != "import_state" {
		t.Fatalf("ErrPackImportState mapped to %+v, want 409 import_state", rej)
	}
}
