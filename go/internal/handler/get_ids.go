// Achse 02 C-4 (design2/02-ctx-checkpoint.md §3.5): manage `get` with `ids`
// answers several blocks by id in one request — a hook that renders up to 16
// blocks makes one request instead of one per id. Each id resolves as the id
// of a single get does (store.ResolveBlockID over the read scopes and the
// block grants, so a narrowed request reads its named scopes and no grant);
// the blocks of all full ids are read with one statement
// (store.GetBlocksOmitting). The answer lists one entry per asked id, in the
// order asked: the block as a single get answers it under "block", or a miss
// entry {id, code, error}. An id the caller may not see answers exactly like
// an id no block has. A body without `ids` never reaches this file.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
)

// maxGetIDs is the most ids one get takes: the most base blocks the plugin
// ctx_checkpoint renders for one access group (design A02-L2), and a bound on
// the rows one request reads (each up to 50 KB of content).
const maxGetIDs = 16

// The codes of a miss entry. A miss never fails the whole request.
const (
	getIDNotFound  = "not_found"    // no block the caller sees has this id
	getIDAmbiguous = "ambiguous_id" // a prefix of more than one visible block; matches lists them
	getIDInvalid   = "invalid_id"   // a prefix shorter than store.MinIDPrefixLen
)

const (
	getIDsListMsg     = "ids must be a list of block ids"
	getIDsWithIDMsg   = "id and ids exclude each other: send one block id in id, or a list in ids"
	getIDsArchivedMsg = "include_archived reads one block by its full id: send it in id, not in ids"
)

// getIDsCountMsg names the bound, so a caller that sent too many knows it.
var getIDsCountMsg = fmt.Sprintf("ids takes 1 to %d block ids", maxGetIDs)

// getIDMiss is the entry of an asked id that names no block the caller sees.
// id is the id as asked; error is the single get's text for the same case.
type getIDMiss struct {
	ID      string            `json:"id"`
	Code    string            `json:"code"`
	Error   string            `json:"error"`
	Matches []store.BlockMeta `json:"matches,omitempty"`
}

func getIDNotFoundEntry(asked string) *getIDMiss {
	return &getIDMiss{ID: asked, Code: getIDNotFound, Error: "Block not found"}
}

// decodeGetIDs reads the ids of a manage get. given is false when the body
// carries no ids or carries them as null — like the other optional keys of
// get, a null counts as not sent; a value that is not a list of strings is
// given and an error, a null element included (decoded into a string it would
// pass as "").
func decodeGetIDs(raw json.RawMessage) (ids []string, given bool, err error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	var elems []*string
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, true, errors.New(getIDsListMsg)
	}
	if elems == nil {
		return nil, false, nil
	}
	ids = make([]string, len(elems))
	for i, e := range elems {
		if e == nil {
			return nil, true, errors.New(getIDsListMsg)
		}
		ids[i] = *e
	}
	return ids, true, nil
}

// getIDsRefusal is the text of a 400 that refuses a get with ids before any
// lookup — it depends on the arguments only, never on what is stored — or ""
// when the request is well formed.
func getIDsRefusal(req manageRequest, ids []string, decodeErr error) string {
	switch {
	case decodeErr != nil:
		return decodeErr.Error()
	case req.ID != "":
		return getIDsWithIDMsg
	case len(ids) < 1 || len(ids) > maxGetIDs:
		return getIDsCountMsg
	case req.IncludeArchived:
		return getIDsArchivedMsg
	}
	return ""
}

// getIDSlot is what one asked id resolved to: the block id to read (lower
// case), or the miss entry it answers.
type getIDSlot struct {
	id   string
	miss *getIDMiss
}

// resolveGetIDs resolves each asked id as a single get does. A full id costs
// no statement (ResolveBlockID returns it as it is); a prefix costs the
// statement a single get makes for it. An error fails the request.
func resolveGetIDs(ctx context.Context, pool *pgxpool.Pool, ids, readScopes, grants []string) ([]getIDSlot, error) {
	slots := make([]getIDSlot, len(ids))
	for i, asked := range ids {
		id, matches, err := store.ResolveBlockID(ctx, pool, asked, readScopes, grants)
		switch {
		case errors.Is(err, store.ErrAmbiguousID):
			slots[i].miss = &getIDMiss{ID: asked, Code: getIDAmbiguous, Error: "Ambiguous id prefix", Matches: matches}
		case errors.Is(err, store.ErrIDPrefixTooShort):
			slots[i].miss = &getIDMiss{ID: asked, Code: getIDInvalid, Error: err.Error()}
		case err != nil:
			return nil, err
		case id == "":
			slots[i].miss = getIDNotFoundEntry(asked)
		default:
			slots[i].id = strings.ToLower(id)
		}
	}
	return slots, nil
}

// getIDsAnswer lays the entries out in the order asked and names the blocks
// it delivers, each once, for the read record.
func getIDsAnswer(ids []string, slots []getIDSlot, found map[string]*store.Block, opts *getOptions) ([]any, []string, error) {
	entries := make([]any, len(ids))
	var delivered []string
	seen := make(map[string]bool, len(found))
	for i, slot := range slots {
		if slot.miss != nil {
			entries[i] = slot.miss
			continue
		}
		block := found[slot.id]
		if block == nil {
			entries[i] = getIDNotFoundEntry(ids[i])
			continue
		}
		answer, err := opts.answer(block)
		if err != nil {
			return nil, nil, err
		}
		entries[i] = answer
		if !seen[block.ID] {
			seen[block.ID] = true
			delivered = append(delivered, block.ID)
		}
	}
	return entries, delivered, nil
}

// handleGetIDs answers manage get with ids: {action, success, blocks}, one
// entry per asked id in the order asked. Statements: the block-grant set
// (none under a narrowing), one per id prefix, and one read for every block
// of the request — never one per full id.
func (h *ManageHandler) handleGetIDs(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest, ids []string, decodeErr error) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	if msg := getIDsRefusal(req, ids, decodeErr); msg != "" {
		writeJSONReject(w, classInvalidBody.reject(msg))
		return
	}
	// #407: fields and the content window apply to every block of the answer.
	opts, err := decodeGetOptions(req)
	if err != nil {
		writeJSONReject(w, classInvalidBody.reject(err.Error()))
		return
	}
	grants, err := resolveGrants(ctx, h.pool, ar)
	if errors.Is(err, store.ErrTooManyBlockGrants) { // T04-20: refuse, never read scope-only
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": tooManyGrantsMsg,
		})
		return
	}
	slots, err := resolveGetIDs(ctx, h.pool, ids, ar.ReadScopes, grants)
	if err != nil {
		getIDsFailed(ctx, w, "manage: get ids resolve error", err, reqID)
		return
	}
	read := make([]string, 0, len(slots))
	for _, slot := range slots {
		if slot.id != "" {
			read = append(read, slot.id)
		}
	}
	found, err := store.GetBlocksOmitting(ctx, h.pool, h.typeSnapshot(ctx), read, ar.ReadScopes, grants, opts.omit())
	if err != nil {
		getIDsFailed(ctx, w, "manage: get ids read error", err, reqID)
		return
	}
	entries, delivered, err := getIDsAnswer(ids, slots, found, opts)
	if err != nil {
		getIDsFailed(ctx, w, "manage: get ids answer error", err, reqID)
		return
	}
	// G9 (design/07 §5.5): only delivered blocks are recorded — a miss leaves
	// no trace in the access log, as on the single get.
	store.RecordBlockReads(h.pool, ar.ApiKeyID, store.ActionManageGet, delivered)
	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "get",
		"success": true,
		"blocks":  entries,
	})
}

// getIDsFailed answers a server fault of a get with ids as the single get does.
func getIDsFailed(ctx context.Context, w http.ResponseWriter, msg string, err error, reqID string) {
	logRequestError(ctx, msg, "error", err, "request_id", reqID)
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"success": false, "error": "Internal server error",
	})
}
