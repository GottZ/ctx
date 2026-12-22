// Package embedcache persists computed embeddings keyed by (text_hash, model),
// avoiding re-computation for repeated inputs. Primary hit-path: Dream-Keyword
// embeddings across cycles, query embeddings for repeated user queries.
//
// Cache reads update last_access and hit_count in the same UPDATE statement
// so eviction can prune by recency without a separate touch path.
//
// Source: https://github.com/GottZ/ctx
package embedcache

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
)

// previewLen caps the stored text_preview column — just enough to recognise
// entries when inspecting the table, not enough to reconstruct prompts.
const previewLen = 200

// HashKey derives the cache key from the side (query or document), the
// prefix text the answering model embeds that side under (embed.PrefixFor)
// and the raw text. The side keeps a query embedding from colliding with a
// document embedding of the same string; the prefix text keeps a changed
// prefix from ever answering with a vector of the old one — the model is the
// second key column, the prefix is not, and a register row's prefixes
// (migration 200) belong to the model's vector space like its name does.
//
// A key made with the side's built-in prefix (embed.Prefix.Builtin) is the
// key of before migration 200, byte for byte: sha256(side, 0, text). Every
// cached vector of that time was made with the built-in prefix, so those
// entries stay valid for every model without a register prefix. Any other
// prefix text gives sha256(side, 1, len(prefix) as 8 bytes big-endian,
// prefix, text): the second byte separates the two forms, the length makes
// (prefix, text) unambiguous.
//
// Exported for the recall_check sampler (internal/recall, design/01 §4.2.2),
// which joins real logged query texts against this cache without ever
// computing an embedding itself — under the prefix of the model it joins on.
func HashKey(prefix embed.Prefix, prefixText, text string) []byte {
	h := sha256.New()
	h.Write([]byte{byte(prefix)})
	if prefixText == prefix.Builtin() {
		h.Write([]byte{0})
	} else {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(prefixText)))
		h.Write([]byte{1})
		h.Write(n[:])
		h.Write([]byte(prefixText))
	}
	h.Write([]byte(text))
	return h.Sum(nil)
}

// ReportFunc is the pool health feedback — see backends.ReportFunc. The
// embed path takes it as a parameter and stays free of pool state; naming
// the pool's own type is what lets a reporter cross between the chat and the
// embed family without a conversion.
type ReportFunc = backends.ReportFunc

// Admission is the embed sequence's name for dispatch.Admission — the ONE
// process-wide dispatch admitter (I-D1) bound to the CALLER's class: query
// embed interactive, query-path backfill interactive per E-U5(a), scheduler
// backfill and dream keyword embeds background (design/01 §4.6 N3). It is a
// defined type, not an alias, because acquire below belongs to the embed
// sequence: it deliberately carries NO deadline hint and names embedcache in
// the nil-admitter error. Go allows methods only in the package that defines
// the type; the struct shape lives in dispatch and is therefore identical to
// llm.Admission by construction — embedcache still does not import llm.
type Admission dispatch.Admission

// AdmissionError is dispatch.AdmissionError: a failed embed acquire carries
// the K9 rejection telemetry — the rejected target and the futile wait — so
// llm.RecordRejection can attribute the rejection line (MW11, design/05
// §3.2). Since it is the SAME type the chat walk raises, that attribution
// needs one extraction branch instead of one per pipeline family.
type AdmissionError = dispatch.AdmissionError

// acquire leases one wire attempt on the backend's physical origin. The
// embed path deliberately carries NO deadline hint (embed.go: wire timeout
// removed in Welle 49; the reaper's lease_max_age fallback covers a leaked
// lease — design/01 §4.4).
func (a Admission) acquire(ctx context.Context, b *backends.Backend, role string) (*dispatch.Lease, context.Context, error) {
	if a.Admitter == nil {
		return nil, nil, &AdmissionError{Err: fmt.Errorf("embedcache: %s call site without dispatch admitter (I-D1)", role)}
	}
	enqueued := time.Now()
	// MW4 (design/03 §4.1.1): no principal parameter — the dispatcher
	// derives it from the request ctx flowing into this acquire.
	lease, runCtx, err := a.Admitter.Acquire(ctx, dispatch.Request{
		Target: dispatch.Target{Origin: b.Host}, // Acquire normalizes defensively (design/01 §4.3)
		Class:  a.Class,
		Role:   role,
	})
	if err != nil {
		return nil, nil, &AdmissionError{Err: err, Backend: b.Name, Host: b.Host, WaitMs: time.Since(enqueued).Milliseconds()}
	}
	return lease, runCtx, nil
}

// hasModelFor is the usable rule of the embed walk: a row that resolves a
// model for the key (a row without one is skipped as no_model).
func hasModelFor(role string) func(*backends.Backend) bool {
	return func(b *backends.Backend) bool { return b.ModelFor(role).Model != "" }
}

// acquireAt leases step i of an embed chain walk (balance.md): the members
// of chain[i]'s group (backends.Balanced — same priority, model under role
// and scope, the rows that sit out left aside) are the candidates of one
// dispatch.AcquireAmong; the admitted member is moved to chain[i]
// (backends.MoveTo), so the rest of the walk is the walk it always was. A
// group of one is acquire itself. chain is the walk's own copy.
func (a Admission) acquireAt(ctx context.Context, chain []backends.Backend, i int, role, affinity string) (*dispatch.Lease, context.Context, error) {
	members, stages := backends.Balanced(chain, i, role, hasModelFor(role), affinity)
	if len(members) == 1 && members[0] == i {
		return a.acquire(ctx, &chain[i], role)
	}
	if a.Admitter == nil {
		return nil, nil, &AdmissionError{Err: fmt.Errorf("embedcache: %s call site without dispatch admitter (I-D1)", role)}
	}
	cands := make([]dispatch.Candidate, len(members))
	for k, j := range members {
		cands[k] = dispatch.Candidate{Stage: stages[k], Request: dispatch.Request{
			Target: dispatch.Target{Origin: chain[j].Host},
			Class:  a.Class,
			Role:   role,
		}}
	}
	enqueued := time.Now()
	k, lease, runCtx, err := dispatch.AcquireAmong(ctx, a.Admitter, cands)
	if err != nil {
		b := &chain[members[max(k, 0)]]
		return nil, nil, &AdmissionError{Err: err, Backend: b.Name, Host: b.Host, WaitMs: time.Since(enqueued).Milliseconds()}
	}
	backends.MoveTo(chain, members[k], i)
	return lease, runCtx, nil
}

// WireAttempt is one tried backend of an embed wire-call sequence — see
// llmlog.WireAttempt. The chat walk names the same type (as ChainAttempt),
// which is what keeps metadata.chain ONE vocabulary across pipelines.
// llm.LogEmbedWire derives the MW10 telemetry columns from the row-defining
// attempt (design/05 §3.2) and stores the slice as metadata.chain.
type WireAttempt = llmlog.WireAttempt

// cacheProbe is the cache fast-path lookup, a package var as a test seam
// (pattern: the dream package's chatJSON seam): the I-D1 cache-hit clause —
// a hit contacts no backend and acquires NO lease — needs a DB-free negative
// probe. UPDATE ... RETURNING is atomic; no race with concurrent hits. Any
// non-hit (nil pool, ErrNoRows, unexpected DB error) reports a miss — cache
// failures must never block the hot path.
var cacheProbe = func(ctx context.Context, pool *pgxpool.Pool, key []byte, model string) ([]float32, bool) {
	if pool == nil || model == "" {
		return nil, false
	}
	var cached pgvector.Vector
	err := pool.QueryRow(ctx,
		`UPDATE context_embed_cache
		SET hit_count = hit_count + 1, last_access = now()
		WHERE text_hash = $1 AND model = $2
		RETURNING embedding`,
		key, model,
	).Scan(&cached)
	if err != nil {
		return nil, false
	}
	return cached.Slice(), true
}

// cacheWriteHook runs between an embed's answer and its cache write: a test
// seam for a coupled topology change and its flush in that window (issue
// #754); nil in production.
var cacheWriteHook func()

// feedsEmbedCacheNow is the check of an answering row after its cache write
// (Backend.FeedsEmbedCacheNow); a package var as a test seam, so a test can
// see what the table holds when the check runs.
var feedsEmbedCacheNow = (*backends.Backend).FeedsEmbedCacheNow

// dropRowTimeout bounds the delete of a cache row whose host the topology no
// longer has.
const dropRowTimeout = 5 * time.Second

// PeekByHash is the TOUCH-FREE cache read for the recall_check sampler
// (design/01 §4.2.2): a plain SELECT, deliberately NOT the cacheProbe
// UPDATE...RETURNING path above. Two reasons the probe must never touch:
// (a) the recall arm's §5.4 pledge is "the only write of a run is the
// context_recall_runs insert" — a hit_count/last_access touch would break
// it; (b) a touch would refresh last_access of every sampled entry on every
// 24h run, making the sample eviction-immune: the cache composition would
// drift toward the measurement's own query set (self-reinforcing sample —
// measurement distorting the measured). Returns (nil, false, nil) on a miss;
// a non-ErrNoRows failure is surfaced, not swallowed, because the sampler
// (unlike the hot query path) wants to know when the cache is unreadable.
func PeekByHash(ctx context.Context, q pgxdb.Rower, hash []byte, model string) ([]float32, bool, error) {
	var cached pgvector.Vector
	err := q.QueryRow(ctx,
		`SELECT embedding FROM context_embed_cache WHERE text_hash = $1 AND model = $2`,
		hash, model,
	).Scan(&cached)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("embedcache: peek by hash: %w", err)
	}
	return cached.Slice(), true, nil
}

// cacheable reports whether a backend may read from or write to the shared
// embed cache: only the operator's _global rows (and the test-only unscoped
// row). See the probe comment in EmbedChain.
func cacheable(b *backends.Backend) bool {
	return b.Scope == "" || b.Scope == backends.GlobalScope
}

// EmbedChain is the chained Embed (F3-P3): cache first (keyed on the FIRST
// backend's resolved model — the chain's preferred model), then wire attempts
// over the chain with Classify deciding continuation. role resolves the
// per-backend model via ModelFor (pool rows carry model_map, not the F1 Model
// field). wired=false on a cache hit — a hit contacts no backend, is no
// egress, and must produce NO llmlog row (§2.7.3 row semantics: one row per
// actual WIRE call). served names the answering backend; attempts counts wire
// tries for llmlog. A 429's Retry-After reaches the pool with its failure,
// as on the chat walks (F-W10).
//
// MW5 admission (design/01 §4.6 N3): each wire attempt runs under its own
// lease on the attempt's physical origin, acquired immediately before the
// embed call with a FRESH queue position — a multi-call consumer (the
// backfill loops) therefore holds no standing reservation across calls, which
// is exactly the E-U5(a) structural overtake: a younger interactive query
// embed passes the waiting backfill rest between two of its acquires. The
// cache-hit fast path stays lease-free (I-D1). A failed acquire is TERMINAL
// (doctrine §4.3): no attempt entry, no Classify, no health report — and
// wired stays false unless an earlier attempt DID reach the wire, so the
// caller's llmlog gate keeps the no-wire-no-row semantics (the background
// callers hook llm.RecordRejection on that path for the K9 line, MW11). A
// successful attempt charges the backend-reported prompt tokens into the
// lease before release (MW22/C1); a backend without counts stays uncharged.
//
// MW11 telemetry (design/05 §4.4a/§4.4b): attempts carries per attempt the
// lease wait (admitted − enqueued, the single queue_wait_ms source) and the
// wait-free wire span — the old caller-side clock spanned acquire+call and
// would have double-counted the wait under enforcement. §4.4c abort rule:
// a dispatcher-canceled attempt (cause ErrPreempted/ErrReaped on the lease's
// runCtx) is TERMINAL — no failover onto following links and no report()
// (the pool health state is shared with interactive, B-R9) — and carries the
// abort kind as its class.
func EmbedChain(ctx context.Context, pool *pgxpool.Pool, chain []backends.Backend, role, text string, prefix embed.Prefix, report ReportFunc, adm Admission) (vec []float32, served *backends.Backend, attempts []WireAttempt, wired bool, err error) {
	if len(chain) == 0 {
		return nil, nil, nil, false, fmt.Errorf("embedcache: chain is empty")
	}

	// The cache is the OPERATOR's: context_embed_cache keys on (text_hash,
	// model) across every tenant, and the model name is a free field on a
	// tenant-admin's pool row. Only a _global-scoped backend may serve a probe
	// or write a row (cacheable) — a tenant row that could name the operator's
	// model and return crafted vectors would otherwise poison every tenant's
	// retrieval (first writer wins), and its cache-miss call would tell that
	// tenant whether anyone had embedded the exact text before (GHSA
	// 2026-10-31 §8). Tenant rows go straight to the wire, every time.
	//
	// The probe keys on the chain head's model and the prefix that model
	// embeds the side under; a write keys on the model that answered and ITS
	// prefix (a fallback row resolves its own model, and with it its own
	// register row) — the key always names the prefix the cached vector was
	// made with.
	if cacheable(&chain[0]) {
		head := chain[0].ModelFor(role).Model
		key := HashKey(prefix, embed.PrefixFor(&chain[0], head, prefix), text)
		if cached, hit := cacheProbe(ctx, pool, key, head); hit {
			return cached, nil, nil, false, nil
		}
	}

	// The walk may move a row forward (equal-priority balance, acquireAt):
	// it walks its own copy, never the caller's slice.
	chain = slices.Clone(chain)
	affinity := backends.AffinityFrom(ctx)
	var lastErr error
	// How the walk goes on after a failed attempt (backends.Onward, F-W10):
	// the rest can shrink after a busy answer, so the loop reads len(chain).
	onward := backends.NewOnward(role, adm.Class)
	for i := 0; i < len(chain); i++ {
		if chain[i].ModelFor(role).Model == "" {
			attempts = append(attempts, WireAttempt{Backend: chain[i].Name, Class: "no_model"})
			lastErr = fmt.Errorf("embedcache: backend %s has no model for role %s", chain[i].Name, role)
			continue
		}

		// The lease of this step goes to the member of chain[i]'s group the
		// dispatcher picks, which then stands at chain[i] (acquireAt).
		lease, runCtx, admErr := adm.acquireAt(ctx, chain, i, role, affinity)
		if admErr != nil {
			return nil, nil, attempts, wired, fmt.Errorf("embedcache: admission: %w", admErr)
		}
		b := chain[i] // copy: the model resolves per role without mutating the snapshot
		b.Model = b.ModelFor(role).Model
		// Lease wait of THIS attempt, captured before the wire call; the
		// pass-through state yields a real 0 (design/05 §3.2, B-R4).
		waitMs := lease.WaitDur().Milliseconds()
		start := time.Now()
		var okTokens int
		callCtx := archiveAttempt(ctx, runCtx, &b, i, prefix)
		v, werr := func() ([]float32, error) {
			// defer is the only allowed release form (B1: panic-safe).
			defer lease.Release()
			v, ptoks, werr := embed.Embed(callCtx, b, text, prefix)
			if werr == nil && ptoks > 0 {
				// Embeds charge their prompt side only (C1); booked at Release.
				lease.ReportUsage(dispatch.Usage{PromptTokens: ptoks})
				okTokens = ptoks // D1(a): also carried onto the llmlog row
			}
			return v, werr
		}()
		elapsed := time.Since(start).Milliseconds()
		wired = true
		if werr == nil {
			attempts = append(attempts, WireAttempt{Backend: b.Name, Class: "ok", Ms: elapsed, WaitMs: waitMs, PromptTokens: okTokens})
			if report != nil {
				report(b.ID, backends.ClassOK, 0)
			}
			if pool != nil && cacheable(&b) {
				preview := text
				if len(preview) > previewLen {
					preview = preview[:previewLen]
				}
				key := HashKey(prefix, embed.PrefixFor(&b, b.Model, prefix), text)
				if cacheWriteHook != nil {
					cacheWriteHook()
				}
				_, _ = pool.Exec(ctx,
					`INSERT INTO context_embed_cache
						(text_hash, model, embedding, text_preview)
					VALUES ($1, $2, $3, $4)
					ON CONFLICT (text_hash, model) DO UPDATE SET
						hit_count   = context_embed_cache.hit_count + 1,
						last_access = now()`,
					key, b.Model, pgvector.NewVector(v), preview,
				)
				// The chain may be older than a coupled change of the
				// topology (a host or protocol moved, a profile ejected the
				// row) and the flush that change brought (issue #754): a
				// dream keyword loop walks one chain for a whole block, a
				// query embed one for its request. Checked AFTER the write
				// has committed, against the pool's current snapshot: a
				// snapshot read here that does not have the change yet is
				// replaced, and flushed after, only once this row is
				// committed, so the flush removes it; a snapshot that has it
				// shows the row's host gone, and the row is dropped here. A
				// row under the same key that another embed wrote goes too:
				// one miss more, never a vector of a host the cache no
				// longer holds.
				// The delete runs on a context of its own: the caller's may
				// end right after the write committed (a client that went
				// away), and the row would stay for good, since every hit
				// refreshes last_access.
				if !feedsEmbedCacheNow(&b) {
					dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dropRowTimeout)
					_, derr := pool.Exec(dctx,
						`DELETE FROM context_embed_cache WHERE text_hash = $1 AND model = $2`, key, b.Model)
					cancel()
					if derr != nil {
						slog.Warn("embedcache: dropping the row of a host the topology no longer has failed — its vector stays until the next coupled flush",
							"backend", b.Name, "model", b.Model, "error", derr)
					}
				}
			}
			return v, &chain[i], attempts, true, nil
		}
		lastErr = werr
		// §4.4c abort rule (MW11 — BEFORE the generic Classify): terminal,
		// no health report, abort kind instead of the generic class.
		if abort := llmlog.AbortClass(runCtx); abort != "" {
			attempts = append(attempts, WireAttempt{Backend: b.Name, Class: abort, Ms: elapsed, WaitMs: waitMs})
			return nil, nil, attempts, true, lastErr
		}
		class := backends.Classify(werr, b.ProviderClass)
		attempts = append(attempts, WireAttempt{Backend: b.Name, Class: class.String(), Ms: elapsed, WaitMs: waitMs})
		if report != nil && class.Reports() {
			// The Retry-After of a 429 sets the cooldown (a busy peer's its
			// busy hint) like on the chat walks — not the class default
			// (design/04 §4.4 "Embed-Walk").
			report(b.ID, class, backends.RetryAfterOf(werr))
		}
		if ctx.Err() != nil {
			return nil, nil, attempts, true, lastErr
		}
		var stop error
		if chain, stop = onward.After(chain, i, class, werr); stop != nil {
			return nil, nil, attempts, true, stop
		}
	}
	return nil, nil, attempts, wired, onward.Exhausted(fmt.Errorf("embedcache: chain exhausted: %w", lastErr))
}

// archiveAttempt is the context an embed wire attempt runs in: runCtx, the
// attempt's lease context, carrying the call context of ctx (the caller's,
// callarchive.WithSite) and the attempt's — the row it went to, its place
// in the walk, the model and the options its request was built and its
// answer read with (embed.ArchiveDecode), as ChatChainVia sets them on a
// chat attempt (#680 layer 3). The call is put on runCtx itself: a lease
// handed through from a unit the caller acquired before (the backfill's
// guard, EmbedBatchOn's units) runs on a context of its own; so is the
// refusal a call site got in place of a call context, for the recorder to
// count the attempt under its reason. Without either runCtx is returned as
// it is.
func archiveAttempt(ctx, runCtx context.Context, b *backends.Backend, index int, prefix embed.Prefix) context.Context {
	callCtx, call := callarchive.Onto(runCtx, ctx)
	if call == nil {
		return callCtx
	}
	return callarchive.WithAttempt(callCtx, &callarchive.Attempt{
		Backend: b.Name, Index: index, ProviderClass: b.ProviderClass, Model: b.Model,
		Decode: embed.ArchiveDecode(b, b.Model, prefix),
	})
}

// Flush drops the ENTIRE cache. Called when an embed-cache-coupled config
// value changes (embed/dream_embed host or protocol, X2): the cache keys only
// on (text_hash, model), so vectors computed by the OLD backend would
// otherwise be served against documents embedded by the new one (cosine
// 0.997 != 1.0 measured — silent retrieval degradation, R5). Returns the
// number of rows removed.
func Flush(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	tag, err := pool.Exec(ctx, `DELETE FROM context_embed_cache`)
	if err != nil {
		return 0, fmt.Errorf("embedcache: flush: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Evict removes stale cache entries. Applies both a TTL (entries not accessed
// within ttl are dropped) and a size cap (if count exceeds maxRows, the
// least-recently-accessed rows are pruned to maxRows). Returns the count removed.
func Evict(ctx context.Context, pool *pgxpool.Pool, ttlDays int, maxRows int) (int64, error) {
	var removed int64

	if ttlDays > 0 {
		tag, err := pool.Exec(ctx,
			`DELETE FROM context_embed_cache WHERE last_access < now() - make_interval(days => $1)`,
			ttlDays,
		)
		if err != nil {
			return removed, fmt.Errorf("embedcache: ttl evict: %w", err)
		}
		removed += tag.RowsAffected()
	}

	if maxRows > 0 {
		tag, err := pool.Exec(ctx,
			`DELETE FROM context_embed_cache
			WHERE (text_hash, model) IN (
				SELECT text_hash, model FROM context_embed_cache
				ORDER BY last_access DESC, text_hash, model
				OFFSET $1
			)`,
			maxRows,
		)
		if err != nil {
			return removed, fmt.Errorf("embedcache: size evict: %w", err)
		}
		removed += tag.RowsAffected()
	}

	return removed, nil
}
