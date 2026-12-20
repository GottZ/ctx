package record

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// row is one attempt on its way into context_call_archive.
type row struct {
	call    *callarchive.Call
	att     *callarchive.Attempt
	retry   bool
	wire    string
	path    string
	req     []byte // the caller's request body: read, never written
	status  int    // 0: no answer
	headers [][2]string
	sent    []httpx.SentRequest // the requests the attempt wrote, with their header fields
	// resp is the response copy, in chunks (tapAttempt.Write): respLen bytes
	// in chunks of respCap bytes in all, booked on the account.
	resp     [][]byte
	respLen  int
	respCap  int
	teeOff   bool
	complete bool
	errClass string
	start    time.Time // this process's clock (Recorder.now); the writer moves it onto the database's (dbClock)
	dur      time.Duration
	booked   int64 // the row's own bytes on the memory account (request body, inputs, headers); its copy's are respCap
}

// enqueue hands a finished attempt to the writer; a full queue drops it
// (counted). Never blocks.
func (r *Recorder) enqueue(rw *row) {
	r.mu.Lock()
	if len(r.queue) >= r.opts.MaxQueue {
		r.mu.Unlock()
		r.account.giveRow(rw.booked)
		r.account.give(int64(rw.respCap))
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

// process compresses, books the budget and inserts one row. The bodies, the
// path and the inputs are stored as they were sent and read, byte for byte;
// the request and response headers as archive.headers, read here for this
// row, says (rowHeaders) — all of them by default.
func (r *Recorder) process(rw *row) {
	pol := r.policy()
	hdr := rowHeaders(pol.Headers, rw.sent, rw.headers)
	req := rw.req
	reqKey := requestKey(rw.wire, rw.path, req, rw.call.Nonces)
	reqZ := r.enc.EncodeAll(req, nil)
	var respZ, inZ []byte
	if rw.status != 0 && !rw.teeOff {
		// A copy the stream encoder could not compress is stored as one
		// whose copy stopped: no response, not whole.
		if respZ = r.encodeResponse(rw.resp, rw.respLen); respZ == nil {
			rw.complete = false
		}
	}
	if len(rw.call.Inputs) > 0 {
		inZ = r.enc.EncodeAll(rw.call.Inputs, nil)
	}
	reqBytes, respBytes := len(rw.req), rw.respLen
	r.account.giveRow(rw.booked)
	r.account.give(int64(rw.respCap))
	rw.req, rw.resp, rw.headers, rw.sent = nil, nil, nil, nil

	// The budget counts what the row holds: the three compressed columns
	// and the JSON text of the two header columns.
	stored := int64(len(reqZ)+len(respZ)+len(inZ)) + int64(len(hdr.request)+len(hdr.response))
	if !pol.Record {
		// Switched off while the attempt ran: nothing more is written.
		r.cnt.skippedOff.Add(1)
		return
	}
	if !r.budget.admit(rw.call.Pipeline, stored, pol) {
		r.cnt.skippedBudget.Add(1)
		return
	}
	xid, err := r.insert(rw, pol, hdr, reqKey, reqZ, reqBytes, respZ, respBytes, inZ, stored)
	if err != nil && pgxdb.FailedAtCommit(err) && r.committed(xid) {
		// The COMMIT went out and its answer did not come back: the
		// database stored the row, so it is recorded and its bytes stay
		// booked, whatever the deadline said (#775).
		err = nil
	}
	switch {
	case err == nil:
		r.budget.commit(rw.call.Pipeline, stored)
		r.cnt.recorded.Add(1)
	case errors.Is(err, errSkipTenant):
		r.budget.refund(rw.call.Pipeline, stored)
		r.cnt.skippedTenant.Add(1)
	case errors.Is(err, errSkipGone):
		r.budget.refund(rw.call.Pipeline, stored)
		r.cnt.skippedGone.Add(1)
	case errors.Is(err, errSkipConsumer):
		r.budget.refund(rw.call.Pipeline, stored)
		r.cnt.skippedConsumer.Add(1)
	default:
		r.budget.refund(rw.call.Pipeline, stored)
		r.cnt.failed.Add(1)
		slog.Debug("call archive: insert failed", "pipeline", rw.call.Pipeline, "at_commit", pgxdb.FailedAtCommit(err), "error", err)
		r.warnLoss("call archive: insert failed, attempt not recorded", rw.call.Pipeline)
	}
}

// streamWindow is the window of the encoders that compress a response copy
// of several chunks: an SSE stream or a long answer repeats itself within a
// few frames, and a smaller window keeps what an idle encoder holds small
// (about 4 MiB at 1 MiB, against about 18 MiB at the default 8 MiB, for
// the same output on a stream of chat frames).
const streamWindow = 1 << 20

// encodeResponse compresses the response copy (n bytes in chunks) into one
// zstd frame: a copy of one chunk (or none) with the recorder's encoder as
// before, a longer one chunk by chunk through a stream encoder, so that the
// copy is never joined into one buffer beside its chunks. nil when the
// stream encoder fails (process writes the row without its response then,
// not whole, as one whose copy stopped).
func (r *Recorder) encodeResponse(chunks [][]byte, n int) []byte {
	if len(chunks) <= 1 {
		var src []byte
		if len(chunks) == 1 {
			src = chunks[0]
		}
		return r.enc.EncodeAll(src, make([]byte, 0, n/4+64))
	}
	enc := r.streamEncoder()
	if enc == nil {
		return nil
	}
	out := bytes.NewBuffer(make([]byte, 0, n/4+64))
	enc.Reset(out)
	for _, c := range chunks {
		if _, err := enc.Write(c); err != nil {
			return nil
		}
	}
	if err := enc.Close(); err != nil {
		return nil
	}
	enc.Reset(nil)
	select {
	case r.encoders <- enc:
	default:
	}
	return out.Bytes()
}

// streamEncoder is an idle stream encoder, or a new one.
func (r *Recorder) streamEncoder() *zstd.Encoder {
	select {
	case enc := <-r.encoders:
		return enc
	default:
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(streamWindow))
	if err != nil {
		return nil
	}
	return enc
}

// nullNonce replaces a call's nonces in the request key (promptguard's zero
// nonce of the same width).
const nullNonce = "0000000000000000"

// requestKey is sha256(wire ‖ path ‖ the canonical messages): the request's
// messages (and an anthropic system field; an embedding's input; a rerank's
// query and documents, #680 layer 3) re-marshalled with sorted keys,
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
		System    any `json:"system,omitempty"`
		Messages  any `json:"messages,omitempty"`
		Input     any `json:"input,omitempty"`
		Query     any `json:"query,omitempty"`
		Documents any `json:"documents,omitempty"`
	}
	for k, dst := range map[string]*any{"system": &parts.System, "messages": &parts.Messages, "input": &parts.Input,
		"query": &parts.Query, "documents": &parts.Documents} {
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

// tenantsOfSQL maps the row's scopes to their tenants, and reads the
// database's clock for the row's start (dbClock) in the same round trip.
const tenantsOfSQL = `SELECT ts.scope::text, ts.tenant_id::text, clock_timestamp() FROM context_tenant_scopes ts WHERE ts.scope = ANY($1::text[])`

// tenantScopesSQL is tenantsOfSQL for the row of a /v1 consumer without a
// tenant scope: every scope its tenant holds (idx_tenant_scopes_tenant).
const tenantScopesSQL = `SELECT ts.scope::text, ts.tenant_id::text, clock_timestamp() FROM context_tenant_scopes ts WHERE ts.tenant_id = $1::uuid`

// stillOwnedSQL counts, after the gates, the row's scopes that still belong
// to the tenants read before them.
const stillOwnedSQL = `SELECT count(*)::int FROM context_tenant_scopes ts
 WHERE ts.scope = ANY($1::text[]) AND ts.tenant_id = ANY($2::uuid[])`

// blocksHeldSQL takes a key-share lock on every block the row names, in id
// order, and returns them: a hard DELETE of one of them (a scope purge, a
// tenant delete) waits for this insert to commit and then takes the row in
// its own transaction (store.deleteArchiveOfBlocks), and a block it already
// deleted is missing here (the row is not written). Fewer rows than ids: a
// block of the prompt is gone.
const blocksHeldSQL = `SELECT b.id FROM context_blocks b WHERE b.id = ANY($1::uuid[]) ORDER BY b.id FOR KEY SHARE`

// optedOutSQL: archive.opt_out = true at _global (the server admin's value
// for every tenant) or in a scope of one of the tenants.
const optedOutSQL = `SELECT EXISTS (SELECT 1 FROM context_settings s
 WHERE s.key = 'archive.opt_out' AND s.value = 'true'::jsonb
   AND (s.scope = '_global' OR s.scope IN (SELECT ts.scope FROM context_tenant_scopes ts WHERE ts.tenant_id = ANY($1::uuid[]))))`

const insertSQL = `INSERT INTO context_call_archive
 (call_id, group_id, attempt, retry, pipeline, prompt_id, prompt_version, prompt_variant,
  wire, path, backend_name, model, scopes, block_ids, sensitivity,
  request_key, request_z, request_bytes, status, response_z, response_bytes, response_complete,
  headers, error_class, duration_ms, decode, inputs_z, nonces, ctx_version, stored_bytes, created_at,
  request_headers, header_level, credential_headers, headers_withheld)
 VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8,
  $9, $10, $11, $12, $13, $31::uuid[], $14,
  $15, $16, $17, $18, $19, $20, $21,
  $22::jsonb, $23, $24, $25, $26, $27, $28, $29, $30,
  $32::jsonb, $33, $34::text[], $35::text[])
 RETURNING pg_current_xact_id()::text`

// insert writes the row in one transaction: for the call of a /v1
// consumer first the consumer's archive gate (shared — holdConsumer: its
// switch, and its scopes, which are the row's), then the tenants of its scopes (and
// the attempt's start on the database's clock, dbClock), for a row without
// block ids its scopes' archive gates (shared, sorted —
// store.HoldArchiveScopes, which an unfiltered scope purge takes
// exclusively before its archive pass; errSkipGone after such a purge), each
// tenant's run gate (shared, sorted — store.HoldRunTenant, which a tenant's
// delete takes exclusively before it drains the archive), each tenant's
// archive gate (shared — tenantsStillRecord, whose holders a clear waits
// for before its batches) with the scopes still theirs and nobody
// opted out, the blocks it shows, then the insert. Any other "no" is
// errSkipTenant. xid is the transaction's id once the row is inserted.
func (r *Recorder) insert(rw *row, pol Policy, hdr headerCols, reqKey, reqZ []byte, reqBytes int, respZ []byte, respBytes int, inZ []byte, stored int64) (xid string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), r.opts.InsertTimeout)
	defer cancel()
	scopes := slices.Clone(rw.call.Scopes)
	slices.Sort(scopes)
	scopes = slices.Compact(scopes)
	err = pgxdb.WriteOpts(ctx, r.opts.Pool, insertTxOptions(r.opts.InsertTimeout), pgxdb.At("call archive: insert"), func(tx pgx.Tx) error {
		homeScope, homeTenant, wide := rw.call.HomeScope, rw.call.HomeTenant, ""
		if id := rw.call.Consumer; id != "" {
			// A call made for a /v1 consumer (#680 layer 4): the consumer's
			// switch, tenant and tenant scope as they stand now, under its
			// archive gate (holdConsumer) — the row's scopes and anchor are
			// the consumer's, not what the door read.
			k, err := holdConsumer(ctx, tx, id)
			if err != nil {
				return err
			}
			if homeTenant != "" && !strings.EqualFold(homeTenant, k.Tenant) {
				return errSkipConsumer
			}
			homeScope, homeTenant, scopes = k.Scope, k.Tenant, nil
			if k.Scope != "" {
				scopes = []string{k.Scope}
			} else {
				wide = k.Tenant
			}
		}
		tenants, owner, rd, err := r.tenantsOf(ctx, tx, scopes, wide)
		if err != nil {
			return err
		}
		if wide != "" {
			// A consumer without a tenant scope acts for its whole tenant:
			// the row names every scope the tenant holds now.
			scopes = slices.Sorted(maps.Keys(owner))
		}
		// The row's start on the purge's clock: created_at and the purge
		// check below compare it with an as_of the database read.
		start := r.dbClock.startOf(rd, rw.start)
		// A request-bound call: its home scope still belongs to the
		// caller's tenant (callarchive.Call.HomeTenant). A home scope that
		// changed hands since the call — its tenant deleted, the name given
		// to another — writes no row under the next owner (#698 point 11);
		// the gate below then holds that tenant, so its delete waits for
		// this insert or comes first.
		if h := homeScope; h != "" && (owner[h] == "" || !strings.EqualFold(owner[h], homeTenant)) {
			return errSkipTenant
		}
		for _, t := range tenants {
			if !pol.Tenants[t] {
				return errSkipTenant
			}
		}
		// A row without block ids holds no block a purge deletes: it
		// holds its scopes' archive gates instead, and an unfiltered purge
		// of one of them that counted after the call began (the row
		// predates its cutoff, and the purge's pass is done or waits for
		// this insert) means no row (#716).
		if len(rw.call.BlockIDs) == 0 {
			if err := store.HoldArchiveScopes(ctx, tx, scopes, start); err != nil {
				if errors.Is(err, store.ErrArchiveScopePurged) {
					return errSkipGone
				}
				return err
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
		owned, out, err := r.tenantsStillRecord(ctx, tx, scopes, tenants)
		if err != nil {
			return err
		}
		if owned != len(scopes) || out {
			return errSkipTenant
		}
		if err := r.holdBlocks(ctx, tx, rw.call.BlockIDs); err != nil {
			return err
		}
		var ierr error
		xid, ierr = r.insertRow(ctx, tx, rw, start, hdr, scopes, reqKey, reqZ, reqBytes, respZ, respBytes, inZ, stored)
		return ierr
	})
	return xid, err
}

// insertTxOptions open the insert's transaction as pgxdb.Write does (READ
// COMMITTED) and end it on the database's side once it has been idle for
// the insert timeout: the writer's statements follow one another, so only a
// transaction whose client has gone sits idle that long: one whose COMMIT
// never arrived while the end of its connection was lost on the way. The
// database then rolls it back and frees its locks instead of keeping it open
// until TCP gives up, and committed, which waits for the transaction's end,
// gets its answer.
func insertTxOptions(timeout time.Duration) pgx.TxOptions {
	return pgx.TxOptions{BeginQuery: fmt.Sprintf(
		"BEGIN ISOLATION LEVEL READ COMMITTED; SET LOCAL idle_in_transaction_session_timeout = %d", max(timeout.Milliseconds(), 1))}
}

// xactStatusSQL is what became of a transaction: committed, aborted, in
// progress, or NULL for one too old to tell (pg_xact_status).
const xactStatusSQL = `SELECT pg_xact_status($1::xid8)`

// committed asks the database whether xid, the transaction of a row's
// insert, committed after its COMMIT returned an error: the deadline passed
// while the database was still writing the COMMIT, or the connection broke
// while it was out. pgx then cancels the statement and closes the
// connection, but PostgreSQL holds interrupts while it commits, so a COMMIT
// the database has begun completes whether anybody still listens or not;
// under load such COMMITs landed 0.3 to 1.4 s after the deadline (#775).
// While the transaction is in progress the database is still deciding, and
// committed asks again: the database's answer decides, not a clock (a
// transaction whose client has gone ends at the latest after the insert
// timeout of idleness, insertTxOptions). Each question is bounded by the
// insert timeout and holds no connection between two questions, so a
// shutdown that closes the pool ends the next one. A question the database
// does not answer leaves the outcome unknown, and the row counts as failed,
// as before.
func (r *Recorder) committed(xid string) bool {
	if xid == "" {
		return false
	}
	pause := 10 * time.Millisecond
	for {
		ctx, cancel := context.WithTimeout(context.Background(), r.opts.InsertTimeout)
		var st *string
		err := r.opts.Pool.QueryRow(ctx, xactStatusSQL, xid).Scan(&st)
		cancel()
		switch {
		case err != nil:
			slog.Debug("call archive: the outcome of an insert's COMMIT is unknown", "xid", xid, "error", err)
			return false
		case st == nil:
			return false
		case *st != "in progress":
			return *st == "committed"
		}
		time.Sleep(pause)
		pause = min(2*pause, time.Second)
	}
}

// tenantsStillRecord takes the archive gate of each of tenants (shared —
// store.QueueArchiveTenantGates, whose holders a clear of the archive waits
// for before its first batch) and then reads, in statements of their own,
// how many of scopes still belong to tenants and whether one of tenants
// opted out: one round trip (stillRecordBatch). A clear that follows an
// opt-out so waits for this insert, which may still wait for a block's lock
// after this read, and deletes its row; an insert that takes the gate after
// the clear looked reads the opt-out (#751 point 2).
func (r *Recorder) tenantsStillRecord(ctx context.Context, tx pgx.Tx, scopes, tenants []string) (owned int, out bool, err error) {
	br := tx.SendBatch(ctx, stillRecordBatch(scopes, tenants))
	var lockErr error
	for range tenants {
		if _, err := br.Exec(); err != nil && lockErr == nil {
			lockErr = err
		}
	}
	ownedErr := br.QueryRow().Scan(&owned)
	outErr := br.QueryRow().Scan(&out)
	closeErr := br.Close()
	switch {
	case lockErr != nil:
		return 0, false, fmt.Errorf("call archive: archive tenant gate: %w", lockErr)
	case ownedErr != nil:
		return 0, false, ownedErr
	case outErr != nil:
		return 0, false, outErr
	case closeErr != nil:
		return 0, false, closeErr
	}
	return owned, out, nil
}

// stillRecordBatch is tenantsStillRecord's round trip: the gates first, so
// that the two reads after them take their snapshots once every gate is
// held — a read before its gate could miss an opt-out whose clear did not
// see this insert yet.
func stillRecordBatch(scopes, tenants []string) *pgx.Batch {
	b := &pgx.Batch{}
	store.QueueArchiveTenantGates(b, tenants)
	b.Queue(stillOwnedSQL, scopes, tenants)
	b.Queue(optedOutSQL, tenants)
	return b
}

// errSkipGone: a block the prompt showed no longer exists (a purge deleted
// it), or an unfiltered purge of a scope of a row without block ids ran
// after its call began — the row is not written.
var errSkipGone = errors.New("call archive: a block of the prompt is gone")

// holdBlocks locks the row's blocks against a purge's delete until the
// insert commits; errSkipGone when one of them is already gone.
func (r *Recorder) holdBlocks(ctx context.Context, tx pgx.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, blocksHeldSQL, ids)
	if err != nil {
		return err
	}
	n := 0
	for rows.Next() {
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if n != len(ids) {
		return errSkipGone
	}
	return nil
}

// tenantsOf is the sorted tenants of scopes and the tenant of each scope,
// and the reading of the database's clock the statement made; errSkipTenant
// when a scope has none. With wide (a tenant id; scopes empty) it reads the
// scopes that tenant holds instead — the row of a /v1 consumer without a
// tenant scope — and answers errSkipTenant when it holds none. It refreshes
// the early-skip cache.
func (r *Recorder) tenantsOf(ctx context.Context, tx pgx.Tx, scopes []string, wide string) ([]string, map[string]string, clockReading, error) {
	var rd clockReading
	sql, arg := tenantsOfSQL, any(scopes)
	if wide != "" {
		sql, arg = tenantScopesSQL, wide
	}
	rows, err := tx.Query(ctx, sql, arg)
	if err != nil {
		return nil, nil, rd, err
	}
	defer rows.Close()
	owner := make(map[string]string, len(scopes))
	var tenants []string
	for rows.Next() {
		var scope, tenant string
		var db time.Time
		if err := rows.Scan(&scope, &tenant, &db); err != nil {
			return nil, nil, rd, err
		}
		r.tenantOf.Store(scope, tenantSeen{tenant: tenant, at: time.Now()})
		owner[scope] = tenant
		if !slices.Contains(tenants, tenant) {
			tenants = append(tenants, tenant)
		}
		if db.After(rd.db) {
			rd.db = db
		}
	}
	// The answer is in: this process's clock now reads at or after the
	// database's reading.
	rd.here = r.now()
	if err := rows.Err(); err != nil {
		return nil, nil, rd, err
	}
	if (wide == "" && len(owner) != len(scopes)) || len(owner) == 0 {
		return nil, nil, rd, errSkipTenant
	}
	slices.Sort(tenants)
	return tenants, owner, rd, nil
}

// holdConsumer takes the archive gate of the /v1 consumer id (shared,
// store.HoldArchiveConsumer: a write of its record_bodies takes it
// exclusively, so it waits for this insert to commit, and an insert after
// the write reads the switch as it wrote it — a switch-off leaves no row
// after it) and returns the consumer as it reads after the gate;
// errSkipConsumer when the consumer is gone or does not record its
// requests. The gate is the transaction's first lock, before the gates
// below: only a write of the switch takes it exclusively, and that write
// takes none of them, so the order makes no cycle.
func holdConsumer(ctx context.Context, tx pgx.Tx, id string) (store.ArchiveConsumer, error) {
	k, err := store.HoldArchiveConsumer(ctx, tx, id)
	switch {
	case errors.Is(err, store.ErrArchiveConsumerGone):
		return k, errSkipConsumer
	case err != nil:
		return k, err
	case !k.Records:
		return k, errSkipConsumer
	}
	return k, nil
}

// errSkipConsumer: the /v1 consumer a row's call was made for is gone or no
// longer records its requests — the row is not written.
var errSkipConsumer = errors.New("call archive: the consumer does not record its requests")

// insertRow writes the row and returns its transaction's id, which
// committed asks about when the COMMIT's answer does not come back.
func (r *Recorder) insertRow(ctx context.Context, tx pgx.Tx, rw *row, start time.Time, hdr headerCols, scopes []string, reqKey, reqZ []byte, reqBytes int, respZ []byte, respBytes int, inZ []byte, stored int64) (string, error) {
	c := rw.call
	var attempt *int16
	var backend, model *string
	var decode map[string]any
	// The prompt identity is the one the attempt sent: a variant its row
	// picked, else the call's own.
	promptID, promptVersion, promptVariant := c.PromptID, c.PromptVersion, c.PromptVariant
	if a := rw.att; a != nil && a.PromptVariant != "" {
		promptID, promptVersion, promptVariant = a.PromptID, a.PromptVersion, a.PromptVariant
	}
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
	dur := int32(min(rw.dur.Milliseconds(), 1<<31-1)) //nolint:gosec // G115: clamped
	var xid string
	err := tx.QueryRow(ctx, insertSQL,
		nullStr(c.ID), nullStr(c.Group), attempt, rw.retry, c.Pipeline,
		nullStr(promptID), nullStr(promptVersion), nullStr(promptVariant),
		nullStr(rw.wire), nullStr(rw.path), backend, model, scopes, nullStr(c.Sensitivity),
		reqKey, reqZ, int32(min(reqBytes, 1<<31-1)), status, respZ, respSize, rw.complete, //nolint:gosec // G115: clamped
		jsonOrNull(hdr.response), nullStr(rw.errClass), dur, decode, inZ, c.Nonces, nullStr(r.opts.Version),
		int32(min(stored, 1<<31-1)), start.UTC(), nullIDs(c.BlockIDs), //nolint:gosec // G115: clamped
		jsonOrNull(hdr.request), hdr.level, nullIDs(hdr.credential), nullIDs(hdr.withheld)).Scan(&xid)
	return xid, err
}

// headerCols are the header columns of one row (migration 205).
type headerCols struct {
	// request is request_headers, response is headers — both JSON text,
	// nil for NULL.
	request, response []byte
	// level is header_level, the level that applied.
	level string
	// credential names the credential-carrying headers whose values the
	// row holds; withheld the headers whose values it left out.
	credential, withheld []string
}

// sentJSON is one request of request_headers.
type sentJSON struct {
	Method  string   `json:"method"`
	Target  string   `json:"target"`
	Headers [][2]any `json:"headers"`
}

// rowHeaders applies the level of archive.headers to the request headers
// the attempt wrote and to the response headers: all keeps every header
// with its value, no-credentials keeps every header and puts null in place
// of the value of each credential-carrying one (credentialHeader) and names
// it, none keeps no header. An empty or unknown level reads as all.
func rowHeaders(level string, sent []httpx.SentRequest, resp [][2]string) headerCols {
	if !callarchive.ValidHeaderLevel(level) {
		level = callarchive.HeadersAll
	}
	out := headerCols{level: level}
	if level == callarchive.HeadersNone {
		return out
	}
	var credential, withheld []string
	value := func(name, v string) any {
		if !credentialHeader(name) {
			return v
		}
		// The two name lists hold canonical names, whatever the wire wrote
		// (HTTP/2 writes them in lower case): a query finds Authorization
		// whichever protocol carried it.
		if level == callarchive.HeadersNoCredentials {
			withheld = append(withheld, textproto.CanonicalMIMEHeaderKey(name))
			return nil
		}
		credential = append(credential, textproto.CanonicalMIMEHeaderKey(name))
		return v
	}
	if len(sent) > 0 {
		reqs := make([]sentJSON, 0, len(sent))
		for _, rq := range sent {
			s := sentJSON{Method: rq.Method, Target: rq.Target, Headers: make([][2]any, 0, len(rq.Header))}
			for _, h := range rq.Header {
				s.Headers = append(s.Headers, [2]any{h[0], value(h[0], h[1])})
			}
			reqs = append(reqs, s)
		}
		out.request = marshalJSON(reqs)
	}
	if len(resp) > 0 {
		// The response side keeps its form of 204: canonical name -> all its
		// values in their order; a left-out header is name -> null.
		m := make(map[string]any, len(resp))
		for _, h := range resp {
			v := value(h[0], h[1])
			if v == nil {
				m[h[0]] = nil
				continue
			}
			vs, _ := m[h[0]].([]string)
			m[h[0]] = append(vs, h[1])
		}
		out.response = marshalJSON(m)
	}
	out.credential = sortedNames(credential)
	out.withheld = sortedNames(withheld)
	return out
}

// credentialHeader is the reading of which headers carry a credential: the
// backend validation's (backends.CredentialHeader, what extra_headers
// refuses) and Set-Cookie, the response side of Cookie.
func credentialHeader(name string) bool {
	return backends.CredentialHeader(name) || strings.EqualFold(name, "Set-Cookie")
}

func sortedNames(names []string) []string {
	slices.Sort(names)
	return slices.Compact(names)
}

// marshalJSON is v as JSON text (a list of strings and nulls always
// marshals).
func marshalJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// jsonOrNull is b as a jsonb parameter, NULL for none.
func jsonOrNull(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

func withKey(m map[string]any, k string, v any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for kk, vv := range m {
		out[kk] = vv
	}
	out[k] = v
	return out
}

// nullIDs is ids, or NULL for none.
func nullIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	return ids
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
