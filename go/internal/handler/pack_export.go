package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/derived"
	"github.com/GottZ/ctx/internal/packexport"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/provenance"
	"github.com/GottZ/ctx/internal/sensitivity"
	"github.com/GottZ/ctx/internal/store"
)

// PackExportHandler handles POST /api/pack/export: the one place the blocks
// of a scope leave an instance as a pack. It reads one snapshot of the store
// and answers with the lines of internal/packexport, which a receiver turns
// into a pack directory (packexport.Receive); the command line is one such
// receiver.
//
// The caller is an admin of the tenant that owns the scope and reads the
// scope with this key. What goes into the pack is decided here and in the
// statement, never by the receiver: the ceiling, the kinds of block that stay
// out, the credentials detector and which links travel.
type PackExportHandler struct {
	pool       *pgxpool.Pool
	cfg        ConfigStore
	blocktypes *blocktype.Registry
	// slots holds one place for every export that may run at a time.
	slots chan struct{}
}

// NewPackExportHandler creates the handler.
func NewPackExportHandler(pool *pgxpool.Pool, cfg ConfigStore, blocktypes *blocktype.Registry) *PackExportHandler {
	return &PackExportHandler{pool: pool, cfg: cfg, blocktypes: blocktypes, slots: make(chan struct{}, packExportSlots(pool))}
}

// packExportSlots is how many exports run at a time. An export holds one
// connection of the pool, and its snapshot, until its client has read the
// last line, and the client sets that pace: as many slow readers as the pool
// has connections would leave none to any other request. A quarter of the
// pool, as the embedding arms take (events.Scheduler.armWorkerCap), leaves
// the rest to them; the next export is answered 429.
func packExportSlots(pool *pgxpool.Pool) int {
	if pool == nil {
		return 1
	}
	return max(1, int(pool.Config().MaxConns)/4)
}

// packExportBodyCap bounds the request: a name, a scope and a few filters.
const packExportBodyCap = 1 << 20

// packExportWriteWindow is how long one line of the answer may take to reach
// the client before the connection is given up.
const packExportWriteWindow = 2 * time.Minute

// packExportRequest is the body of the route.
type packExportRequest struct {
	// Name is the pack's name; the pack id is derived from it.
	Name  string `json:"name"`
	Scope string `json:"scope"`
	// Sensitivity is the ceiling of this export; absent, the settings key
	// pack.export_ceiling decides.
	Sensitivity *string  `json:"sensitivity"`
	Tags        []string `json:"tags"`
	TagsAll     []string `json:"tags_all"`
	Category    string   `json:"category"`
	Types       []string `json:"types"`
	// IncludeDerived admits insights, catalogs and blocks with a provenance;
	// IncludeIssues admits issues and comments.
	IncludeDerived bool `json:"include_derived"`
	IncludeIssues  bool `json:"include_issues"`
	// LinksOutward lets a link travel whose other end is outside the pack,
	// and a parent that is, when that block is one the key reads at or below
	// the ceiling.
	LinksOutward bool `json:"links_outward"`
	// DryRun answers every line without the content of the blocks.
	DryRun bool `json:"dry_run"`
}

func packExportRefuse(w http.ResponseWriter, status int, text string) {
	writeJSON(w, status, map[string]any{"success": false, "error": text})
}

// HandleExport answers one export.
func (h *PackExportHandler) HandleExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ar := AuthResultFromContext(ctx)
	if ar == nil || !ar.IsValid {
		packExportRefuse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	cfgSnap := h.cfg.SnapshotForRequest(ctx)
	if rateLimitBlocked(w, ctx, h.pool, ar.ApiKeyID, "query", "pack export: read rate limit check error", "reads", cfgSnap.Query.RateLimitRead) {
		return
	}
	var req packExportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, packExportBodyCap)).Decode(&req); err != nil {
		packExportRefuse(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if !packfmt.ValidName(req.Name) {
		packExportRefuse(w, http.StatusBadRequest, fmt.Sprintf("name must be lowercase [a-z0-9-], at most %d characters, no hyphen at either end", packfmt.MaxNameLen))
		return
	}
	ceiling := cfgSnap.Pack.ExportCeiling
	if req.Sensitivity != nil {
		ceiling = backends.Sensitivity(*req.Sensitivity)
	}
	if !backends.ValidSensitivity(ceiling) {
		packExportRefuse(w, http.StatusBadRequest, "sensitivity must be one of public, internal, personal, credentials")
		return
	}
	tenant, ok := h.exportTenant(w, r, ar, req.Scope)
	if !ok {
		return
	}
	// The floor of every read scope, as a search under a ceiling takes it. It
	// is resolved under a ceiling of credentials as well: no block lies above
	// that ceiling, but a block is written at the higher of its own level and
	// the floor of its scope.
	floor, err := searchCeilingFloor(ctx, h.cfg, h.pool, cfgSnap, ar.ReadScopes)
	if err != nil {
		internalError(w, ctx, "pack export: sensitivity ceiling floor", err)
		return
	}
	q := store.PackExportQuery{
		Scope: req.Scope, Ceiling: store.SearchSensitivityCeiling{Max: ceiling, Floor: floor},
		Tags: req.Tags, TagsAll: req.TagsAll, Category: req.Category, Types: req.Types,
		// Every end the key reads: the links and parents that go there travel
		// with links_outward and are counted without it.
		OutwardScopes: ar.ReadScopes,
	}
	// The types marked untrusted hold text an agent produced; a block header
	// has no line for that mark, so such a block would arrive as the
	// instance's own word. The derived types are judged by their own rule and
	// flag, whatever the registry says of them.
	if h.blocktypes != nil {
		for _, name := range h.blocktypes.SnapshotForRequest(ctx).UntrustedTypes() {
			if !derived.IsDerivedType(name) {
				q.UntrustedTypes = append(q.UntrustedTypes, name)
			}
		}
	}
	q.TrustJudgedApart = []string{derived.TypeInsight, derived.TypeCatalog}
	if !req.IncludeDerived {
		q.DerivedTypes = []string{derived.TypeInsight, derived.TypeCatalog}
	}
	if !req.IncludeIssues {
		q.IssueTypes = []string{store.IssueTypeName, store.CommentTypeName}
	}

	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		w.Header().Set("Retry-After", "30")
		packExportRefuse(w, http.StatusTooManyRequests, fmt.Sprintf("%d exports are running, which is as many as this instance runs at a time; try again when one has ended", cap(h.slots)))
		return
	}
	// One row for the export, written before the answer: it is the trace of
	// the export and what it spends of the read budget.
	meta, _ := json.Marshal(map[string]any{"pack_export": map[string]any{
		"name": req.Name, "scope": req.Scope, "ceiling": ceiling, "dry_run": req.DryRun,
		"include_derived": req.IncludeDerived, "include_issues": req.IncludeIssues, "links_outward": req.LinksOutward,
	}})
	if err := store.BookPackExport(ctx, h.pool, ar.ApiKeyID, meta); err != nil {
		if reject := requestKeyGoneReject(err); reject != nil {
			writeJSONReject(w, reject)
			return
		}
		internalError(w, ctx, "pack export: book the export", err)
		return
	}

	// From here on the answer is the stream: a failure is its error line.
	w.Header().Set("Content-Type", packexport.ContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	var end packexport.End
	emit := func(line packexport.Line) error {
		_ = rc.SetWriteDeadline(time.Now().Add(packExportWriteWindow))
		if err := packexport.Encode(w, line); err != nil {
			return err
		}
		switch line.Kind {
		case packexport.KindHead:
			// The status and the head reach the client before the first
			// statement over the blocks runs, not when a buffer is full.
			return rc.Flush()
		case packexport.KindEnd:
			end = *line.End
		}
		return nil
	}
	err = ExportPack(ctx, h.pool, q, packExportIdentity{Name: req.Name, Tenant: tenant, DryRun: req.DryRun, LinksOutward: req.LinksOutward}, emit)
	if err != nil {
		logRequestError(ctx, "pack export: failed", "error", err, "request_id", RequestIDFromContext(ctx))
		_ = emit(packexport.Line{Kind: packexport.KindError, Error: "the export failed on the server; its log has the cause"})
	} else {
		slog.InfoContext(ctx, "pack export: answered", "api_key_id", ar.ApiKeyID, "scope", req.Scope, "name", req.Name,
			"ceiling", string(ceiling), "dry_run", req.DryRun, "blocks", end.Blocks, "links", end.Links, "left_out", end.LeftOut,
			"request_id", RequestIDFromContext(ctx))
	}
	_ = rc.Flush()
}

// exportTenant answers the tenant that owns scope when ar may export it: the
// key reads the scope, and it is an admin of that tenant. A scope no tenant
// owns is the server admin's. ok is false after a refusal was written.
func (h *PackExportHandler) exportTenant(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, scope string) (tenant string, ok bool) {
	if scope == "" {
		packExportRefuse(w, http.StatusBadRequest, "scope is required: a pack is taken from one scope")
		return "", false
	}
	// One answer for a scope the key does not read and for one that does not
	// exist: the route does not say which scopes there are.
	const refused = "this key does not export that scope: it takes a key that reads the scope and is an admin of the tenant that owns it"
	if !slices.Contains(ar.ReadScopes, scope) {
		packExportRefuse(w, http.StatusForbidden, refused)
		return "", false
	}
	tenant, _, owned, err := store.TenantOfScope(r.Context(), h.pool, scope)
	if err != nil {
		internalError(w, r.Context(), "pack export: tenant of the scope", err)
		return "", false
	}
	if owned && !ar.IsTenantAdminOf(tenant) || !owned && !ar.IsServerAdmin() {
		packExportRefuse(w, http.StatusForbidden, refused)
		return "", false
	}
	return tenant, true
}

// packExportIdentity is what names a pack beside its selection.
type packExportIdentity struct {
	// Name is the pack's name and Tenant the id of the tenant that owns the
	// scope, "" for a scope no tenant owns.
	Name, Tenant string
	DryRun       bool
	// LinksOutward lets the links and parents travel whose other block is
	// outside the pack; without it they are counted.
	LinksOutward bool
}

// The namespaces of the two identities a pack carries. Both are UUIDs of
// version 5 under the instance id, so the instance writes the same ones into
// every export and no reader learns the instance id from them.
const (
	packSourceLabel = "ctx-pack/source"
	packIDLabel     = "ctx-pack/id/"
)

// packIdentities derives the source pseudonym of the instance and the id of
// the pack name of tenant. Two tenants of one instance that export a pack of
// one name export two packs.
func packIdentities(instanceID, tenant, name string) (packID, source string, err error) {
	ns, err := uuid.Parse(instanceID)
	if err != nil {
		return "", "", fmt.Errorf("instance id: %w", err)
	}
	return uuid.NewSHA1(ns, []byte(packIDLabel+tenant+"/"+name)).String(), uuid.NewSHA1(ns, []byte(packSourceLabel)).String(), nil
}

// ExportPack reads one snapshot for q and hands emit the lines of the export
// in their order: the head, each block or its refusal, each link, the end. It
// is the whole of an export but the transport, so that another surface than
// the route answers the same pack. An error of emit ends it.
func ExportPack(ctx context.Context, pool *pgxpool.Pool, q store.PackExportQuery, id packExportIdentity, emit func(packexport.Line) error) error {
	return store.WithPackExportSnapshot(ctx, pool, q, func(snap *store.PackExportSnapshot) error {
		packID, source, err := packIdentities(snap.InstanceID, id.Tenant, id.Name)
		if err != nil {
			return err
		}
		if err := emit(packexport.Line{Kind: packexport.KindHead, Head: &packexport.Head{
			PackID: packID, Source: source, Ceiling: string(q.Ceiling.Max), CtxVersion: provenance.BuildVersion(),
			GeneratedAt: snap.At.UTC().Format("2006-01-02T15:04:05Z"), Scope: q.Scope,
		}}); err != nil {
			return err
		}
		leftOut, err := snap.LeftOut(ctx)
		if err != nil {
			return err
		}
		end := packexport.End{LeftOut: leftOut}
		refuse := func(r packexport.Refusal) error {
			end.LeftOut[r.Code]++
			return emit(packexport.Line{Kind: packexport.KindRefused, Refused: &r})
		}
		// The blocks the detector or the format refuses are selected rows, so
		// the statement of the links counts them in; their links fall here.
		refused := map[string]bool{}
		detect := q.Ceiling.Max != backends.SensCredentials
		err = snap.Blocks(ctx, func(row store.PackExportBlock) error {
			block, refusal := packExportBlock(row, detect)
			if refusal != nil {
				refused[row.ID] = true
				return refuse(*refusal)
			}
			// The level a block has on this instance is the higher of its own
			// and the floor of its scope; the target has no such floor.
			block.Sensitivity = string(config.ScopeFloor(q.Ceiling.Floor).Apply(backends.Sensitivity(row.Sensitivity), q.Scope))
			if row.ParentOutside && !id.LinksOutward {
				block.Parent = ""
				end.LeftOut[packexport.CodeParentOutside]++
			}
			if id.DryRun {
				block.Content = ""
			}
			end.Blocks++
			return emit(packexport.Line{Kind: packexport.KindBlock, Block: block})
		})
		if err != nil {
			return err
		}
		err = snap.Links(ctx, func(row store.PackExportLink) error {
			// The refused end first: links_outward would not write such a
			// link either, so it is not one of link_outside.
			if refused[row.Source] || refused[row.Target] {
				end.LeftOut[packexport.CodeLinkOfRefused]++
				return nil
			}
			if row.Outside && !id.LinksOutward {
				end.LeftOut[packexport.CodeLinkOutside]++
				return nil
			}
			link, detail := packExportLink(row)
			if detail != "" {
				return refuse(packexport.Refusal{ID: row.Source + " -> " + row.Target, Code: packexport.CodeUnrepresentable, Detail: detail})
			}
			if detail := packLinkSecret(link, detect); detail != "" {
				return refuse(packexport.Refusal{ID: row.Source + " -> " + row.Target, Code: packexport.CodeDetectorHit, Detail: detail})
			}
			end.Links++
			return emit(packexport.Line{Kind: packexport.KindLink, Link: link})
		})
		if err != nil {
			return err
		}
		return emit(packexport.Line{Kind: packexport.KindEnd, End: &end})
	})
}

// packExportBlock is row as a line of the export, or why it is refused.
func packExportBlock(row store.PackExportBlock, detect bool) (*packexport.Block, *packexport.Refusal) {
	refusal := func(code, detail string) (*packexport.Block, *packexport.Refusal) {
		return nil, &packexport.Refusal{ID: row.ID, Title: row.Title, Code: code, Detail: detail}
	}
	// A refusal for a secret names the block by its id alone: the title is
	// one of the texts the secret may stand in.
	secret := func(detail string) (*packexport.Block, *packexport.Refusal) {
		return nil, &packexport.Refusal{ID: row.ID, Code: packexport.CodeDetectorHit, Detail: detail}
	}
	if detect {
		for _, text := range append([]string{row.Content, row.Title, row.Category}, row.Tags...) {
			if m, hit := sensitivity.Scan(text); hit {
				return secret(m.Kind + ": " + m.Reason)
			}
		}
	}
	created, ok := packStamp(row.CreatedAt)
	if !ok {
		return refusal(packexport.CodeUnrepresentable, "created_at is outside the years 0001 to 9999")
	}
	updated, ok := packStamp(row.UpdatedAt)
	if !ok {
		return refusal(packexport.CodeUnrepresentable, "updated_at is outside the years 0001 to 9999")
	}
	metadata, err := packfmt.TravellingMetadata(row.Metadata)
	if err != nil {
		return refusal(packexport.CodeUnrepresentable, err.Error())
	}
	// The metadata that travels is text of the block as its content is.
	if detect {
		if detail := packJSONSecret(metadata); detail != "" {
			return secret("metadata: " + detail)
		}
	}
	return &packexport.Block{
		ID: row.ID, Category: row.Category, Title: row.Title, Tags: row.Tags, Type: row.Type,
		Sensitivity: row.Sensitivity, CreatedAt: created, UpdatedAt: updated, Parent: row.Parent,
		Metadata: metadata, Content: row.Content, Bytes: len(row.Content),
	}, nil
}

// packLinkSecret is what the credentials detector finds in the text a link
// carries beside its two ids, its rationale and its metadata, "" for nothing
// or when detect is off.
func packLinkSecret(link *packfmt.Link, detect bool) string {
	if !detect {
		return ""
	}
	if link.Rationale != nil {
		if m, hit := sensitivity.Scan(*link.Rationale); hit {
			return "rationale: " + m.Kind + ": " + m.Reason
		}
	}
	if detail := packJSONSecret(link.Metadata); detail != "" {
		return "metadata: " + detail
	}
	return ""
}

// packJSONSecret is what the credentials detector finds in a JSON value, ""
// for nothing: in its text as it is written, where a key and its value stand
// side by side, and in every key and every string of it as they read once
// decoded, where no escape of JSON stands between the detector and the text.
func packJSONSecret(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if m, hit := sensitivity.Scan(string(raw)); hit {
		return m.Kind + ": " + m.Reason
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return packValueSecret(value)
}

func packValueSecret(value any) string {
	scan := func(text string) string {
		if m, hit := sensitivity.Scan(text); hit {
			return m.Kind + ": " + m.Reason
		}
		return ""
	}
	switch v := value.(type) {
	case string:
		return scan(v)
	case []any:
		for _, item := range v {
			if detail := packValueSecret(item); detail != "" {
				return detail
			}
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if detail := scan(key); detail != "" {
				return detail
			}
			// A key and its string as one assignment, as a line of text
			// would hold them.
			if text, ok := v[key].(string); ok {
				if detail := scan(key + "=" + text); detail != "" {
					return detail
				}
				if detail := scan(key + ": " + text); detail != "" {
					return detail
				}
			}
			if detail := packValueSecret(v[key]); detail != "" {
				return detail
			}
		}
	}
	return ""
}

// packStamp is a time of the store in the format's spelling: "" for no time,
// and not ok for one the format cannot spell (infinity, a year outside 0001
// to 9999).
func packStamp(t pgtype.Timestamptz) (string, bool) {
	if !t.Valid {
		return "", true
	}
	if t.InfinityModifier != pgtype.Finite {
		return "", false
	}
	return packfmt.Stamp(t.Time)
}

// packUnit reads a REAL column's text as a value of 0 to 1.
func packUnit(text string) (*float64, bool) {
	v, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(v) || v < 0 || v > 1 {
		return nil, false
	}
	return &v, true
}

// packExportLink is row as a link of the format, or why the format has no
// spelling for it.
func packExportLink(row store.PackExportLink) (*packfmt.Link, string) {
	link := &packfmt.Link{Kind: packfmt.KindStructural, Source: row.Source, Target: row.Target, Relationship: row.Relationship}
	metadata, err := packfmt.TravellingMetadata(row.Metadata)
	if err != nil {
		return nil, err.Error()
	}
	if string(metadata) != "{}" {
		link.Metadata = metadata
	}
	if created, ok := packStamp(row.CreatedAt); !ok {
		return nil, "created_at is outside the years 0001 to 9999"
	} else if created != "" {
		link.CreatedAt = &created
	}
	if !row.Dream {
		link.Origin = &row.Origin
		if detail := packfmt.LinkFault(*link); detail != "" {
			return nil, detail
		}
		return link, ""
	}
	link.Kind = packfmt.KindDream
	var ok bool
	if link.Confidence, ok = packUnit(row.Confidence); !ok {
		return nil, fmt.Sprintf("confidence %.40q is not a value from 0 to 1", row.Confidence)
	}
	if link.RawConfidence, ok = packUnit(row.RawConfidence); !ok {
		return nil, fmt.Sprintf("raw_confidence %.40q is not a value from 0 to 1", row.RawConfidence)
	}
	link.Pinned, link.Rationale, link.DreamVersion = &row.Pinned, row.Rationale, &row.DreamVersion
	if detail := packfmt.LinkFault(*link); detail != "" {
		return nil, detail
	}
	return link, ""
}
