package record

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/redact"
	"github.com/GottZ/ctx/internal/store"
)

// row is one attempt on its way into context_call_archive.
type row struct {
	call     *callarchive.Call
	att      *callarchive.Attempt
	retry    bool
	wire     string
	path     string
	req      []byte // the caller's request body: read, never written
	status   int    // 0: no answer
	headers  [][2]string
	resp     []byte
	teeOff   bool
	complete bool
	errClass string
	start    time.Time
	dur      time.Duration
	booked   int64 // bytes of this row on the memory account
}

// enqueue hands a finished attempt to the writer; a full queue drops it
// (counted). Never blocks.
func (r *Recorder) enqueue(rw *row) {
	r.mu.Lock()
	if len(r.queue) >= r.opts.MaxQueue {
		r.mu.Unlock()
		r.account.give(rw.booked)
		r.cnt.droppedQueue.Add(1)
		r.warnLoss("call archive: queue full, attempt not recorded", rw.call.Pipeline)
		return
	}
	r.pending.Add(1)
	r.queue = append(r.queue, rw)
	spawn := r.running < r.opts.Slots
	if spawn {
		r.running++
	}
	r.mu.Unlock()
	if spawn {
		go r.drain()
	}
}

// drain writes queued rows until the queue is empty (the llmlog writer's
// form: an idle recorder holds no goroutine).
func (r *Recorder) drain() {
	for {
		r.mu.Lock()
		if len(r.queue) == 0 {
			r.running--
			r.queue = nil
			r.mu.Unlock()
			return
		}
		rw := r.queue[0]
		r.queue[0] = nil
		r.queue = r.queue[1:]
		r.mu.Unlock()
		r.processSafe(rw)
		r.pending.Add(-1)
	}
}

// processSafe is process with a recover: a panic in the writer loses the
// row (counted as failed) and never the process — recording must not take
// ctxd down with it.
func (r *Recorder) processSafe(rw *row) {
	defer func() {
		if p := recover(); p != nil {
			r.cnt.failed.Add(1)
			slog.Error("call archive: writer panicked; the row is lost", "pipeline", rw.call.Pipeline, "panic", p)
		}
	}()
	r.process(rw)
}

// Settle waits until every accepted row has been written or given up, or
// ctx ends (the shutdown's ordering point, as llmlog.Settle).
func (r *Recorder) Settle(ctx context.Context) error {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for r.pending.Load() > 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("call archive: settle with %d row(s) pending: %w", r.pending.Load(), ctx.Err())
		case <-tick.C:
		}
	}
	return nil
}

// errSkipTenant: a scope of the row belongs to no active tenant that
// records — the row is not written.
var errSkipTenant = errors.New("call archive: a scope's tenant does not record")

// process blanks the keys, compresses, books the budget and inserts one row.
func (r *Recorder) process(rw *row) {
	pol := r.policy()
	keys := r.keys()
	req := blank(rw.req, keys)
	resp := blank(rw.resp, keys)
	reqKey := requestKey(rw.wire, rw.path, req, rw.call.Nonces)
	reqZ := r.enc.EncodeAll(req, nil)
	var respZ, inZ []byte
	if rw.status != 0 && !rw.teeOff {
		respZ = r.enc.EncodeAll(resp, make([]byte, 0, len(resp)/4+64))
	}
	if len(rw.call.Inputs) > 0 {
		inZ = r.enc.EncodeAll(blank(rw.call.Inputs, keys), nil)
	}
	reqBytes, respBytes := len(rw.req), len(rw.resp)
	r.account.give(rw.booked)
	rw.req, rw.resp = nil, nil

	stored := int64(len(reqZ) + len(respZ) + len(inZ))
	if !pol.Record {
		// Switched off while the attempt ran: nothing more is written.
		r.cnt.skippedOff.Add(1)
		return
	}
	if !r.budget.admit(rw.call.Pipeline, stored, pol) {
		r.cnt.skippedBudget.Add(1)
		return
	}
	err := r.insert(rw, pol, reqKey, reqZ, reqBytes, respZ, respBytes, inZ, stored)
	switch {
	case err == nil:
		r.budget.commit(rw.call.Pipeline, stored)
		r.cnt.recorded.Add(1)
	case errors.Is(err, errSkipTenant):
		r.budget.refund(rw.call.Pipeline, stored)
		r.cnt.skippedTenant.Add(1)
	default:
		r.budget.refund(rw.call.Pipeline, stored)
		r.cnt.failed.Add(1)
		slog.Debug("call archive: insert failed", "pipeline", rw.call.Pipeline, "error", err)
		r.warnLoss("call archive: insert failed, attempt not recorded", rw.call.Pipeline)
	}
}

func (r *Recorder) keys() []string {
	if r.opts.Keys == nil {
		return nil
	}
	return r.opts.Keys()
}

// minKeyLen keeps a trivially short "key" from blanking ordinary text.
const minKeyLen = 8

// redacted replaces a blanked key (the redaction marker of the register).
var redacted = []byte(redact.Redacted)

// blank returns b with every key of keys replaced, a copy when anything was
// replaced (b itself is the caller's and is never written).
func blank(b []byte, keys []string) []byte {
	for _, k := range keys {
		if len(k) < minKeyLen || !bytes.Contains(b, []byte(k)) {
			continue
		}
		b = bytes.ReplaceAll(b, []byte(k), redacted)
	}
	return b
}

// nullNonce replaces a call's nonces in the request key (promptguard's zero
// nonce of the same width).
const nullNonce = "0000000000000000"

// requestKey is sha256(wire ‖ path ‖ the canonical messages): the request's
// messages (and an anthropic system field) re-marshalled with sorted keys,
// with exactly the call's own nonces replaced by the null nonce — never a
// pattern, so a user's "id=<16 hex>" in a block stays as written (ENTWURF
// §E3, A13). The sampling and thinking fields are not part of it: a later
// player compares them field by field. nil when the body is not a JSON
// object.
func requestKey(wire, path string, body []byte, nonces []string) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil
	}
	var parts struct {
		System   any `json:"system,omitempty"`
		Messages any `json:"messages,omitempty"`
		Input    any `json:"input,omitempty"`
	}
	for k, dst := range map[string]*any{"system": &parts.System, "messages": &parts.Messages, "input": &parts.Input} {
		if raw, ok := m[k]; ok {
			_ = json.Unmarshal(raw, dst)
		}
	}
	canon, err := json.Marshal(parts)
	if err != nil {
		return nil
	}
	s := string(canon)
	for _, n := range nonces {
		if n != "" {
			s = strings.ReplaceAll(s, n, nullNonce)
		}
	}
	h := sha256.New()
	h.Write([]byte(wire))
	h.Write([]byte{0})
	h.Write([]byte(path))
	h.Write([]byte{0})
	h.Write([]byte(s))
	return h.Sum(nil)
}

// tenantsOfSQL maps the row's scopes to their tenants.
const tenantsOfSQL = `SELECT ts.scope::text, ts.tenant_id::text FROM context_tenant_scopes ts WHERE ts.scope = ANY($1::text[])`

// stillOwnedSQL counts, after the gates, the row's scopes that still belong
// to the tenants read before them.
const stillOwnedSQL = `SELECT count(*)::int FROM context_tenant_scopes ts
 WHERE ts.scope = ANY($1::text[]) AND ts.tenant_id = ANY($2::uuid[])`

// optedOutSQL: archive.opt_out = true at _global (the server admin's value
// for every tenant) or in a scope of one of the tenants.
const optedOutSQL = `SELECT EXISTS (SELECT 1 FROM context_settings s
 WHERE s.key = 'archive.opt_out' AND s.value = 'true'::jsonb
   AND (s.scope = '_global' OR s.scope IN (SELECT ts.scope FROM context_tenant_scopes ts WHERE ts.tenant_id = ANY($1::uuid[]))))`

const insertSQL = `INSERT INTO context_call_archive
 (call_id, group_id, attempt, retry, pipeline, prompt_id, prompt_version, prompt_variant,
  wire, path, backend_name, model, scopes, sensitivity,
  request_key, request_z, request_bytes, status, response_z, response_bytes, response_complete,
  headers, error_class, duration_ms, decode, inputs_z, nonces, ctx_version, stored_bytes, created_at)
 VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8,
  $9, $10, $11, $12, $13, $14,
  $15, $16, $17, $18, $19, $20, $21,
  $22, $23, $24, $25, $26, $27, $28, $29, $30)`

// insert writes the row in one transaction: the tenants of its scopes, each
// tenant's run gate (shared, sorted — store.HoldRunTenant, which a tenant's
// delete takes exclusively before it drains the archive), the scopes still
// theirs, nobody opted out, then the insert. Any "no" is errSkipTenant.
func (r *Recorder) insert(rw *row, pol Policy, reqKey, reqZ []byte, reqBytes int, respZ []byte, respBytes int, inZ []byte, stored int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), r.opts.InsertTimeout)
	defer cancel()
	scopes := slices.Clone(rw.call.Scopes)
	slices.Sort(scopes)
	scopes = slices.Compact(scopes)
	return pgxdb.Write(ctx, r.opts.Pool, pgxdb.At("call archive: insert"), func(tx pgx.Tx) error {
		tenants, err := r.tenantsOf(ctx, tx, scopes)
		if err != nil {
			return err
		}
		for _, t := range tenants {
			if !pol.Tenants[t] {
				return errSkipTenant
			}
		}
		for _, t := range tenants {
			if err := store.HoldRunTenant(ctx, tx, t); err != nil {
				if errors.Is(err, store.ErrRunTenantGone) {
					return errSkipTenant
				}
				return err
			}
		}
		var owned int
		if err := tx.QueryRow(ctx, stillOwnedSQL, scopes, tenants).Scan(&owned); err != nil {
			return err
		}
		if owned != len(scopes) {
			return errSkipTenant
		}
		var out bool
		if err := tx.QueryRow(ctx, optedOutSQL, tenants).Scan(&out); err != nil {
			return err
		}
		if out {
			return errSkipTenant
		}
		return r.insertRow(ctx, tx, rw, scopes, reqKey, reqZ, reqBytes, respZ, respBytes, inZ, stored)
	})
}

// tenantsOf is the sorted tenants of scopes; errSkipTenant when a scope has
// none. It refreshes the early-skip cache.
func (r *Recorder) tenantsOf(ctx context.Context, tx pgx.Tx, scopes []string) ([]string, error) {
	rows, err := tx.Query(ctx, tenantsOfSQL, scopes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var tenants []string
	mapped := 0
	for rows.Next() {
		var scope, tenant string
		if err := rows.Scan(&scope, &tenant); err != nil {
			return nil, err
		}
		r.tenantOf.Store(scope, tenantSeen{tenant: tenant, at: time.Now()})
		mapped++
		if !seen[tenant] {
			seen[tenant] = true
			tenants = append(tenants, tenant)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if mapped != len(scopes) {
		return nil, errSkipTenant
	}
	slices.Sort(tenants)
	return tenants, nil
}

func (r *Recorder) insertRow(ctx context.Context, tx pgx.Tx, rw *row, scopes []string, reqKey, reqZ []byte, reqBytes int, respZ []byte, respBytes int, inZ []byte, stored int64) error {
	c := rw.call
	var attempt *int16
	var backend, model *string
	var decode map[string]any
	if a := rw.att; a != nil {
		i := int16(min(a.Index, 32767)) //nolint:gosec // G115: clamped
		attempt = &i
		backend, model = nullStr(a.Backend), nullStr(a.Model)
		decode = a.Decode
		if a.ProviderClass != "" {
			decode = withKey(decode, "provider_class", a.ProviderClass)
		}
	}
	var status *int16
	var respSize *int32
	if rw.status != 0 {
		s := int16(min(rw.status, 32767)) //nolint:gosec // G115: clamped
		status = &s
		n := int32(min(respBytes, 1<<31-1)) //nolint:gosec // G115: clamped
		respSize = &n
	}
	var headers map[string]string
	if len(rw.headers) > 0 {
		headers = make(map[string]string, len(rw.headers))
		for _, h := range rw.headers {
			headers[h[0]] = h[1]
		}
	}
	dur := int32(min(rw.dur.Milliseconds(), 1<<31-1)) //nolint:gosec // G115: clamped
	_, err := tx.Exec(ctx, insertSQL,
		nullStr(c.ID), nullStr(c.Group), attempt, rw.retry, c.Pipeline,
		nullStr(c.PromptID), nullStr(c.PromptVersion), nullStr(c.PromptVariant),
		nullStr(rw.wire), nullStr(rw.path), backend, model, scopes, nullStr(c.Sensitivity),
		reqKey, reqZ, int32(min(reqBytes, 1<<31-1)), status, respZ, respSize, rw.complete, //nolint:gosec // G115: clamped
		headers, nullStr(rw.errClass), dur, decode, inZ, c.Nonces, nullStr(r.opts.Version),
		int32(min(stored, 1<<31-1)), rw.start.UTC()) //nolint:gosec // G115: clamped
	return err
}

func withKey(m map[string]any, k string, v any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for kk, vv := range m {
		out[kk] = vv
	}
	out[k] = v
	return out
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
