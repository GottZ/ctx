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
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	start    time.Time     // this process's clock (Recorder.now); the writer moves it onto the database's (dbClock)
	lead     time.Duration // how long before start the call began (callarchive.Call.Age)
	dur      time.Duration
	booked   int64 // the row's own bytes on the memory account (request body, inputs, headers; compressed ones while it is parked); its copy's are respCap
	// packed is the row compressed, from its first try on.
	packed *packed
	// probes is the key of the parked rows this row is tried for ("" for
	// none, probe).
	probes string
}

// packed is what a row's INSERT takes besides the row: the three compressed
// columns, the request key and the sizes before the compression.
type packed struct {
	reqKey, reqZ, respZ, inZ []byte
	reqBytes, respBytes      int
}

// size is the bytes p holds.
func (p *packed) size() int64 { return int64(len(p.reqZ) + len(p.respZ) + len(p.inZ)) }

// enqueue hands a finished attempt to the writer; a full queue drops it
// (counted). Never blocks.
func (r *Recorder) enqueue(rw *row) {
	r.mu.Lock()
	if len(r.queue) >= r.opts.MaxQueue {
		r.mu.Unlock()
		r.drop(rw, "call archive: queue full, attempt not recorded")
		return
	}
	r.pending.Add(1)
	r.queue = append(r.queue, rw)
	spawn := r.takeSlot()
	r.mu.Unlock()
	if spawn {
		go r.drain()
	}
}

// drop counts a row that found no place to wait and gives back what it
// holds.
func (r *Recorder) drop(rw *row, msg string) {
	r.release(rw)
	r.cnt.droppedQueue.Add(1)
	r.warnLoss(msg, rw.call.Pipeline)
}

// takeSlot takes a free writer slot, whose drain the caller starts. Under
// r.mu.
func (r *Recorder) takeSlot() bool {
	if r.running >= r.opts.Slots {
		return false
	}
	r.running++
	return true
}

// drain writes queued rows until nothing is left to write (the llmlog
// writer's form: an idle recorder holds no goroutine). A row that has to
// wait for a lock steps aside and stays pending (park).
func (r *Recorder) drain() {
	for {
		r.mu.Lock()
		rw := r.next()
		if rw == nil {
			r.running--
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		held := r.processSafe(rw)
		if held != "" && r.park(rw, held) {
			continue
		}
		r.probed(rw)
		r.pending.Add(-1)
	}
}

// next takes the next row to write, nil for none: the queue and the rows
// that stepped aside before (parking.ready) in turns, so that neither keeps
// the other waiting. Under r.mu.
func (r *Recorder) next() *row {
	from := &r.queue
	if n := len(r.parking.ready); n > 0 && (len(r.queue) == 0 || r.parking.turn) {
		from = &r.parking.ready
		r.parking.rows--
		r.parking.bytes -= r.parking.ready[0].booked
	}
	r.parking.turn = !r.parking.turn
	if len(*from) == 0 {
		*from = nil
		return nil
	}
	rw := (*from)[0]
	(*from)[0] = nil
	*from = (*from)[1:]
	return rw
}

// The rows that stepped aside (#698 point K). An insert needs locks that
// another transaction can hold for long: the run gate of each tenant of the
// row, which each closing round of the tenant's delete takes exclusively, and
// a key-share lock on each block the row
// shows, which a purge's or a delete's batch holds off. A writer slot that
// waited for one of them stopped the queue for every tenant (two slots, two
// rows of the deleted tenant), and the rows behind it were dropped; a wait
// past the insert timeout lost the waiting row too. So the insert only asks
// for these locks: a row that finds one held steps aside under the lock's
// name (errHeld.key), compressed and booked as such, and its slot takes the
// next row. The rows of one name are tried again through one of them (probe),
// after a pause that doubles from parkFirst to parkLast, each try another
// row: rows that show different blocks share a name, and the block of one can
// stay held while another's is free. Once a tried row ends, written or not,
// all of them go back to the writer. They are at
// most as many as the queue may hold, taking none of its room, and hold at
// most half of the memory account, so that the rows still coming in keep the
// other half; a row over either is dropped (dropped_queue).
type parking struct {
	groups map[string]*parkedGroup
	// ready are the rows to try again; turn alternates them with the queue.
	ready []*row
	turn  bool
	// rows is how many rows the groups and ready hold, bytes what those hold
	// on the memory account.
	rows  int
	bytes int64
}

type parkedGroup struct {
	rows  []*row
	pause time.Duration
}

// The pause between two tries of a parked group: short at first, since a
// batch's locks are gone after milliseconds, and never so long that a freed
// lock leaves its rows lying about.
const (
	parkFirst = 20 * time.Millisecond
	parkLast  = time.Second
)

// park puts a row aside under key, the lock it found held; false when it
// found no place there and was dropped.
func (r *Recorder) park(rw *row, key string) bool {
	again := rw.probes == key
	if !again {
		r.probed(rw) // it got past the lock it was tried for
	}
	r.mu.Lock()
	if rw.booked == 0 {
		// Aside for a while, what the row holds is booked as it was before
		// it was compressed.
		n := rw.packed.size() + rw.headerBytes() + int64(len(rw.call.Inputs))
		if r.parking.rows >= r.opts.MaxQueue || r.parking.bytes+n > r.account.limit/2 || !r.account.takeRow(n) {
			r.mu.Unlock()
			r.drop(rw, "call archive: too many rows wait for a lock, attempt not recorded")
			return false
		}
		rw.booked = n
	}
	g := r.parking.groups[key]
	switch {
	case g == nil:
		g = &parkedGroup{rows: []*row{rw}, pause: parkFirst}
		r.parking.groups[key] = g
		time.AfterFunc(g.pause, func() { r.probe(key) })
	case again:
		rw.probes = ""
		g.rows = append(g.rows, rw) // behind the others: the next try is another row's
		g.pause = min(2*g.pause, parkLast)
		time.AfterFunc(g.pause, func() { r.probe(key) })
	default:
		g.rows = append(g.rows, rw)
	}
	r.parking.rows++
	r.parking.bytes += rw.booked
	r.mu.Unlock()
	return true
}

// probe hands one parked row of key to the writer again.
func (r *Recorder) probe(key string) {
	r.mu.Lock()
	g := r.parking.groups[key]
	rw := g.rows[0]
	g.rows = g.rows[1:]
	rw.probes = key
	r.parking.ready = append(r.parking.ready, rw)
	spawn := r.takeSlot()
	r.mu.Unlock()
	if spawn {
		go r.drain()
	}
}

// probed ends the wait of the rows rw was tried for: the lock let it pass,
// and all of them go to the writer.
func (r *Recorder) probed(rw *row) {
	if rw.probes == "" {
		return
	}
	r.mu.Lock()
	g := r.parking.groups[rw.probes]
	delete(r.parking.groups, rw.probes)
	rw.probes = ""
	r.parking.ready = append(r.parking.ready, g.rows...)
	r.mu.Unlock() // the caller is a drain: it takes them
}

// errHeld: a lock the row's insert needs is held by a transaction that may
// hold it for long; nothing was written and the row steps aside (park). key
// names the lock: rows with one key wait for one thing.
type errHeld struct{ key string }

func (e errHeld) Error() string { return "call archive: " + e.key + " is held" }

// processSafe is process with a recover: a panic in the writer loses the
// row (counted as failed) and never the process — recording must not take
// ctxd down with it. It returns the lock the row has to wait for, "" once
// the row is done with.
func (r *Recorder) processSafe(rw *row) (held string) {
	defer func() {
		if p := recover(); p != nil {
			held = ""
			r.cnt.failed.Add(1)
			slog.Error("call archive: writer panicked; the row is lost", "pipeline", rw.call.Pipeline, "panic", p)
		}
	}()
	return r.process(rw)
}

// Settle waits until every attempt that has begun ended and every accepted
// row has been written or given up, or ctx ends (the shutdown's ordering
// point, as llmlog.Settle). The attempts come first: one that ends hands its
// row over before it stops counting. At the shutdown their calls' contexts
// are canceled, so an open attempt ends as canceled, and its row, without an
// answer, is still written (#698 point 9).
func (r *Recorder) Settle(ctx context.Context) error {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for r.open.Load() > 0 || r.pending.Load() > 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("call archive: settle with %d attempt(s) open and %d row(s) pending: %w",
				r.open.Load(), r.pending.Load(), ctx.Err())
		case <-tick.C:
		}
	}
	return nil
}

// errSkipTenant: a scope of the row belongs to no active tenant that
// records — the row is not written.
var errSkipTenant = errors.New("call archive: a scope's tenant does not record")

// process compresses, books the budget and inserts one row; it returns the
// lock the row has to wait for (errHeld), "" when the row is done with. The
// bodies, the path and the inputs are stored as they were sent and read, byte
// for byte; the request and response headers as archive.headers, read here
// for this row, says (rowHeaders) — all of them by default. What the row holds
// on the memory account and the budget goes back on every way out, a panic's
// included: a row that steps aside keeps its bytes on the account.
func (r *Recorder) process(rw *row) (held string) {
	defer func() {
		if held == "" {
			r.release(rw)
		}
	}()
	if rw.packed == nil {
		p := r.pack(rw)
		r.release(rw)
		rw.packed = p
	}
	pol := r.policy()
	// The settings again, as they are now: what an administrator switched
	// off while the attempt ran writes nothing more (#741 point 7).
	switch {
	case !pol.Record:
		r.cnt.skippedOff.Add(1)
		return ""
	case !pol.Pipelines[rw.call.Pipeline]:
		r.cnt.skippedPipeline.Add(1)
		return ""
	case aboveCeiling(rw.call.Sensitivity, pol):
		r.cnt.skippedSensitivity.Add(1)
		return ""
	}
	hdr := rowHeaders(pol.Headers, rw.sent, rw.headers)
	// The budget counts what the row holds: the three compressed columns,
	// the JSON text of the two header columns, and the ids of the blocks it
	// shows (#741 point 1: a long chat session's rows name hundreds).
	stored := rw.packed.size() + int64(len(hdr.request)+len(hdr.response)) + uuidBytes*int64(len(rw.call.BlockIDs))
	r.ensureMeasured(pol)
	if !r.budget.admit(rw.call.Pipeline, stored, pol) {
		r.cnt.skippedBudget.Add(1)
		return ""
	}
	booked := true
	refund := func() {
		if booked {
			booked = false
			r.budget.refund(rw.call.Pipeline, stored)
		}
	}
	defer refund()
	xid, err := r.insert(rw, pol, hdr, stored)
	if err != nil && pgxdb.FailedAtCommit(err) && r.committed(xid) {
		// The COMMIT went out and its answer did not come back: the
		// database stored the row, so it is recorded and its bytes stay
		// booked, whatever the deadline said (#775).
		err = nil
	}
	var wait errHeld
	switch {
	case err == nil:
		booked = false
		r.budget.commit(rw.call.Pipeline, stored)
		r.cnt.recorded.Add(1)
	case errors.As(err, &wait):
		return wait.key
	case errors.Is(err, errSkipTenant):
		r.cnt.skippedTenant.Add(1)
	case errors.Is(err, errSkipGone):
		r.cnt.skippedGone.Add(1)
	case errors.Is(err, errSkipConsumer):
		r.cnt.skippedConsumer.Add(1)
	default:
		r.fail(rw, err)
	}
	return ""
}

// uuidBytes is what one id takes in a uuid array.
const uuidBytes = 16

// fail counts a row the writer could not write.
func (r *Recorder) fail(rw *row, err error) {
	r.cnt.failed.Add(1)
	slog.Debug("call archive: insert failed", "pipeline", rw.call.Pipeline, "at_commit", pgxdb.FailedAtCommit(err), "error", err)
	r.warnLoss("call archive: insert failed, attempt not recorded", rw.call.Pipeline)
}

// pack compresses rw's bodies and inputs.
func (r *Recorder) pack(rw *row) *packed {
	p := &packed{reqKey: requestKey(rw.wire, rw.path, rw.req, rw.call.Nonces), reqZ: r.enc.EncodeAll(rw.req, nil),
		reqBytes: len(rw.req), respBytes: rw.respLen}
	if rw.status != 0 && !rw.teeOff {
		// A copy the stream encoder could not compress is stored as one
		// whose copy stopped: no response, not whole.
		if p.respZ = r.encodeResponse(rw.resp, rw.respLen); p.respZ == nil {
			rw.complete = false
		}
	}
	if len(rw.call.Inputs) > 0 {
		p.inZ = r.enc.EncodeAll(rw.call.Inputs, nil)
	}
	return p
}

// headerBytes is what the row's headers book (tapAttempt.Sent, Response).
func (rw *row) headerBytes() int64 {
	n := pairBytes(rw.headers)
	for _, rq := range rw.sent {
		n += sentBytes(rq)
	}
	return n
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
// order, and returns the scope each one is in now: a hard DELETE of one of
// them (a scope purge, a tenant delete) waits for this insert to commit and
// then takes the row in its own transaction (store.deleteArchiveOfBlocks),
// and a block it already deleted is missing here (the row is not written).
// Fewer rows than ids: a block of the prompt is gone. A block another
// transaction holds against it (a delete's batch) is refused at once
// (55P03), and the row steps aside.
const blocksHeldSQL = `SELECT b.scope::text FROM context_blocks b WHERE b.id = ANY($1::uuid[]) ORDER BY b.id FOR KEY SHARE NOWAIT`

// foreignScopesSQL counts the scopes of $1 that belong to none of the
// tenants $2.
const foreignScopesSQL = `SELECT count(*)::int FROM unnest($1::text[]) AS s(scope)
 WHERE NOT EXISTS (SELECT 1 FROM context_tenant_scopes ts WHERE ts.scope = s.scope AND ts.tenant_id = ANY($2::uuid[]))`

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
// tenant's run gate (shared, sorted — store.TryRunTenant, whose holders a
// tenant's delete waits for before it drains the archive, and which its
// closing rounds take exclusively; errHeld while one does), each tenant's
// archive gate (shared — tenantsStillRecord, whose holders a clear waits
// for before its batches) with the scopes still theirs and nobody
// opted out, the blocks it shows (holdBlocks; errHeld while a delete holds
// one), then the insert. Any other "no" is
// errSkipTenant. xid is the transaction's id once the row is inserted.
func (r *Recorder) insert(rw *row, pol Policy, hdr headerCols, stored int64) (xid string, err error) {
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
		// this insert) means no row (#716) — the call, not the attempt: a
		// fallback that started after the purge sends what the call read
		// before it (#698 point G).
		if len(rw.call.BlockIDs) == 0 {
			if err := store.HoldArchiveScopes(ctx, tx, scopes, start.Add(-rw.lead)); err != nil {
				if errors.Is(err, store.ErrArchiveScopePurged) {
					return errSkipGone
				}
				return err
			}
		}
		for _, t := range tenants {
			switch err := store.TryRunTenant(ctx, tx, t); {
			case errors.Is(err, store.ErrRunTenantHeld):
				return errHeld{key: "the run gate of tenant " + t}
			case errors.Is(err, store.ErrRunTenantGone):
				return errSkipTenant
			case err != nil:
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
		if err := r.holdBlocks(ctx, tx, rw.call.BlockIDs, scopes, tenants); err != nil {
			return err
		}
		if h := r.hooks.beforeInsert; h != nil {
			h()
		}
		var ierr error
		xid, ierr = r.insertRow(ctx, tx, rw, start, hdr, scopes, stored)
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
//
// The transaction also keeps its parameters out of the server log: a
// database that logs slow or all statements, or failed ones, with their
// parameters would write the row's bodies there, the prompts and answers of
// every tenant, under the log's readers and retention instead of the
// archive's (#698 point 19). The statement and its duration are logged as
// before. Only a role that may set the two parameters can do it (a superuser,
// or GRANT SET ON PARAMETER); under another role they stay as the server has
// them, and nothing fails.
func insertTxOptions(timeout time.Duration) pgx.TxOptions {
	return pgx.TxOptions{BeginQuery: fmt.Sprintf(
		"BEGIN ISOLATION LEVEL READ COMMITTED; SET LOCAL idle_in_transaction_session_timeout = %d; "+
			"SELECT set_config(p, '0', true) FROM unnest(ARRAY['log_parameter_max_length', 'log_parameter_max_length_on_error']) p "+
			"WHERE has_parameter_privilege(p, 'SET')", max(timeout.Milliseconds(), 1))}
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
// opt-out so waits for this insert, which has its INSERT and its COMMIT still
// before it, and deletes its row; an insert that takes the gate after
// the clear looked reads the opt-out (#751 point 2), and so does a row that
// stepped aside: it gave the gate back and reads the switch again.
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
// insert commits: errSkipGone when one of them is already gone, errHeld when
// a delete holds one now. scopes are the row's, tenants theirs. A block that
// is in another scope by now (moved since the call read it) keeps the row
// only while that scope belongs to one of the row's tenants, else
// errSkipTenant: the row's tenants no longer answer for its text, and after
// their delete the scope's next owner would (#698 point B, #741 point 6).
func (r *Recorder) holdBlocks(ctx context.Context, tx pgx.Tx, ids, scopes, tenants []string) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, blocksHeldSQL, ids)
	if err != nil {
		return err
	}
	n := 0
	var scope string
	var moved []string
	if _, err := pgx.ForEachRow(rows, []any{&scope}, func() error {
		n++
		if !slices.Contains(scopes, scope) && !slices.Contains(moved, scope) {
			moved = append(moved, scope)
		}
		return nil
	}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == lockNotAvailable {
			return errHeld{key: "a block of " + strings.Join(scopes, ", ")}
		}
		return err
	}
	if n != len(ids) {
		return errSkipGone
	}
	if len(moved) == 0 {
		return nil
	}
	var foreign int
	if err := tx.QueryRow(ctx, foreignScopesSQL, moved, tenants).Scan(&foreign); err != nil {
		return err
	}
	if foreign > 0 {
		return errSkipTenant
	}
	return nil
}

// lockNotAvailable is the SQLSTATE of a lock a NOWAIT did not get.
const lockNotAvailable = "55P03"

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
func (r *Recorder) insertRow(ctx context.Context, tx pgx.Tx, rw *row, start time.Time, hdr headerCols, scopes []string, stored int64) (string, error) {
	c, p := rw.call, rw.packed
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
	if len(c.BlockIDs) == 0 {
		// The purge of the scope compares its cutoff with the call's start
		// (store.ArchiveCallStartKey); created_at is the attempt's.
		decode = withKey(decode, store.ArchiveCallStartKey, start.Add(-rw.lead).UTC().Format(time.RFC3339Nano))
	}
	var status *int16
	var respSize *int32
	if rw.status != 0 {
		s := int16(min(rw.status, 32767)) //nolint:gosec // G115: clamped
		status = &s
		n := int32(min(p.respBytes, 1<<31-1)) //nolint:gosec // G115: clamped
		respSize = &n
	}
	dur := int32(min(rw.dur.Milliseconds(), 1<<31-1)) //nolint:gosec // G115: clamped
	var xid string
	err := tx.QueryRow(ctx, insertSQL,
		nullStr(c.ID), nullStr(c.Group), attempt, rw.retry, c.Pipeline,
		nullStr(promptID), nullStr(promptVersion), nullStr(promptVariant),
		nullStr(rw.wire), nullStr(rw.path), backend, model, scopes, nullStr(c.Sensitivity),
		p.reqKey, p.reqZ, int32(min(p.reqBytes, 1<<31-1)), status, p.respZ, respSize, rw.complete, //nolint:gosec // G115: clamped
		jsonOrNull(hdr.response), nullStr(rw.errClass), dur, decode, p.inZ, c.Nonces, nullStr(r.opts.Version),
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

// sentJSON is one request of request_headers. head_cut is set when the head
// was not written in full (httpx.SentRequest.HeadCut); answer is the redirect
// a hop was answered with (httpx.HopAnswer). Both are left out otherwise.
type sentJSON struct {
	Method  string      `json:"method"`
	Target  string      `json:"target"`
	Headers [][2]any    `json:"headers"`
	HeadCut bool        `json:"head_cut,omitempty"`
	Answer  *answerJSON `json:"answer,omitempty"`
}

// answerJSON is the answer of a redirecting hop: its status, and its headers
// in the form of the headers column.
type answerJSON struct {
	Status  int            `json:"status"`
	Headers map[string]any `json:"headers"`
}

// headerText is a header value as the row's JSON holds it: the text, or
// {"base64": "…"} for one JSON text cannot carry as it is — bytes that are
// no UTF-8 (encoding/json would put U+FFFD in their place) or a NUL (which
// jsonb refuses, and with it the row). Either way the row says which bytes
// went on the wire (#698 point 21).
func headerText(v string) any {
	if utf8.ValidString(v) && !strings.Contains(v, "\x00") {
		return v
	}
	return map[string][]byte{"base64": []byte(v)}
}

// rowHeaders applies the level of archive.headers to the request headers
// the attempt wrote and to the response headers: all keeps every header
// with its value, no-credentials keeps every header and puts null in place
// of the value of each credential-carrying one (credentialHeader) and names
// it, none keeps no header. An empty or unknown level reads as all. The
// answer of a redirecting hop is held to the same level.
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
			return headerText(v)
		}
		// The two name lists hold canonical names, whatever the wire wrote
		// (HTTP/2 writes them in lower case): a query finds Authorization
		// whichever protocol carried it.
		if level == callarchive.HeadersNoCredentials {
			withheld = append(withheld, textproto.CanonicalMIMEHeaderKey(name))
			return nil
		}
		credential = append(credential, textproto.CanonicalMIMEHeaderKey(name))
		return headerText(v)
	}
	// The response side keeps its form of 204: canonical name -> all its
	// values in their order; a left-out header is name -> null.
	byName := func(h [][2]string) map[string]any {
		m := make(map[string]any, len(h))
		for _, p := range h {
			v := value(p[0], p[1])
			if v == nil {
				m[p[0]] = nil
				continue
			}
			vs, _ := m[p[0]].([]any)
			m[p[0]] = append(vs, v)
		}
		return m
	}
	if len(sent) > 0 {
		reqs := make([]sentJSON, 0, len(sent))
		for _, rq := range sent {
			s := sentJSON{Method: rq.Method, Target: rq.Target, Headers: make([][2]any, 0, len(rq.Header)), HeadCut: rq.HeadCut}
			for _, h := range rq.Header {
				s.Headers = append(s.Headers, [2]any{h[0], value(h[0], h[1])})
			}
			if a := rq.Answer; a != nil {
				s.Answer = &answerJSON{Status: a.Status, Headers: byName(a.Header)}
			}
			reqs = append(reqs, s)
		}
		out.request = marshalJSON(reqs)
	}
	if len(resp) > 0 {
		out.response = marshalJSON(byName(resp))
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
