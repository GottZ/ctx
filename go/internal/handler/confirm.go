// F6-C6 D-W6b: POST /api/confirm — the HTTP confirm surface the SPA
// ConfirmCard calls. Executes ONE previously staged write (op 'store' or,
// since D-W6c, op 'update'; any other staged op of the same key as well — the
// core is shared), selected by payload hash, strictly per-key.
//
// The sequence itself (lookup → validate → D1-M1/D1-M3 re-checks → execute,
// which consumes the stage) lives in confirm_core.go, shared with the MCP confirm
// tool (the D-W6b duplication note is redeemed, D-W6c). This handler only
// maps the typed outcome onto HTTP statuses and laundered bodies.
//
// AUTH IS HEADER-ONLY (D1-m4): the route mounts behind handler.Auth, which
// reads X-Context-Key / Authorization: Bearer — the server has NO cookie auth
// path at all, so a cross-site POST carries no usable credential. This
// handler additionally fail-closes on a missing AuthResult; it must never be
// mounted outside the Auth group.
package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
)

// ConfirmHandler serves POST /api/confirm.
type ConfirmHandler struct {
	pool       *pgxpool.Pool
	blocktypes *blocktype.Registry
}

// NewConfirmHandler wires the confirm surface.
func NewConfirmHandler(pool *pgxpool.Pool, blocktypes *blocktype.Registry) *ConfirmHandler {
	return &ConfirmHandler{pool: pool, blocktypes: blocktypes}
}

type confirmRequest struct {
	PayloadHash string `json:"payload_hash"`
}

// HandleConfirm executes a staged write (op 'store' AND — since D-W6c — op
// 'update'). The sequence lives in confirm_core.go, shared byte-for-byte with
// the MCP confirm tool; this handler only maps the typed outcome onto HTTP.
// A miss answers ONE generic 404 (no oracle, D1-M4), a stage of this key that
// expired or was refused a 404 that says so; infra and
// execute errors are LAUNDERED to generic bodies (unlike MCP, this surface
// reaches a browser). Scope- (D1-M1) and TOCTOU-rejects (D1-M3) happen on the
// un-consumed row — the stage token survives them.
func (h *ConfirmHandler) HandleConfirm(w http.ResponseWriter, r *http.Request) {
	ar := AuthResultFromContext(r.Context())
	if ar == nil || !ar.IsValid {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}
	var req confirmRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PayloadHash == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "payload_hash is required"})
		return
	}
	reqID := RequestIDFromContext(r.Context())

	out := executeConfirm(r.Context(), h.pool, h.blocktypes, ar, req.PayloadHash)
	switch out.Kind {
	case confirmOK:
		// W02-8: a confirmed blob write answers a `blob` object, never an
		// empty `block` one — the SPA reads the key that names what happened.
		// W02-10: op 'blob_link' answers the same object, with the edge it just
		// wrote (context_block_id) — for a link that IS the result.
		if out.Blob != nil {
			blob := map[string]any{
				"id": out.Blob.ID, "title": out.Blob.Title, "category": out.Blob.Category,
				"scope": out.Blob.Scope, "file_size": out.Blob.FileSize,
			}
			if out.Blob.ContextBlockID != nil {
				blob["context_block_id"] = *out.Blob.ContextBlockID
			}
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "op": out.Op, "blob": blob})
			return
		}
		if out.Op == store.OpStoreBatch {
			// Issue #211: a confirmed batch answers its blocks, in the card's
			// order, each in the shape of the single answer's `block` — or,
			// for an item whose block already held what it asks for, the
			// /api/store noop answer.
			blocks := make([]map[string]any, len(out.Batch))
			for i, it := range out.Batch {
				if b := it.Block; b != nil {
					blocks[i] = map[string]any{"id": b.ID, "title": b.Title, "category": b.Category, "scope": b.Scope}
					continue
				}
				blocks[i] = map[string]any{"action": "noop", "reason": "identical_content", "existing_id": it.UnchangedID}
			}
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "op": out.Op, "blocks": blocks})
			return
		}
		resp := map[string]any{
			"success": true,
			"op":      out.Op,
			"block": map[string]any{
				"id": out.Block.ID, "title": out.Block.Title, "category": out.Block.Category, "scope": out.Block.Scope,
				// The level the block now has: the web chat's card shows it (issue #750).
				"sensitivity": out.Block.Sensitivity,
			},
		}
		if out.Supersedes != "" {
			// Issue #197: the /api/store answer names the superseded block the
			// same way; absent on every other confirm.
			resp["supersedes"] = strings.ToLower(out.Supersedes)
		}
		writeJSON(w, http.StatusOK, resp)
	case confirmMiss, confirmLapsed:
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": out.missMsg()})
	case confirmScopeRejected:
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": out.scopeRejectMsg()})
	case confirmClaimRejected, confirmExecRejected:
		// The class the stage gates (claim) or the direct update (#227
		// identity collision, 409 constraint) would have answered — same
		// status, same code. After a claim rejection the stage row is intact;
		// an execute rejection ended it, which the message says.
		writeJSONReject(w, out.Reject)
	case confirmTOCTOUGone:
		// 409: the stage is intact but the world moved — re-read and re-stage.
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": out.Item+confirmTOCTOUGoneMsg(out.Op)})
	case confirmTOCTOUDrift, confirmExecDrift:
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": out.driftMsg()})
	case confirmBlockRefGone:
		// 409 like the TOCTOU rejects: the stage is intact, the world moved.
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": confirmBlockRefGoneMsg})
	case confirmUnreadable:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "staged payload unreadable"})
	case confirmExecErr:
		logRequestError(r.Context(), "confirm: confirmed write execute failed", "error", out.Err, "op", out.Op, "request_id", reqID)
		noun := "write"
		if out.Op == "update" || out.Op == store.OpArchive {
			noun = confirmBlockOpNoun(out.Op)
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   fmt.Sprintf("confirmed %s failed to execute — %s", noun, confirmAgain),
		})
	case confirmExecGone:
		// 409 like the same cause before the execute (confirmTOCTOUGone): the
		// card is ended, so this is a verdict and no fault to ask again for.
		noun := confirmBlockOpNoun(out.Op)
		gone := out.Item + fmt.Sprintf("confirmed %s failed to execute — block no longer accessible; the stage token is consumed; re-stage the %s", noun, noun)
		if out.Op == store.OpBlobLink {
			gone = "confirmed blob_link failed to execute — blob no longer accessible; the stage token is consumed; re-stage the link"
		}
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": gone})
	default: // confirmInfraErr
		logRequestError(r.Context(), "confirm: infrastructure error", "error", out.Err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
	}
}
