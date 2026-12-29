// Package digest builds topic maps from all context blocks.
// Deterministic clustering without LLM, output as pipe-delimited topic summaries.
package digest

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RunDigest builds a deterministic topic map (compact block index) for the given scope.
// Groups blocks by category, sorts alphabetically, and upserts as category=index, title=topic-map-{scope}.
// No LLM involved — purely deterministic.
//
// blocktypes (WF T4/T8) feeds BOTH the digest.include source sieve and the
// topic-map classify hook from ONE tenant-resolved snapshot per run. nil is
// a wiring bug and fails loudly (RunGuardBatch pattern) — since T8 the
// source query cannot run without the type allowlist.
//
// tenantScope (WF T12) is the iterating tenant's SCOPE — the key the policy
// overlay resolves against (config.SnapshotForTenant(bt.scope) twin). It is
// distinct from homeScope, which is the entitlement-clamped WRITE scope for the
// topic-map index title/row. Pre-T12 the registry ignored its argument, so the
// background loop passing homeScope was harmless; now the tenant key must be the
// tenant scope (default tenant → "_global" → base generation, unchanged).
//
// language is the corpus language (dream.language). It reaches only ONE byte of
// this package — the stub pointer of ModeStub — and it arrives as a PARAMETER
// rather than through a config read because .golangci.yml depguard bars
// internal/digest from importing internal/config. Empty or a German tag keeps
// the frozen German stub, every other tag renders English; both callers on the
// production path pass cfg.Dream.Language.
//
// The map is capped at maxMapBytes (issue #518): below the cap it is what it
// always was, above it says what it leaves out (see mapBuilder), and the run
// holds memory bounded by the cap rather than by the corpus. Result reports
// the map this run wrote; it is the zero value when the run wrote none (off,
// an unchanged stub, an empty source).
func RunDigest(ctx context.Context, pool *pgxpool.Pool, blocktypes *blocktype.Registry,
	mode, language, tenantScope, homeScope string, readScopes []string) (Result, error) {
	if blocktypes == nil {
		return Result{}, fmt.Errorf("digest: nil block-type registry (wiring bug)")
	}
	set := blocktypes.SnapshotForTenant(ctx, tenantScope)

	// W-E: the mode decides BEFORE the source query. That order is the whole
	// point — the corpus scan (no LIMIT over the read window) is what makes the
	// linear map expensive at scale, so a mode that "only skips the line
	// building" would leave the expensive half in place.
	switch Normalize(mode) {
	case ModeOff:
		slog.Debug("digest: off, leaving the topic map untouched", "scope", homeScope)
		return Result{}, nil
	case ModeStub:
		id, err := writeStub(ctx, pool, set, homeScope, language)
		return Result{MapID: id}, err
	}

	// Block metadata (no content), sieved by digest.include (WF T8, design/01
	// §4.4 #13): an unregistered type is absent from the allowlist and
	// therefore fail-closed out of the topic-map source (§5.1).
	b := newMapBuilder(homeScope, maxMapBytes)
	if err := scanMapRows(ctx, pool, readScopes, set.DigestTypes(), b); err != nil {
		return Result{}, fmt.Errorf("digest: fetch meta: %w", err)
	}

	if b.blocks == 0 {
		slog.Info("digest: no blocks found, skipping", "scope", homeScope)
		return Result{}, nil
	}

	date := time.Now().UTC().Format("2006-01-02")
	m := b.render(date)
	indexContent := m.text

	// Upsert as block: category=index, title=topic-map-{scope}.
	// Welle 47 (W47-NEU-A): the metadata KEY is_meta=true (classify INPUT —
	// the materialised column fell with M075/T9) plus a
	// ClassifyBlockAfterUpsert call route the topic-map through the Welle-44
	// hook → type_name='system-meta'. This keeps the topic-map out of retrieval (historically
	// the M036/M048 hard-exclude literal; since M073/T5+T6 the system-meta
	// policy is retrieval=excluded, so the type is simply absent from every
	// visibility allowlist) instead of letting it slot-steal retrieval
	// candidates (CRAG Phase 6 found 5/10 movie queries pulled
	// topic-map-private into top-5).
	indexTitle := mapTitlePrefix + homeScope
	indexTags := []string{"index", "topic-map", homeScope, "auto-generated"}
	indexMetadata := map[string]any{
		"source":         "context-digest",
		"is_meta":        true,
		"generated_at":   date,
		"scope":          homeScope,
		"block_count":    m.blocks,
		"category_count": m.categories,
	}
	if m.truncated {
		indexMetadata["truncated"] = true
		indexMetadata["listed_blocks"] = m.listed
	}

	block, err := store.UpsertBlock(ctx, pool, mapCategoryName, indexTitle, indexContent, indexTags, indexMetadata, homeScope, true, store.SensitivityWrite{}, "")
	if err != nil {
		return Result{}, fmt.Errorf("digest: upsert topic map: %w", err)
	}

	// Welle 44 / WF T4 hook: classify type_name from the registry snapshot
	// (the run's ONE tenant-resolved set, WF T8). The topic-map's metadata
	// key is_meta=true makes the system-meta rule fire. Idempotent — re-runs
	// of RunDigest are no-ops at this layer.
	if err := classifyAfterCommit(ctx, pool, set, block); err != nil {
		// Non-fatal: the topic-map block exists, classification can be retried
		// next cycle. Log + continue rather than fail the whole digest.
		slog.Warn("digest: topic map auto-classify failed", "error", err, "block_id", block.ID)
	}

	slog.Info("digest: topic map updated",
		"scope", homeScope,
		"blocks", m.blocks,
		"categories", m.categories,
		"content_length", len(indexContent),
		"listed_blocks", m.listed,
		"truncated", m.truncated,
	)

	return Result{Listed: m.listed, Truncated: m.truncated, MapID: block.ID}, nil
}

// mapCategoryName and mapTitlePrefix + scope are the category and the title of the
// topic map of a scope; the map lies in that scope.
const (
	mapCategoryName = "index"
	mapTitlePrefix  = "topic-map-"
)

// MapsAmong returns which of the blocks ids are a topic map: a live block with
// the category, the title and the scope a run writes one under. A map that was
// moved to another scope, renamed or archived by hand is none, and the next
// run writes a new one.
func MapsAmong(ctx context.Context, pool *pgxpool.Pool, ids []string) (map[string]bool, error) {
	rows, err := pool.Query(ctx, `SELECT id::text FROM context_blocks
		WHERE id = ANY($1::uuid[]) AND NOT is_archived AND category = $2 AND title = $3 || scope`,
		ids, mapCategoryName, mapTitlePrefix)
	if err != nil {
		return nil, fmt.Errorf("digest: read topic maps: %w", err)
	}
	defer rows.Close()
	maps := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("digest: read topic maps: %w", err)
		}
		maps[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("digest: read topic maps: %w", err)
	}
	return maps, nil
}

// Result is what a run wrote into the topic map.
type Result struct {
	Listed    int  // blocks the map lists by line
	Truncated bool // the map lists fewer blocks than its source holds (maxMapBytes)
	// MapID is the id of the topic map's block when the run wrote it, a full
	// map or the stub, and "" when it wrote none. The background digest knows
	// its own writes by it (issue #525): the write notifies like any other.
	MapID string
}

// classifyFollowUpTimeout bounds the type classification after a topic map's
// upsert. The map is committed, so the classification no longer ends with the
// caller's context — a client that leaves POST /api/digest, the scheduler's
// shutdown — and this bound ends it instead (issue #453): the HTTP drain and
// the scheduler's Wait wait for it no longer than this. Half the handlers'
// follow-up bound (internal/handler followUpTimeout, 10 s), because POST
// /api/digest runs this classification and the root map's
// (rootmap.classifyFollowUpTimeout) in one request and their sum has to stay
// inside ctxd's 15 s HTTP drain. A constant of this package: it may import
// neither internal/config (depguard) nor internal/handler (which imports it).
const classifyFollowUpTimeout = 5 * time.Second

// classifyAfterCommit classifies a written topic map and writes its date rows
// (store.RefreshMapTemporal), on ctx's values but not its cancellation, both
// within classifyFollowUpTimeout. It returns the classification's error; that
// of the rows is logged.
func classifyAfterCommit(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, block *store.Block) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), classifyFollowUpTimeout)
	defer cancel()
	_, err := store.ClassifyBlockAfterUpsert(ctx, pool, set, block.ID, block.Title, block.Metadata)
	if terr := store.RefreshMapTemporal(ctx, pool, block); terr != nil {
		slog.Warn("digest: topic map date rows failed", "error", terr, "block_id", block.ID)
	}
	return err
}

// Digest modes (design/02 §4.6, wave W-E). See config.DigestConfig for what
// each one is FOR; this is the vocabulary the pipeline speaks.
const (
	ModeFull = "full"
	ModeStub = "stub"
	ModeOff  = "off"
)

// Normalize maps a configured mode onto the vocabulary, falling back to `full`.
//
// Fail-closed here means falling back to the BEHAVIOUR THAT EXISTS: a typo in
// the mode must never silently stop the topic map (which `off` would) — the
// operator would find out weeks later from a block that stopped moving. The
// fallback is loud in the log and the key is hot, so the correction costs a
// settings write, not a deploy.
func Normalize(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ModeStub:
		return ModeStub
	case ModeOff:
		return ModeOff
	case ModeFull, "":
		return ModeFull
	default:
		slog.Warn("digest: unknown digest.mode, falling back to full", "mode", mode)
		return ModeFull
	}
}

// stubLanguage reduces a dream.language value to its primary subtag, the same
// reduction util.PrimaryLanguageSubtag and rootmap.mapLanguage apply. A LOCAL
// copy: what kept it local was the bar on importing internal/config (depguard
// config-layering), and that reason does not reach internal/util — folding it
// into util.PrimaryLanguageSubtag is open work. The language SURFACE stays
// deliberately unshared between the packages that render text — only the KEY
// is (E3-01, one language knob per corpus).
func stubLanguage(lang string) string {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if i := strings.IndexByte(lang, '-'); i >= 0 {
		lang = lang[:i]
	}
	return lang
}

// stubText is the ~300 B pointer the linear map becomes. It is a CONSTANT
// shape on purpose: no wall clock, no counts, nothing that moves. A stub that
// re-renders differently every minute would trade an 80 KB rewrite per cycle
// for a 300 B one — smaller, but the same pointless write, and the content
// comparison below could not skip it.
//
// The language is the only thing that varies, and it varies at most once per
// corpus: the empty tag and every German tag keep the byte-frozen German stub
// (no live block is rewritten), every other tag renders English — the same two
// tables and the same primary-subtag rule the root map it points AT uses. A
// pointer that speaks a different language than its target would be a worse
// forwarding address than none.
//
// What survives translation verbatim: the two CLI lines. They are commands, and
// a translated command does not run.
//
// The search is a listing by the root map's own tags and not a text search. The
// title is one word to the full-text index, which "root-map" does not match, and
// a text search without types leaves the map out where
// search.leave_out_never_ranked is on. By the type alone the maps of every scope
// the caller reads share one page, newest first.
func stubText(homeScope, language string) string {
	if lang := stubLanguage(language); lang != "" && lang != "de" {
		return "This map has been superseded.\n" +
			"The root map of this scope is called: root-map-" + homeScope + "\n" +
			"  ctx search index tags_all:root-map," + homeScope + "    ·    ctx get <id from the result list>\n" +
			"It groups by topic clusters (Louvain over the dream graph) rather than by\n" +
			"category and is capped at ~15 KB. Produced by the overview rebuild cycle.\n"
	}
	return "Diese Karte wurde abgelöst.\n" +
		"Die Wurzel-Map dieses Scopes heißt: root-map-" + homeScope + "\n" +
		"  ctx search index tags_all:root-map," + homeScope + "    ·    ctx get <id aus der Trefferliste>\n" +
		"Sie gliedert nach Themen-Clustern (Louvain über den Dream-Graphen) statt nach\n" +
		"Kategorien und ist auf ~15 KB gedeckelt. Erzeugt am Overview-Rebuild-Zyklus.\n"
}

// writeStub replaces the linear map with the pointer — the ONLY write of stub
// mode, and only when the text is not already there. It returns the id of the
// block it wrote, "" when it wrote none.
//
// Why a stub rather than archiving the block: an archived block is gone from
// `ctx get` and `ctx search`, so every consumer that looks the map up by its
// title or its tags would find nothing AND no hint where to go instead. 300 B is the cheapest possible
// forwarding address, and it reaches the consumers exactly where they search
// (E2-02/E9-02 — the stub carries the transition; archiving the two dead
// scope blocks is its own decided wave).
func writeStub(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, homeScope, language string) (string, error) {
	title := mapTitlePrefix + homeScope
	text := stubText(homeScope, language)

	old, found, err := store.MapBlockContent(ctx, pool, mapCategoryName, title, homeScope)
	if err != nil {
		return "", fmt.Errorf("digest: read topic map: %w", err)
	}
	if found && old.Content == text {
		slog.Debug("digest: stub unchanged", "scope", homeScope)
		return "", nil
	}

	block, err := store.UpsertBlock(ctx, pool, mapCategoryName, title, text,
		[]string{"index", "topic-map", homeScope, "auto-generated", "superseded"},
		map[string]any{
			"source":        "context-digest",
			"is_meta":       true,
			"mode":          ModeStub,
			"superseded_by": "root-map-" + homeScope,
			"scope":         homeScope,
		},
		homeScope, true, store.SensitivityWrite{}, "")
	if err != nil {
		return "", fmt.Errorf("digest: upsert topic map stub: %w", err)
	}

	// Same classify hook as the full map: is_meta=true keeps the stub on
	// system-meta, so it stays out of retrieval and inside the browse channel
	// that makes it findable at all.
	if err := classifyAfterCommit(ctx, pool, set, block); err != nil {
		slog.Warn("digest: stub auto-classify failed", "error", err, "block_id", block.ID)
	}
	slog.Info("digest: topic map replaced by stub", "scope", homeScope, "content_length", len(text))
	return block.ID, nil
}

// The map's source is read in two steps, in one snapshot (issue #525). The
// block counters say how many blocks each category holds in each scope of the
// read window, of the types the digest includes (store.CategoryCounts); from
// them follows how many lines of a category any map of this budget can list
// (mapBuilder.linesPerCategory), and mapSourceQuery reads that many titles, the
// first by their bytes, per scope and category. So a run costs the lines a map
// can show and the window's categories, not the window's blocks: read whole, the
// source took 0.9 s at 1 M blocks and 2.4 s at 3 M.
//
// mapSourceQuery takes the pairs of scope and category ($1, $2), the types ($3)
// and the lines per pair ($4). Each pair is one range of the identity's index
// (store.LiveIdentitySQL), which holds what the map shows of a block, titles in
// the order of their bytes. The rows come grouped by category, the one property
// of the order the builder relies on (mapBuilder.add); it orders categories, and
// titles within a category, by bytes with the id as the last key itself
// (renderFull, lineBefore). No comparison of the statement asks for the
// database's collation: under a glibc locale 1,500 titles of 70 emoji took
// 15.6 s to sort there, against 7 ms by bytes.
const mapSourceQuery = `SELECT r.id, r.title, r.category, r.scope
		FROM unnest($1::text[], $2::text[]) AS p(scope, category)
		CROSS JOIN LATERAL (
			SELECT id, title, category, scope FROM context_blocks
			 WHERE (scope, category COLLATE "C") >= (p.scope, p.category)
			   AND (scope, category COLLATE "C") <= (p.scope, p.category)
			   AND NOT is_archived AND type_name = ANY($3::text[])
			 ORDER BY scope, category COLLATE "C", title COLLATE "C"
			 LIMIT $4) r
		ORDER BY r.category COLLATE "C"`

// scanMapRows streams the source of the map into b, restricted to the
// digest.include type allowlist (WF T8). digestTypes is a code-owned bind value
// from the run's policy snapshot, never user input; an empty list is legitimate
// policy ("nothing digests") and yields no rows.
func scanMapRows(ctx context.Context, pool *pgxpool.Pool, readScopes, digestTypes []string, b *mapBuilder) error {
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	return pgxdb.WriteOpts(ctx, pool, opts, pgxdb.At("read map source"), func(tx pgx.Tx) error {
		counts, err := store.CategoryCounts(ctx, tx, readScopes, digestTypes)
		if err != nil {
			return err
		}
		if len(counts) == 0 {
			return nil
		}
		scopes, categories := make([]string, len(counts)), make([]string, len(counts))
		for i, c := range counts {
			scopes[i], categories[i] = c.Scope, c.Category
		}
		src := newMapSource(b, counts)
		rows, err := tx.Query(ctx, mapSourceQuery, scopes, categories, digestTypes, src.lines)
		if err != nil {
			return fmt.Errorf("query block meta: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r mapRow
			if err := rows.Scan(&r.id, &r.title, &r.category, &r.scope); err != nil {
				return fmt.Errorf("scan block meta: %w", err)
			}
			src.add(r)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("rows error: %w", err)
		}
		src.finish()
		return nil
	})
}
