// Gap-C6-c: the machine-readable rejection vocabulary of the WRITE surfaces.
//
// B5/Gap-C6-a unified the gate CHAIN (runStageWriteGates) across REST,
// MCP-direct and MCP-staged, so the three surfaces now decide identically —
// but the verdict travelled as free text only. A client that wants to branch
// on "budget exhausted" had to string-match server prose, and the same class
// is worded differently per surface ("Missing required fields: category,
// title, content" vs "category, title, and content are required"; "max N
// writes per 60 seconds" vs "max N blob writes per 60 seconds"). This file
// adds the code that rides ALONGSIDE the prose — the wording is untouched.
//
// One table, no per-surface copies: a rejection is built from a rejectClass,
// which owns BOTH the HTTP status and the code. REST renders it via
// writeJSONReject, MCP via errResultReject/errResult, and runStageWriteGates
// returns it verbatim — so a class can never carry two different codes.
//
// SCOPE (deliberately narrow, the boundary is the wave's): the write ENTRY
// points — POST /api/store, POST /api/blob/store (including its metering
// gate) and the MCP `store` tool (both arms) — plus the unknown-action
// verdict of the /api/blob/manage dispatcher, which routes before any action
// is chosen. Read handlers, the manage dispatchers' per-action handlers and
// the `confirm`/`update` tools keep their uncoded envelopes; coding them is a
// separate sweep, not this one. Classes added to those surfaces later arrive
// coded (provenance_protected; the issue #227 identity collision as
// constraint). The per-request narrowing (Achse 02, narrowing.go) answers
// from the Auth middleware, on every route, with scope_denied and its own
// classes; they are listed here so the vocabulary stays one table.
package handler

import (
	"context"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// rejectClass binds an HTTP status to a machine-readable code. The set below
// is CLOSED and derived from the rejections the write paths actually emit —
// there are no reserve codes waiting for a future caller.
type rejectClass struct {
	status int
	code   string
}

// The write surfaces' rejection classes. Codes are stable API: a client may
// branch on them, so a value here is renamed only with the same care as a
// route.
var (
	// classUnauthorized — no valid key/identity resolved for the write.
	classUnauthorized = rejectClass{http.StatusUnauthorized, "unauthorized"}
	// classInvalidBody — the request body is not decodable JSON.
	classInvalidBody = rejectClass{http.StatusBadRequest, "invalid_body"}
	// classMissingFields — a required field of the write is absent.
	classMissingFields = rejectClass{http.StatusBadRequest, "missing_fields"}
	// classInvalidSensitivity — `sensitivity` is not one of the four levels.
	classInvalidSensitivity = rejectClass{http.StatusBadRequest, "invalid_sensitivity"}
	// classInvalidEncoding — the blob payload is not valid base64.
	classInvalidEncoding = rejectClass{http.StatusBadRequest, "invalid_encoding"}
	// classScopeDenied — the key may not write to the requested scope.
	classScopeDenied = rejectClass{http.StatusForbidden, "scope_denied"}
	// classSizeCap — a field or payload exceeds its size cap.
	classSizeCap = rejectClass{http.StatusRequestEntityTooLarge, "size_cap"}
	// classUnknownType — explicit `type` is not in the block-type registry.
	classUnknownType = rejectClass{http.StatusUnprocessableEntity, "unknown_type"}
	// classReservedType — explicit `type` names a DERIVED type (I7/S1,
	// design D-01 §4.3.1). 422 like unknown_type, because the client's
	// assertion about the entity is what is unprocessable — but a separate
	// code: the type exists, it is simply not the client's to claim, and a
	// client that branches on "typo" must not treat this as one.
	classReservedType = rejectClass{http.StatusUnprocessableEntity, "reserved_type"}
	// classParentRequired — explicit `type` names a type whose registry policy
	// demands a structural parent (parent.mode=required), in a write that carries
	// none (T02-11, design/02 §8 E02-4). 422 like the other two type-claim
	// classes and for the same reason: the client's assertion about the entity is
	// what is unprocessable. A separate code, because the remedy differs from
	// both neighbours — unknown_type says "fix the name", reserved_type says
	// "drop the claim", this one says "hand over a parent": `parent_id` on
	// /api/store (NZ-3), or the type's own domain path, which is the only offer
	// the surfaces without a parent field can make.
	classParentRequired = rejectClass{http.StatusUnprocessableEntity, "parent_required"}
	// classUnknownParent — the write NAMES a parent (`parent_id`) that cannot
	// carry one: unknown id, archived block, a block in another scope, a
	// malformed uuid, or the very block the write itself addresses. ONE class for
	// all five, deliberately: distinguishing them would turn the field into an
	// existence oracle for foreign block ids, the property the issue arms protect
	// with their uniform 404 (§5.2). 422 rather than 404, because /api/store
	// answers about the PAYLOAD it was handed — nothing about this route is
	// "not found".
	classUnknownParent = rejectClass{http.StatusUnprocessableEntity, "unknown_parent"}
	// classUnknownSupersedes — the write NAMES a block it supersedes
	// (`supersedes`, issue #197) that it cannot name: unknown id, archived
	// block, a block outside the scope the write resolves to, a malformed uuid,
	// or the written block itself. ONE class with ONE sentence for all of them,
	// for the reason classUnknownParent gives.
	classUnknownSupersedes = rejectClass{http.StatusUnprocessableEntity, "unknown_supersedes"}
	// classUnknownBlock — an update item of a block batch (issue #211) names a
	// block by id that it cannot update: unknown id, ambiguous or too short a
	// prefix, an archived block, one outside the key's writable scopes. ONE
	// class for all of them, for the reason classUnknownParent gives; the
	// message is the update tool's. 422 like its two neighbours: the batch
	// answers about the payload it was handed. The single update surfaces keep
	// their uncoded answers (errcode.go SCOPE).
	classUnknownBlock = rejectClass{http.StatusUnprocessableEntity, "unknown_block"}
	// classSupersedesConflict — the named block lies in the write's scope but
	// its state refuses the declaration: another live block already supersedes
	// it through a pinned link (the answer names the current head of that
	// chain), or it already supersedes the written block (a cycle). 409: the
	// payload is well-formed, the state conflicts.
	classSupersedesConflict = rejectClass{http.StatusConflict, "supersedes_conflict"}
	// classSupersedesNotAllowed — the named block lies in the write's scope but
	// cannot be superseded: a chunk row, or a type outside the dream loop
	// (dream.linkable=false).
	classSupersedesNotAllowed = rejectClass{http.StatusUnprocessableEntity, "supersedes_not_allowed"}
	// classReservedCategory — the write targets a category reserved for the
	// derived layer (I7/S2). 403, not 422: the payload is well-formed, the
	// caller is simply not authorised for that namespace.
	classReservedCategory = rejectClass{http.StatusForbidden, "reserved_category"}
	// classProvenanceProtected — the write would overwrite a block carrying a
	// derived provenance object (I7/S3). 403 for the same reason.
	classProvenanceProtected = rejectClass{http.StatusForbidden, "provenance_protected"}
	// classPackProtected — the write would overwrite, delete, re-type or
	// supersede a block carrying the pack mark (migration 204). 403 for the
	// same reason: the payload is well-formed, the
	// caller is simply not authorised for a block an operator imported.
	classPackProtected = rejectClass{http.StatusForbidden, "pack_protected"}
	// classPackInvalid — an import step's payload is not a valid ctx-pack/1
	// — the manifest fails packfmt's rules (format, name,
	// version, caps, manifest_sha256, entry shape), or a window's blocks fail
	// VerifyWindow against the manifest begin stored (a file not in the list, a
	// hash that does not match the bytes, a frontmatter defect). 422: the JSON
	// is well-formed, the pack is not. The message names the findings.
	classPackInvalid = rejectClass{http.StatusUnprocessableEntity, "pack_invalid"}
	// classImportState — a step of the pack import addresses an import that is
	// not in a state the step can use: a window without a begin, a window index
	// outside 0..windows_total-1, a window after every window was delivered, a
	// finish without a row. 409: the payload is well-formed, the server's state
	// conflicts. ONE answer for all of them, so a caller learns nothing about
	// imports it does not own.
	classImportState = rejectClass{http.StatusConflict, "import_state"}
	// classPackIdentityMismatch — the pack identity is bound:
	// the blocks of this pack in this scope carry more than one pack_uuid, or a
	// second identity would be minted for a (scope, name, version) that already
	// has one. 409, and the message names --adopt-new-identity as the operator's
	// way out (begin flag adopt_new_identity).
	classPackIdentityMismatch = rejectClass{http.StatusConflict, "pack_identity_mismatch"}
	// classVersionRegression — begin names a pack version SMALLER than the
	// version stored for the bound identity. A pack
	// version only moves forward; 409 like the other state conflicts.
	classVersionRegression = rejectClass{http.StatusConflict, "version_regression"}
	// classVersionJump — begin jumps more than one version (N+1 max) without
	// the operator's confirm_version_jump / --confirm-version-jump. 409; the
	// confirmation exists so a manipulated pack.json with a huge version cannot
	// block every future update.
	classVersionJump = rejectClass{http.StatusConflict, "version_jump"}
	// classVersionImmutable — begin names the SAME version as the stored one
	// with a different manifest_sha256 (a version is immutable; a second
	// manifest under one version is a lie about provenance). 409.
	classVersionImmutable = rejectClass{http.StatusConflict, "version_immutable"}
	// classMixedScope — the import scope is outside the convention
	// "<tenant-slug>:pack-<name>": it is not writable to the key, not owned by a
	// tenant, or names another pack. ONE answer for all three, so the import is
	// no oracle over which scopes exist. 422.
	classMixedScope = rejectClass{http.StatusUnprocessableEntity, "mixed_scope"}
	// classPackPurgeBlocked — a pack purge cannot be completed in the pack's
	// current state because the parent_id closure reaches a block outside
	// (scope, pack_uuid); the FK cascade would carry it away. 409 like the
	// other state conflicts and ONE neutral answer, so a writer who may write
	// the scope learns nothing about the closure's shape.
	classPackPurgeBlocked = rejectClass{http.StatusConflict, "pack_purge_blocked"}
	// classReservedMetadata — the write carries the derived layer's provenance
	// key in its own metadata (I7/S3, second half). 403, and deliberately NOT a
	// silent strip: a client that believes it wrote provenance and got a 200
	// would be told a lie about the block's standing.
	classReservedMetadata = rejectClass{http.StatusForbidden, "reserved_metadata"}
	// classUnknownAction — the dispatcher has no handler for `action`.
	classUnknownAction = rejectClass{http.StatusBadRequest, "unknown_action"}
	// classScopeNarrowingInvalid — the narrowing headers of a request
	// (X-Context-Read-Scopes, X-Context-Write-Scope; Achse 02 C-1) are
	// malformed: a write scope without read scopes, a header sent twice, an
	// empty header or list element, a scope named twice, more than eight read
	// scopes. Decided in the Auth middleware, on every route.
	classScopeNarrowingInvalid = rejectClass{http.StatusBadRequest, "scope_narrowing_invalid"}
	// classScopeNarrowingRoute — a narrowed request on a route, or an
	// /api/manage action, outside the narrowing's closed list (narrowing.go).
	// A separate code from scope_denied: the scopes are fine, the route is
	// not one a narrowed request may take.
	classScopeNarrowingRoute = rejectClass{http.StatusForbidden, "scope_narrowing_route"}
	// classScopeNarrowingRequired — a request without a narrowing by a key
	// whose scope_narrowing is required (Achse 02 C-2, migration 198): such a
	// key answers nothing unnarrowed but GET /api/whoami.
	classScopeNarrowingRequired = rejectClass{http.StatusForbidden, "scope_narrowing_required"}
	// classEditMismatch — an edit of an update (issue #406) does not match the
	// block's content: its old occurs zero times, or more than once without
	// replace_all. 409 like supersedes_conflict: the payload is well-formed, the
	// block's current text refuses it; the message names the edit's index and
	// its number of matches. The remedy is to re-read the block and send an
	// old that occurs once.
	classEditMismatch = rejectClass{http.StatusConflict, "edit_mismatch"}
	// classWriteConflict — the write lost to concurrent writes of the same
	// rows and wrote nothing (issue #547): a deadlock (40P01) or serialization
	// failure (40001) PostgreSQL ended its transaction with, or the bounded
	// re-runs of a write whose block kept changing scope before its lock
	// (store.ErrWriteConflict). 409 like the other state conflicts, but the
	// one class whose remedy is to send the SAME write again: nothing about
	// the payload or the row refuses it. The only class that says so.
	classWriteConflict = rejectClass{http.StatusConflict, "write_conflict"}
	// classConstraint — the payload violates a DB integrity constraint. The
	// only class whose status varies per case (409 uniqueness, else 422), so
	// its call sites use rejectStatus.
	classConstraint = rejectClass{http.StatusUnprocessableEntity, "constraint"}
	// classRateLimit — the key's write budget for this surface is exhausted.
	classRateLimit = rejectClass{http.StatusTooManyRequests, "rate_limit"}
	// classInternal — a server-side fault; the message stays opaque.
	classInternal = rejectClass{http.StatusInternalServerError, "internal"}
)

// writeReject is one write-surface rejection: the HTTP status the direct path
// answers with, the machine code, and the human message. It is what
// runStageWriteGates hands back (a pre-card verdict — the staged write would
// fail at execute time, so it must never reach a ConfirmCard, D1-M2) and what
// the REST write handlers render; MCP/Chat surfaces map it into their result.
type writeReject struct {
	Status int
	Code   string
	Msg    string
}

// reject builds this class's rejection with a surface-specific message. The
// message may differ per surface — the code may not.
func (c rejectClass) reject(msg string) *writeReject {
	return &writeReject{Status: c.status, Code: c.code, Msg: msg}
}

// prefixed returns the same rejection (status AND code unchanged) with a
// prefix on the message. It exists for the batch surface: /api/ingest refuses
// the whole request for one bad chunk and has to say WHICH chunk, without
// inventing a second code for the class it is re-rendering. The confirm core
// uses it the same way for the issue #227 refusal of a confirmed update, whose
// message has to add that the stage token is spent.
func (r *writeReject) prefixed(prefix string) *writeReject {
	return &writeReject{Status: r.Status, Code: r.Code, Msg: prefix + r.Msg}
}

// rejectStatus is reject for the one class whose HTTP status depends on the
// concrete violation (classConstraint: 409 for uniqueness, 422 otherwise).
// The code stays the class's — that is the point of splitting status off.
func (c rejectClass) rejectStatus(status int, msg string) *writeReject {
	return &writeReject{Status: status, Code: c.code, Msg: msg}
}

// errResult is this class's MCP error result: the unchanged prose in
// Content[0].Text plus the code in StructuredContent.
func (c rejectClass) errResult(msg string) *mcp.CallToolResult {
	return errResultCoded(c.code, msg)
}

// writeJSONCode is writeJSON with a machine-readable code folded into the
// payload. An EMPTY code writes NOTHING — an answer without a code keeps
// exactly the envelope writeJSON has always produced, never an empty "code"
// field. data is written in place, so callers pass a fresh map (every one
// does; they are map literals at the call site).
func writeJSONCode(w http.ResponseWriter, status int, code string, data map[string]any) {
	if code != "" {
		data["code"] = code
	}
	writeJSON(w, status, data)
}

// writeJSONReject answers a REST write rejection: the historical
// {"success":false,"error":…} envelope PLUS the code. Status and code both
// come from the rejection, so a call site cannot pair one class's code with
// another class's status.
func writeJSONReject(w http.ResponseWriter, rej *writeReject) {
	writeJSONCode(w, rej.Status, rej.Code, map[string]any{
		"success": false,
		"error":   rej.Msg,
	})
}

// mcpErrorEnvelope is the MCP-side carrier of the code. It marshals to a JSON
// object, as the spec requires of structuredContent.
type mcpErrorEnvelope struct {
	Code string `json:"code"`
}

// errResultCoded is errResult plus the machine code. The code rides in
// StructuredContent — a SIBLING of the text, never inside it: Content[0].Text
// stays byte-identical to the pre-B7 wording, which every existing client
// reads. Safe against the SDK overwriting the field: it only populates
// StructuredContent when the handler returns a non-nil typed output, and the
// store tool is registered as ToolHandlerFor[storeInput, any] returning nil
// (mcp.AddTool derives no output schema for `any`, server.go).
//
// An empty code yields a plain errResult — used where IsError=true does NOT
// mean rejection (the D3-C3 "STAGED" answer: the gates PASSED, the write is
// merely unconfirmed). A client can therefore tell a staged write from a
// refused one by the presence of the code alone.
func errResultCoded(code, msg string) *mcp.CallToolResult {
	r := errResult(msg)
	if code != "" {
		r.StructuredContent = mcpErrorEnvelope{Code: code}
	}
	return r
}

// errResultReject maps a gate-chain verdict onto the MCP surface. It is the
// MCP twin of writeJSONReject: same rejection value in, same code out — which
// is what makes "one rejection class, one code across surfaces" a property of
// construction rather than of discipline.
func errResultReject(rej *writeReject) *mcp.CallToolResult {
	return errResultCoded(rej.Code, rej.Msg)
}

// internalError is the ONE way a REST handler answers a server-side failure it
// wants in the log: it writes the log line (message, cause, request id) and
// then the generic 500 envelope through writeInternal — never a second body of
// its own. Two helpers exist for this class and their difference is nameable:
// writeInternal is the SILENT writer (the caller already logged, or has nothing
// to add), internalError is its LOGGING wrapper. It replaced four per-file
// copies that differed only in receiver and, in two of them, in the prose they
// put on the wire.
//
// The cause never reaches the client: it lives in the log line alone, and the
// wire text is the fixed one writeInternal owns.
func internalError(w http.ResponseWriter, ctx context.Context, logMsg string, err error) {
	if rej := requestKeyGoneReject(err); rej != nil {
		writeJSONReject(w, rej) // a refusal, not a fault (issue #555): no line
		return
	}
	logRequestError(ctx, logMsg, "error", err, "request_id", RequestIDFromContext(ctx))
	writeInternal(w)
}
