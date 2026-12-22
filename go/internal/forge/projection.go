// projection.go — the canonical 3-way hash projection (design/02 §3.6, W16).
//
// base_hash / ctx_hash / forge_hash are sha256 over a CANONICAL JSON projection,
// NEVER over raw payloads: volatile fields (reactions, updated_at) would drift
// forever, and a TIMESTAMP comparison would fire on every re-fetch (the W16 trap
// the I-G idempotency gate ropes off — a re-run with unchanged content must be
// 0 writes / 0 conflicts).
//
//	Issue:   {title, body, state, labels: sorted, assignees: sorted, milestone},
//	         and the fields ctx holds cut, when it cut any
//	Comment: {body}
//
// TITLE RULE (drift-killer, §3.6): `title` in the projection is the forge title
// WITHOUT the ctx "#<nr>"/"#L<seq>" prefix. The block title is a DERIVAT; the
// ctx-side projection strips the prefix deterministically before hashing. Without
// the strip, EVERY pulled issue would have ctxH != forgeH != base forever — 10k
// permanent conflict rows (push off) or a title-corrupting push storm (push on).
// The gate proves it: a projection over the RAW block title goes RED.
//
// STATE RULE (§3.6/§4.5.4): the forge side hashes IssueRemote.State (open/closed).
// The ctx side derives it from workflow_status via terminal-set membership when
// the registry is resolvable (a terminal status ⇒ "closed", else "open" — GitHub
// state is binary), and falls back to metadata.forge_state when it is not (the
// registry-less pull writes only metadata.forge_state, §4.5.4). Both paths make a
// freshly pulled issue project to exactly its forge state ⇒ ctxH == base.
package forge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"sort"

	"github.com/GottZ/ctx/internal/store"
)

// issuePrefixRe strips the ctx number prefix from an issue title before hashing
// (§3.6): "#L?<n> " — "#L?" matches both the forge "#12" and the local-draft
// "#L12" forms.
var issuePrefixRe = regexp.MustCompile(`^#L?\d+\s`)

func stripIssuePrefix(title string) string {
	return issuePrefixRe.ReplaceAllString(title, "")
}

// issueProjection is the ordered, canonical shape hashed for an issue. Struct
// (not map) so Go's field-declaration order gives a deterministic byte layout;
// slices are sorted + non-nil so two equal sets hash identically.
type issueProjection struct {
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	State     string   `json:"state"`
	Labels    []string `json:"labels"`
	Assignees []string `json:"assignees"`
	Milestone string   `json:"milestone"`
	// Cut are the fields ctx holds shortened (store.ForgeTruncatedFields),
	// absent for an issue it holds whole, whose hash is the one it always was.
	// Part of the projection, because a pull that cuts a longer list to the
	// very names the block holds would otherwise change nothing and leave no
	// note, and the next local label would be pushed over the forge's list.
	Cut []string `json:"truncated_fields,omitempty"`
	// BodyCut says of a body that fills the cap whether it is the start of a
	// longer one; a shorter one is whole, and there it is absent (bodyCut). It
	// stands in the snapshots, not in the hash: a release before it computes
	// none, and took a base with it for a local change of a comment, which it
	// pushed — the cut text over the whole one. That release writes the
	// snapshots of what it pulls without it, so none stands beside another body
	// than the one it was said of; that a body grew behind the same start such a
	// release does not see.
	BodyCut *bool `json:"body_cut,omitempty"`
}

// bodyCut is issueProjection.BodyCut of body, which is cut or not.
func bodyCut(body string, cut bool) *bool {
	if !store.FillsForgeBodyCap(body) {
		return nil
	}
	return &cut
}

// commentProjection is the ordered canonical shape hashed for a comment: its
// body, and issueProjection.BodyCut under the same name, so
// parseIssueProjection reads the snapshot of either.
type commentProjection struct {
	Body    string `json:"body"`
	BodyCut *bool  `json:"body_cut,omitempty"`
}

// issueProjectionJSON returns BOTH the canonical bytes and their sha256. The push
// path (I-H) stores these bytes as the mapping's base-field snapshot so a later
// field-diff compares VALUES, not just the opaque hash; the hash is what the 3-way
// matrix (§4.5.2) compares. Labels/assignees are sorted here (single source of
// truth) so the stored snapshot and every re-projection agree.
func issueProjectionJSON(p issueProjection) (json.RawMessage, string) {
	p.Labels = sortedNonNil(p.Labels)
	p.Assignees = sortedNonNil(p.Assignees)
	if len(p.Cut) > 0 {
		p.Cut = sortedNonNil(p.Cut)
	}
	raw, _ := json.Marshal(p)
	hashed := raw
	if p.BodyCut != nil {
		p.BodyCut = nil
		hashed, _ = json.Marshal(p)
	}
	sum := sha256.Sum256(hashed)
	return raw, hex.EncodeToString(sum[:])
}

func commentProjectionJSON(p commentProjection) (json.RawMessage, string) {
	raw, _ := json.Marshal(p)
	p.BodyCut = nil
	hashed, _ := json.Marshal(p)
	sum := sha256.Sum256(hashed)
	return raw, hex.EncodeToString(sum[:])
}

// ── base-field snapshots (Welle I-H push field-diff, §4.5.2) ─────────────────
// The 3-way matrix compares HASHES. A push, however, must send only the CHANGED
// fields (data-loss guard: a status flip must not carry the body; a truncated
// body must never be pushed). That needs the last-synced field VALUES, so every
// base write also persists the canonical projection JSON on the mapping row
// (context_project_sync_map.metadata.base_fields). These *Base helpers return
// (fields JSON, hash) together so the writer stores a snapshot whose hash is the
// base_hash by construction, the note of a cut body aside (issueProjection.BodyCut). issueBase/commentBase parse a stored snapshot back.

// ForgeIssueBase returns the forge issue's canonical field snapshot + hash (base
// after a pull) alongside the capped body (+truncated flag), so the caller stores
// EXACTLY the bytes that were hashed (§5.5: the cap runs BEFORE the hash, else a
// >50 KB issue drifts).
func ForgeIssueBase(iss IssueRemote) (fields []byte, hash, cappedBody string, truncated bool) {
	cappedBody, truncated = store.CapForgeBody(iss.Body)
	raw, h := issueProjectionJSON(issueProjection{
		Title: iss.Title, Body: cappedBody, State: iss.State,
		Labels: iss.Labels, Assignees: iss.Assignees, Milestone: iss.Milestone, Cut: iss.Cut, BodyCut: bodyCut(cappedBody, truncated),
	})
	return raw, h, cappedBody, truncated
}

// CtxIssueBase returns the stored issue block's canonical field snapshot + hash
// (base after a push/convergence). terminalSet is the type's terminal status set
// and registryOK reports whether the registry resolved the issue workflow —
// together they pick the state-derivation rule (see the package doc). Title is
// prefix-stripped; body is (defensively) re-capped so a block that predates the
// cap still projects to the capped bytes.
func CtxIssueBase(b *store.Block, terminalSet []string, registryOK bool) (fields []byte, hash string) {
	return ctxIssueBaseWithState(b, ctxForgeState(b, terminalSet, registryOK))
}

// ctxIssueBaseWithState is the block's projection with the state field given.
func ctxIssueBaseWithState(b *store.Block, state string) (fields []byte, hash string) {
	body, _ := store.CapForgeBody(b.Content)
	return issueProjectionJSON(issueProjection{
		Title:     stripIssuePrefix(b.Title),
		Body:      body,
		State:     state,
		Labels:    metaStrings(b.Metadata, "labels"),
		Assignees: metaStrings(b.Metadata, "assignees"),
		Milestone: metaString(b.Metadata, "milestone"),
		Cut:       metaStrings(b.Metadata, store.ForgeTruncatedFields),
		BodyCut:   bodyCut(body, metaBool(b.Metadata, store.ForgeTruncated)),
	})
}

// withCutOf is b as its base knows it cut. A block can have lost the note of a
// cut field to a local write that replaced the metadata, before the key was
// ctx's (docs/api.md), and the list ctx holds is no more complete for it: the
// fields the base names count as cut in the block as well. Its body is cut while
// it holds the base's text and that is a cut one; a text written here is whole.
// Only a pull ends a cut, which writes the block and the base anew. Without a
// base the block's own notes count.
func withCutOf(b *store.Block, baseFields json.RawMessage) *store.Block {
	if !store.FillsForgeBodyCap(b.Content) && !bytes.Contains(baseFields, []byte(`"`+store.ForgeTruncatedFields+`"`)) {
		return b
	}
	base, ok := parseIssueProjection(baseFields)
	if !ok {
		return b
	}
	noted := *b
	noted.Metadata = maps.Clone(b.Metadata)
	if noted.Metadata == nil {
		noted.Metadata = map[string]any{}
	}
	body, _ := store.CapForgeBody(b.Content)
	noted.Metadata[store.ForgeTruncated] = body == base.Body && bodyIsCut(base)
	noted.Metadata[store.ForgeTruncatedFields] = slices.Compact(slices.Sorted(slices.Values(
		slices.Concat(base.Cut, metaStrings(b.Metadata, store.ForgeTruncatedFields)))))
	return &noted
}

// bodyIsCut says whether the body of base, the version the forge held last, is
// the start of a longer one. Where an earlier release wrote the snapshot it does
// not say so, and a body that fills the cap is taken for cut.
func bodyIsCut(base issueProjection) bool {
	if base.BodyCut != nil {
		return *base.BodyCut
	}
	return store.FillsForgeBodyCap(base.Body)
}

// ForgeCommentBase / CtxCommentBase are the comment snapshots, as
// ForgeIssueBase and CtxIssueBase are the issue's.
func ForgeCommentBase(body string) (fields []byte, hash, cappedBody string, truncated bool) {
	cappedBody, truncated = store.CapForgeBody(body)
	raw, h := commentProjectionJSON(commentProjection{Body: cappedBody, BodyCut: bodyCut(cappedBody, truncated)})
	return raw, h, cappedBody, truncated
}

func CtxCommentBase(b *store.Block) (fields []byte, hash string) {
	body, _ := store.CapForgeBody(b.Content)
	return commentProjectionJSON(commentProjection{Body: body, BodyCut: bodyCut(body, metaBool(b.Metadata, store.ForgeTruncated))})
}

// ctxCommentBase is the comment's projection as the pull and the push compare
// it with baseFields (issueTypePolicy.ctxIssueBase for an issue).
func ctxCommentBase(b *store.Block, baseFields json.RawMessage) (fields []byte, hash string) {
	return CtxCommentBase(withCutOf(b, baseFields))
}

// parseIssueProjection decodes a stored base-field
// snapshot; a missing/garbled snapshot yields ok=false (the push then falls back
// to a full-projection push, and refuses to push a truncated body it cannot prove
// unchanged — the fail-closed side of §4.5.2).
func parseIssueProjection(fields []byte) (issueProjection, bool) {
	var p issueProjection
	if len(fields) == 0 {
		return p, false
	}
	if err := json.Unmarshal(fields, &p); err != nil {
		return p, false
	}
	return p, true
}

// ctxForgeState resolves the projection state field from a stored block: registry
// resolvable + a set workflow_status ⇒ terminal-membership (binary open/closed);
// otherwise the last-synced metadata.forge_state (the §4.5.4 fallback).
func ctxForgeState(b *store.Block, terminalSet []string, registryOK bool) string {
	if registryOK && b.WorkflowStatus != "" {
		for _, t := range terminalSet {
			if t == b.WorkflowStatus {
				return "closed"
			}
		}
		return "open"
	}
	return metaString(b.Metadata, "forge_state")
}

// sortedNonNil returns a sorted copy of in, or an empty (non-nil) slice for a nil
// input, so equal sets hash identically regardless of source order/nilness.
func sortedNonNil(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	sort.Strings(out)
	return out
}

// metaStrings reads a []string from a JSONB metadata field, tolerating both the
// native []string and the pgx-decoded []any{string,…} form.
func metaStrings(meta map[string]any, key string) []string {
	if meta == nil {
		return nil
	}
	switch v := meta[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func metaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	if s, ok := meta[key].(string); ok {
		return s
	}
	return ""
}
