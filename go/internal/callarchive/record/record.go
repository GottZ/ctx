// Package record is the call archive's recorder (issue #677): the
// httpx.Tap that copies the wire of a recorded model call, and the
// asynchronous writer that puts it into context_call_archive (migration
// 204). Recording never fails a call and never makes it wait: everything on
// the call's path is non-blocking — a copy into a buffer booked against a
// process-wide memory account, an append to a bounded queue — and every row
// that is not written is counted (Stats), never lost silently.
//
// What a row holds and when it is written (ENTWURF §E1–§E6 of the plan):
//
//   - Only calls whose call site put a callarchive.Call into the context:
//     no call context, no row (skipped_no_context). Each physical attempt
//     (the chain's attempts and httpx's retry) is one row. A call site
//     outside the chat chain asks the recorder's admission first
//     (callarchive.WithSite, Install): a call it refuses carries its
//     refusal instead, and its attempts count under that reason.
//   - Only while archive.record is on, for a pipeline in archive.pipelines,
//     at or below archive.max_sensitivity (an unknown sensitivity ranks as
//     credentials).
//   - Only when every scope of the call belongs to an active tenant that
//     archive.tenants lists and that has not opted out (archive.opt_out in
//     _global or in one of its scopes), and the call is anchored to the
//     tenants of its scopes: by the blocks its prompt shows, or by the
//     caller's home scope still belonging to the caller's tenant
//     (callarchive.Call.Anchored). The writer decides this per row at
//     the insert, under the tenant's run gate (store.TryRunTenant), whose
//     holders a tenant's delete waits for before it drains the archive —
//     never from the settings of the run that made the call.
//   - For a call made for a /v1 consumer (callarchive.Call.Consumer, #680
//     layer 4): only while the consumer records its requests
//     (record_bodies), read at the insert under the consumer's archive gate
//     (store.HoldArchiveConsumer) — a switch-off that committed before the
//     insert leaves no row, and one that comes later waits for the insert
//     to commit — and under the consumer's scopes as they stand then: its
//     tenant scope, or every scope of its tenant for a consumer without one.
//   - Within the budget: archive.max_bytes in all and
//     archive.pipeline_share of it per pipeline, counted from the last
//     measurement of the table plus what was written since (after a start
//     the first row waits for one, ensureMeasured); at most
//     archive.rows_per_minute rows per caller and minute. At the limit new
//     rows are refused and the old ones stay.
//
// A writer slot waits for no lock that a tenant's delete or a purge can hold
// for long: a row that finds the run gate of a tenant or a block it shows
// held steps aside and is tried again (park), and the rows of every other
// tenant go on (#698 point K).
//
// Nothing is blanked: the bodies, the path, the response headers and the
// inputs are stored byte for byte as they were sent and read.
//
// Source: https://github.com/GottZ/ctx
package record

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/store"
)

// Policy is the live configuration of the archive (the archive.* settings),
// read per call and per row.
type Policy struct {
	// Record is archive.record, the main switch.
	Record bool
	// Tenants are the ids of the tenants archive.tenants switched on.
	Tenants map[string]bool
	// Pipelines are the pipelines archive.pipelines records.
	Pipelines map[string]bool
	// MaxSensitivity is archive.max_sensitivity.
	MaxSensitivity string
	// MaxBytes is archive.max_bytes; PipelineShare archive.pipeline_share.
	MaxBytes      int64
	PipelineShare float64
	// RowsPerMinute is archive.rows_per_minute (per caller); <= 0: no limit.
	RowsPerMinute int
	// RetentionDays is archive.retention_days; <= 0: no time limit.
	RetentionDays int
	// Headers is archive.headers (callarchive.HeadersAll, HeadersNoCredentials,
	// HeadersNone), read by the writer for each row; "" or an unknown value
	// reads as HeadersAll, the setting's default.
	Headers string
}

// Options configure a Recorder.
type Options struct {
	Pool *pgxpool.Pool
	// Policy reads the live archive settings; nil records nothing.
	Policy func() Policy
	// Version is the ctx version stamped on each row.
	Version string

	// The bounds below are the process's own bookkeeping, not anybody's
	// policy (the llmlog writer's doctrine); zero takes the default.
	AccountBytes  int64         // the memory account (defaultAccountBytes)
	MaxQueue      int           // rows waiting for an insert slot (defaultMaxQueue)
	Slots         int           // concurrent inserts (defaultSlots)
	InsertTimeout time.Duration // per insert (defaultInsertTimeout)
	JanitorEvery  time.Duration // janitor interval (DefaultJanitorEvery)

	// Directory is archive.cold_dir, the directory for the archive's files; "": this
	// instance has none. With one, here or at another instance, no day leaves the table
	// unless a file has it (store.IntendArchiveStore).
	Directory string
	// Tidy runs before each run of the janitor, the first one at the start:
	// what a packing run that was stopped has left, and it returns the files that
	// stay, by attempt; nil when it did not look (cold.Tidy). DropPacked
	// takes the packed day that begins at day out of the table once its file
	// is checked (cold.Worker.Drop); its error says why the day stays, ErrBusy
	// for as long as something holds the archive, ErrSilent while their directory does
	// not answer, which Silent has the account of. All nil: this instance has
	// no directory for the archive's files.
	Tidy       func(ctx context.Context) (map[string]callarchive.KeptFile, error)
	DropPacked func(ctx context.Context, day time.Time) error
	Silent     func() *callarchive.SilentRun
	// Check runs after each run of the janitor: it has one of the archive's files checked,
	// and returns which, and those that did not pass their last check; nil: that is not
	// known (cold.Checker). Nil without a directory.
	Check func(ctx context.Context) (callarchive.FileCheck, []callarchive.UnfitFile, error)
	// CopyOrders copies the erasure orders that the directory lacks into it, after each run
	// of the janitor and when a deletion has ended (OrdersGiven, cold.CopyOrders). An error,
	// ErrBusy and ErrSilent among them, is that not all of them were looked at. Nil without
	// a directory.
	CopyOrders func(ctx context.Context) (CopiedOrders, error)
}

const (
	// defaultAccountBytes bounds the memory recording holds at once: the
	// request bodies and response copies of attempts in flight and of the
	// rows waiting to be compressed (the rows' own bytes and the copies each
	// under it, together under twice it: account). A thinking guard verdict
	// with logprobs is ≈ 0.8 MB raw (INVENTUR §1.3); 64 MiB hold about 80 of
	// them.
	defaultAccountBytes = 64 << 20
	// defaultMaxQueue bounds the rows waiting for an insert slot.
	defaultMaxQueue = 1024
	// defaultSlots: two concurrent inserts out of ctxd's 20 connections
	// (llmlog takes four, the gateway's recordings four).
	defaultSlots = 2
	// DefaultInsertTimeout bounds one insert, gate included; a COMMIT whose
	// answer it cuts off is asked about afterwards (committed).
	defaultInsertTimeout = callarchive.InsertTimeout
	// LockWait bounds the wait of a transaction that locks the archive against
	// deletions and inserts, for all its locks together (Locks): the drop of a
	// day, one a transaction, here and in internal/callarchive/cold, and the
	// publication of a file there. Who asks for a lock behind it waits as long.
	LockWait = callarchive.LockWait
	// DefaultJanitorEvery is the janitor's interval.
	DefaultJanitorEvery = 10 * time.Minute
	// lossWarnInterval throttles the loss WARN, process-wide.
	lossWarnInterval = time.Minute
)

// Stats are the recorder's counters since the process started (GET
// /api/status → call_archive), and the janitor's last measurement.
type Stats struct {
	Recorded           int64      `json:"recorded"`
	DroppedQueue       int64      `json:"dropped_queue"`
	Failed             int64      `json:"failed"`
	SkippedSensitivity int64      `json:"skipped_sensitivity"`
	SkippedBudget      int64      `json:"skipped_budget"`
	SkippedNoContext   int64      `json:"skipped_no_context"`
	SkippedTenant      int64      `json:"skipped_tenant"`
	SkippedUnlisted    int64      `json:"skipped_pipeline"`
	SkippedOff         int64      `json:"skipped_off"`
	SkippedGone        int64      `json:"skipped_gone"`
	SkippedConsumer    int64      `json:"skipped_consumer"`
	TeeOffMemory       int64      `json:"tee_off_memory"`
	Bytes              int64      `json:"bytes"`
	Oldest             *time.Time `json:"oldest,omitempty"`
	ChunksDropped      int64      `json:"chunks_dropped"`
	StrataLost         int64      `json:"strata_lost"`
	LastJanitor        *time.Time `json:"last_janitor,omitempty"`
	// Chunks and ChunksRead: the archive's chunks at the janitor's last
	// measurement and how many it read (the rest came from its cache).
	Chunks       int    `json:"chunks"`
	ChunksRead   int    `json:"chunks_read"`
	JanitorError string `json:"janitor_error,omitempty"`
	// DropsSkipped counts the drops of a day that was due which gave up behind
	// something that held the archive, LastDropSkipped is the last of them: the
	// next run tries again.
	DropsSkipped    int64      `json:"drops_skipped"`
	LastDropSkipped *time.Time `json:"last_drop_skipped,omitempty"`
	// DaysKept: days that were due at the janitor's last run and stay in the
	// table, because the archive has a file of them that did not pass its check
	// or cannot be read by this instance, because their rows came after it, because
	// they were to be packed and no file that the catalog knows has them, or because
	// nobody packed them and there is a directory for files (the log says which).
	DaysKept int `json:"days_kept"`
	// KeptDays are these days, oldest first, each with why it stays.
	KeptDays []KeptDay `json:"kept_days,omitempty"`
	// OwedDays are the days, due or not, whose packing was begun and had not come to a
	// file at the janitor's last run, oldest first: they stay until they are packed.
	OwedDays []store.OwedArchiveDay `json:"owed_days,omitempty"`
	// SilentRun is the run over the archive's files whose process does not come back from
	// their directory, now. Until it does no packed day is dropped, and what needs no
	// file goes on.
	SilentRun *callarchive.SilentRun `json:"silent_run,omitempty"`
	// LastFileCheck is the last check of a file of the archive, one a run of the janitor,
	// and UnfitFiles are those that did not pass their last one, damaged, missing or
	// unreadable, oldest day first. Both only with archive.cold_dir.
	LastFileCheck *callarchive.FileCheck  `json:"last_file_check,omitempty"`
	UnfitFiles    []callarchive.UnfitFile `json:"unfit_files,omitempty"`
	// OrderCopies says how many erasure orders are not in the directory of the archive's
	// files yet. Only where this instance has archive.cold_dir, or another one has or had it.
	OrderCopies *callarchive.OrderCopies `json:"order_copies,omitempty"`
}

// KeptDay is a day that is due and stays in the table.
type KeptDay struct {
	Day    time.Time `json:"day"`
	Reason string    `json:"reason"`
}

type counters struct {
	recorded, droppedQueue, failed                      atomic.Int64
	skippedSensitivity, skippedBudget, skippedNoContext atomic.Int64
	skippedTenant, skippedPipeline, skippedOff          atomic.Int64
	skippedGone, skippedConsumer                        atomic.Int64
	teeOffMemory, chunksDropped, strataLost             atomic.Int64
	dropsSkipped                                        atomic.Int64
}

// Recorder is the archive's tap and writer.
type Recorder struct {
	opts    Options
	enc     *zstd.Encoder
	account account
	budget  budget
	limit   callerLimit
	cnt     counters
	// tenantOf caches scope → tenantSeen as the writer last read it: Begin
	// skips a call early when a scope's tenant is known not to record. The
	// writer's check under the gate decides; the cache only saves work, and
	// an entry older than tenantCacheTTL is not used (a scope's next owner).
	tenantOf sync.Map

	// copies are the response copies on the account, per pipeline and per
	// live attempt (bookCopy, makeRoom).
	copies copies

	mu      sync.Mutex
	queue   []*row
	parking parking // rows that stepped aside, under mu
	running int
	pending atomic.Int64
	// open counts the attempts Begin admitted that have not ended (Settle).
	open atomic.Int64

	// now is the recorder's clock for an attempt's start and duration
	// (time.Now; a test sets a clock off the database's), and dbClock maps
	// it onto the database's for the writer.
	now     func() time.Time
	dbClock dbClock

	// encoders compress a response copy of several chunks (encodeResponse);
	// at most opts.Slots of them are kept.
	encoders chan *zstd.Encoder
	// hooks are test seams at the points where two goroutines meet (nil in
	// production).
	hooks hooks

	jmu    sync.Mutex
	jstats janitorStats
	// copied is what the last copying of the erasure orders found in the directory, under
	// jmu; ordersGiven wakes the janitor's loop for the next one, and copyFailed is that the
	// log has a failure, of the janitor's loop. orderCount is held by the count of the orders
	// that runs; ordersAsked numbers the counts as they were asked for, and ordersSaid is the
	// number of the one that the status has, both under jmu. overtaken is that the count behind
	// the last copying was overtaken twice (countOrders), of the janitor's loop as well.
	copied      CopiedOrders
	ordersGiven chan struct{}
	copyFailed  bool
	orderCount  chan struct{}
	ordersAsked int64
	ordersSaid  int64
	overtaken   bool
	// janitorRun serializes janitor runs. measureRun holds the measurement
	// that runs, the janitor's or the writer's first (ensureMeasured), one at
	// a time; chunkCache holds the per-pipeline sums of the chunks a run
	// read, under it. measured: one measurement succeeded; unmeasured: the
	// writer waited for one in vain and waits no more.
	janitorRun sync.Mutex
	// kept are the days the janitor had to leave in the table, under janitorRun.
	kept map[time.Time]keptDay
	// owed are the days that wait for their packing, as its last run found them, and
	// owedNamed those of them that the log has named; under janitorRun.
	owed      []store.OwedArchiveDay
	owedNamed map[time.Time]bool
	dir       string // what directory said at the start of the janitor's run; under janitorRun
	// unfitNamed are the files that did not pass their check, as the log has named them;
	// of the janitor's loop.
	unfitNamed map[string]callarchive.UnfitFile
	measureRun chan struct{}
	chunkCache map[string]chunkSums
	measured   atomic.Bool
	unmeasured atomic.Bool
	lastWarn   atomic.Int64
}

// New returns a recorder; Install makes it the process's tap.
func New(opts Options) *Recorder {
	if opts.AccountBytes <= 0 {
		opts.AccountBytes = defaultAccountBytes
	}
	if opts.MaxQueue <= 0 {
		opts.MaxQueue = defaultMaxQueue
	}
	if opts.Slots <= 0 {
		opts.Slots = defaultSlots
	}
	if opts.InsertTimeout <= 0 {
		opts.InsertTimeout = defaultInsertTimeout
	}
	if opts.JanitorEvery <= 0 {
		opts.JanitorEvery = DefaultJanitorEvery
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		// Only invalid options fail here; the options above are constant.
		panic("record: zstd encoder: " + err.Error())
	}
	r := &Recorder{opts: opts, enc: enc, now: time.Now, encoders: make(chan *zstd.Encoder, opts.Slots), measureRun: make(chan struct{}, 1), kept: map[time.Time]keptDay{}}
	r.account.limit = opts.AccountBytes
	r.budget.base = map[string]int64{}
	r.budget.since = map[string]int64{}
	r.budget.inflight = map[string]int64{}
	r.copies.held = map[string]int64{}
	r.copies.live = map[*tapAttempt]struct{}{}
	r.parking.groups = map[string]*parkedGroup{}
	r.ordersGiven = make(chan struct{}, 1)
	r.orderCount = make(chan struct{}, 1)
	return r
}

// current is the installed recorder (Install), read by the status page.
var current atomic.Pointer[Recorder]

// Install makes r the process's tap (httpx.SetTap), the admission the call
// sites outside the chat chain ask before they build a call context
// (callarchive.SetSiteCheck, siteRefusal) and the recorder the status page
// reads; nil removes all three.
func Install(r *Recorder) {
	current.Store(r)
	if r == nil {
		httpx.SetTap(nil)
		callarchive.SetSiteCheck(nil)
		return
	}
	httpx.SetTap(r)
	callarchive.SetSiteCheck(r.siteRefusal)
}

// Installed is the installed recorder, nil for none.
func Installed() *Recorder { return current.Load() }

// CurrentStats are the installed recorder's Stats; false without one.
func CurrentStats() (Stats, bool) {
	r := current.Load()
	if r == nil {
		return Stats{}, false
	}
	return r.Stats(), true
}

// KeptFiles are the finished files of stopped packing runs that the installed
// recorder's janitor left where they are when it last looked, by attempt.
func KeptFiles() map[string]callarchive.KeptFile {
	r := current.Load()
	if r == nil {
		return nil
	}
	r.jmu.Lock()
	defer r.jmu.Unlock()
	return r.jstats.keptFiles
}

// Stats returns the counters and the janitor's last measurement.
func (r *Recorder) Stats() Stats {
	r.jmu.Lock()
	j := r.jstats
	r.jmu.Unlock()
	s := Stats{
		Recorded:           r.cnt.recorded.Load(),
		DroppedQueue:       r.cnt.droppedQueue.Load(),
		Failed:             r.cnt.failed.Load(),
		SkippedSensitivity: r.cnt.skippedSensitivity.Load(),
		SkippedBudget:      r.cnt.skippedBudget.Load(),
		SkippedNoContext:   r.cnt.skippedNoContext.Load(),
		SkippedTenant:      r.cnt.skippedTenant.Load(),
		SkippedUnlisted:    r.cnt.skippedPipeline.Load(),
		SkippedOff:         r.cnt.skippedOff.Load(),
		SkippedGone:        r.cnt.skippedGone.Load(),
		SkippedConsumer:    r.cnt.skippedConsumer.Load(),
		TeeOffMemory:       r.cnt.teeOffMemory.Load(),
		ChunksDropped:      r.cnt.chunksDropped.Load(),
		StrataLost:         r.cnt.strataLost.Load(),
		Bytes:              r.budget.total(),
		JanitorError:       j.err,
		Chunks:             j.chunks,
		ChunksRead:         j.chunksRead,
		DropsSkipped:       r.cnt.dropsSkipped.Load(),
		DaysKept:           len(j.keptDays),
		KeptDays:           j.keptDays,
		OwedDays:           j.owedDays,
		SilentRun:          r.silent(),
		UnfitFiles:         j.unfitFiles,
		OrderCopies:        j.orderCopies,
	}
	if j.fileCheck != (callarchive.FileCheck{}) {
		c := j.fileCheck
		s.LastFileCheck = &c
	}
	if !j.skipped.IsZero() {
		k := j.skipped
		s.LastDropSkipped = &k
	}
	if !j.oldest.IsZero() {
		o := j.oldest
		s.Oldest = &o
	}
	if !j.at.IsZero() {
		a := j.at
		s.LastJanitor = &a
	}
	return s
}

// Admits reports whether p admits a call of pipeline acting for tenant at
// sensitivity: recording on, the pipeline listed, the tenant listed, the
// sensitivity at or below the ceiling (an unknown one ranks as
// credentials, an invalid ceiling admits nothing) — the checks Begin and
// the writer make, read once for the call site (callarchive.Admits).
func (p Policy) Admits(pipeline, tenant, sensitivity string) bool {
	return p.Record && p.Pipelines[pipeline] && p.Tenants[tenant] && !aboveCeiling(sensitivity, p)
}

// aboveCeiling: sensitivity ranks above p's archive.max_sensitivity (an
// unknown one ranks as credentials), or the ceiling is invalid.
func aboveCeiling(sensitivity string, p Policy) bool {
	return !backends.ValidSensitivity(backends.Sensitivity(p.MaxSensitivity)) ||
		backends.Sensitivity(sensitivity).Rank() > backends.Sensitivity(p.MaxSensitivity).Rank()
}

// siteRefusal is the admission of a call at its call site
// (callarchive.WithSite, installed by Install): Begin's checks in Begin's
// order, asked before the site copies or marshals anything for the call —
// the pipeline, the sensitivity, the tenants (an anchor, the caller's
// tenant listed, no scope known to belong to a tenant that does not record,
// knownOff) and the budget's room. The per-caller row limit is left to
// Begin: asking it takes a row of the limit. 0 admits the call, and Begin
// and the writer decide its rows as before. With recording off it refuses
// nothing: Begin records and counts nothing then.
func (r *Recorder) siteRefusal(pipeline, sensitivity, tenant string, scopes []string, anchored bool) callarchive.Refusal {
	pol := r.policy()
	switch {
	case !pol.Record:
		return 0
	case !pol.Pipelines[pipeline]:
		return callarchive.RefusedUnlisted
	case aboveCeiling(sensitivity, pol):
		return callarchive.RefusedSensitivity
	case !anchored || (tenant != "" && !pol.Tenants[tenant]) || r.knownOff(scopes, pol):
		return callarchive.RefusedTenant
	case !r.budget.room(pipeline, pol):
		return callarchive.RefusedBudget
	}
	return 0
}

// countRefused counts an attempt that reached the wire without a call
// context: under the reason its site refused the call for, as Begin counts
// a call it refuses; skipped_no_context without one.
func (r *Recorder) countRefused(why callarchive.Refusal) {
	switch why {
	case callarchive.RefusedUnlisted:
		r.cnt.skippedPipeline.Add(1)
	case callarchive.RefusedSensitivity:
		r.cnt.skippedSensitivity.Add(1)
	case callarchive.RefusedTenant:
		r.cnt.skippedTenant.Add(1)
	case callarchive.RefusedBudget:
		r.cnt.skippedBudget.Add(1)
	case callarchive.RefusedConsumer:
		r.cnt.skippedConsumer.Add(1)
	default:
		r.cnt.skippedNoContext.Add(1)
	}
}

func (r *Recorder) policy() Policy {
	if r.opts.Policy == nil {
		return Policy{}
	}
	return r.opts.Policy()
}

// Begin implements httpx.Tap: the admission of one physical attempt. All of
// it runs on the call's path and none of it waits.
func (r *Recorder) Begin(ctx context.Context, wire httpx.Wire, path string, body []byte) httpx.TapAttempt {
	pol := r.policy()
	if !pol.Record {
		return nil
	}
	call := callarchive.CallFrom(ctx)
	if call == nil || call.ID == "" {
		// A call its site refused before it built a context
		// (callarchive.WithSite) counts under the reason, as Begin would
		// have counted it; any other attempt without one is no_context.
		r.countRefused(callarchive.RefusalFrom(ctx))
		return nil
	}
	// The physical attempt counts before anything can refuse it: a retry
	// whose first send found no room is still a retry (#698 point 7).
	att := callarchive.AttemptFrom(ctx)
	retry := false
	if att != nil {
		retry = att.Try()
	} else {
		retry = call.Try()
	}
	if !pol.Pipelines[call.Pipeline] {
		r.cnt.skippedPipeline.Add(1)
		return nil
	}
	if aboveCeiling(call.Sensitivity, pol) {
		r.cnt.skippedSensitivity.Add(1)
		return nil
	}
	// A call no block and no caller ties to its tenants writes no row
	// (callarchive.Call.Anchored, #698 point 11). A call made for a /v1
	// consumer may name no scope yet (a consumer without a tenant scope:
	// the insert names its tenant's); its tenant as the door read it is
	// checked here, the insert reads it again (#680 layer 4).
	if (len(call.Scopes) == 0 && call.Consumer == "") || !call.Anchored() || r.knownOff(call.Scopes, pol) ||
		(call.Consumer != "" && call.HomeTenant != "" && !pol.Tenants[call.HomeTenant]) {
		r.cnt.skippedTenant.Add(1)
		return nil
	}
	if !r.budget.room(call.Pipeline, pol) || !r.limit.allow(callerKey(call), pol.RowsPerMinute, time.Now()) {
		r.cnt.skippedBudget.Add(1)
		return nil
	}
	// The request body and the call's inputs stay referenced until the
	// writer compressed the row: both are booked, as the row's own bytes
	// (account.takeRow: the response copies on the account take none of
	// their room).
	n := int64(len(body) + len(call.Inputs))
	if !r.account.takeRow(n) {
		r.cnt.teeOffMemory.Add(1)
		r.warnLoss("call archive: memory account full, attempt not recorded", call.Pipeline)
		return nil
	}
	r.open.Add(1)
	return &tapAttempt{r: r, row: &row{
		call: call, att: att, retry: retry, wire: string(wire), path: path, req: body, booked: n, start: r.now(), lead: call.Age(),
	}}
}

// tenantSeen is a scope's tenant as the writer read it, and when.
type tenantSeen struct {
	tenant string
	at     time.Time
}

// tenantCacheTTL bounds how long Begin trusts a scope's cached tenant.
const tenantCacheTTL = time.Minute

// knownOff: a scope of the call is known (from the writer's read within
// tenantCacheTTL) to belong to a tenant that does not record.
func (r *Recorder) knownOff(scopes []string, pol Policy) bool {
	now := time.Now()
	for _, s := range scopes {
		v, ok := r.tenantOf.Load(s)
		if !ok {
			continue
		}
		if seen := v.(tenantSeen); now.Sub(seen.at) < tenantCacheTTL && !pol.Tenants[seen.tenant] {
			return true
		}
	}
	return false
}

func callerKey(c *callarchive.Call) string {
	if c.Caller != "" {
		return c.Caller
	}
	return "background:" + c.Pipeline
}

// tapAttempt is one attempt being recorded (httpx.TapAttempt). The response
// copy is a list of chunks (copyChunk) that grows by a chunk at a time, each
// booked against the account before it is allocated and never copied again:
// a long stream's copy holds no more than the account granted it, and its
// growth neither copies what it holds nor leaves an old buffer behind. No
// room ends the copy for good.
//
// Write and Done take the attempt's lock: a caller may close a body from
// another goroutine than the one reading it (a stream ended from outside),
// and after Done the row belongs to the writer — a late Write copies
// nothing.
type tapAttempt struct {
	r   *Recorder
	row *row
	// held is row.respCap for makeRoom, which reads it without the lock.
	held atomic.Int64
	mu   sync.Mutex
	// announced is the Content-Length of an answer with status 200, 0
	// without one.
	announced int64
	teeOff    bool
	done      bool
	// lost: the headers found no room on the memory account; the row is
	// not written.
	lost bool
}

func (a *tapAttempt) Failed(kind string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.done {
		return
	}
	a.done = true
	a.row.errClass = kind
	a.row.dur = a.r.now().Sub(a.row.start)
	a.finish()
}

// Response books the response headers against the memory account (they
// stay referenced until the writer stored the row); no room loses the row.
func (a *tapAttempt) Response(status int, headers [][2]string) io.Writer {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.row.status = status
	for _, h := range headers {
		// Of an answer with another status the readers take the first KiB.
		if status == 200 && h[0] == "Content-Length" {
			a.announced, _ = strconv.ParseInt(h[1], 10, 64)
		}
	}
	if a.bookHeaders(pairBytes(headers)) {
		a.row.headers = headers
	}
	return a
}

// Sent books the request headers the attempt wrote (httpx.SentRequest) and
// keeps them for the row; no room on the account loses the row. httpx calls
// it before Response, so the headers are booked before the response copy
// takes its room: a copy that stops later leaves a row with its headers and
// response_complete = false.
func (a *tapAttempt) Sent(reqs []httpx.SentRequest) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.done {
		return
	}
	var n int64
	for _, rq := range reqs {
		n += sentBytes(rq)
	}
	if a.bookHeaders(n) {
		a.row.sent = reqs
	}
}

// bookHeaders books n bytes of headers for the row, as its own bytes
// (account.takeRow: another attempt's response copy that fills the account
// takes none of their room). A row whose headers do not fit is not written
// at all (counted as tee_off_memory, like a request body that does not fit
// at Begin): the recorder leaves no header out on its own, only
// archive.headers does.
func (a *tapAttempt) bookHeaders(n int64) bool {
	if a.lost {
		return false
	}
	if !a.r.account.takeRow(n) {
		a.lost = true
		return false
	}
	a.row.booked += n
	return true
}

// finish hands the row to the writer, or gives back what a lost row booked.
// Under a.mu.
func (a *tapAttempt) finish() {
	defer a.r.open.Add(-1) // after enqueue: Settle sees the row, or its end
	a.r.copies.end(a)
	if a.lost {
		a.r.release(a.row)
		a.row.headers, a.row.sent = nil, nil
		a.r.cnt.teeOffMemory.Add(1)
		a.r.warnLoss("call archive: memory account full, attempt not recorded", a.row.call.Pipeline)
		return
	}
	a.r.enqueue(a.row)
}

// sentBytes is the bytes of what a row holds of one request it wrote: the
// request line, the header fields, and the answer of a redirecting hop.
func sentBytes(rq httpx.SentRequest) int64 {
	n := int64(len(rq.Method)+len(rq.Target)) + pairBytes(rq.Header)
	if rq.Answer != nil {
		n += pairBytes(rq.Answer.Header)
	}
	return n
}

// pairBytes is the bytes of the names and values of a header list.
func pairBytes(h [][2]string) int64 {
	var n int64
	for _, p := range h {
		n += int64(len(p[0]) + len(p[1]))
	}
	return n
}

// The chunks of a response copy: the first holds minChunk bytes, each next
// one as many as the copy holds already (the copy's room at most doubles, as
// a doubling buffer's would), between minChunk and maxChunk — and more than
// that only for a write that needs it, or for the rest of an announced answer
// on a full account (bookCopy), up to maxChunk. The last chunk of an answer
// that announced its length ends with it, so such a copy books that length and
// no more. The unused room of a copy is less than its last chunk. A chunk is
// allocated once and never copied: a copy grows without a second buffer beside
// it and without moving what it holds.
const (
	minChunk = 4 << 10
	maxChunk = 1 << 20
)

// Write copies p into the response copy, or nothing once the account had no
// room. It never fails and never blocks. A chunk is booked before it is
// allocated; one that finds no room switches the copy off for good and gives
// back every chunk it held (the row is written without its response and with
// response_complete = false).
func (a *tapAttempt) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.teeOff || a.done || a.lost {
		return len(p), nil
	}
	for rest := p; len(rest) > 0; {
		if n := len(a.row.resp); n > 0 {
			last := a.row.resp[n-1]
			if room := cap(last) - len(last); room > 0 {
				k := min(room, len(rest))
				a.row.resp[n-1] = append(last, rest[:k]...)
				a.row.respLen += k
				rest = rest[k:]
				continue
			}
		}
		size := min(max(a.row.respCap, len(rest), minChunk), maxChunk)
		if left := a.announced - int64(a.row.respCap); left > 0 {
			size = int(min(int64(size), left))
		}
		if h := a.r.hooks.beforeChunk; h != nil {
			h()
		}
		size = int(a.r.bookCopy(a, int64(size)))
		if size == 0 {
			a.stopCopy()
			return len(p), nil
		}
		a.row.respCap += size
		a.held.Store(int64(a.row.respCap))
		a.row.resp = append(a.row.resp, make([]byte, 0, size))
	}
	return len(p), nil
}

// stopCopy switches the response copy off for good: the chunks go back to
// the account, the row keeps its request and headers and says its response
// is not whole. Under a.mu.
func (a *tapAttempt) stopCopy() {
	a.teeOff = true
	a.r.copies.end(a)
	a.r.giveCopy(a.row)
	a.held.Store(0)
	a.row.teeOff = true
	a.r.cnt.teeOffMemory.Add(1)
	a.r.warnLoss("call archive: memory account full, response copy stopped", a.row.call.Pipeline)
}

func (a *tapAttempt) Done(read int64, complete bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.done {
		return
	}
	a.done = true
	a.row.dur = a.r.now().Sub(a.row.start)
	a.row.complete = complete && !a.teeOff && int64(a.row.respLen) == read
	a.finish()
}

// copies is who holds the response copies on the memory account: the bytes
// per pipeline (those of the rows in the queue included) and the attempts
// that still copy, by which a full account makes room (makeRoom).
type copies struct {
	mu   sync.Mutex
	held map[string]int64
	live map[*tapAttempt]struct{}
}

// add counts n bytes the live attempt a booked.
func (c *copies) add(a *tapAttempt, n int64) {
	c.mu.Lock()
	c.held[a.row.call.Pipeline] += n
	c.live[a] = struct{}{}
	c.mu.Unlock()
}

// end takes a from the attempts that still copy.
func (c *copies) end(a *tapAttempt) {
	c.mu.Lock()
	delete(c.live, a)
	c.mu.Unlock()
}

// sub counts n bytes of pipeline given back.
func (c *copies) sub(pipeline string, n int64) {
	c.mu.Lock()
	if c.held[pipeline] -= n; c.held[pipeline] <= 0 {
		delete(c.held, pipeline)
	}
	c.mu.Unlock()
}

// bookCopy books a chunk of n bytes for a's response copy and returns what it
// booked. A full account makes room when a pipeline holds more than its share
// of it (makeRoom). An answer that announced its length then asks for all that
// is still to come of it, and books that at once, up to maxChunk: no other
// copy stops for the first part of one that finds no room for the rest. One
// without a length can only ask for its next chunk, and a later chunk of it
// may still find no room. 0: there is no room, and the copy stops. Under a.mu.
func (r *Recorder) bookCopy(a *tapAttempt, n int64) int64 {
	for !r.account.take(n) {
		// A length can be any int64: one past the account asks for one byte
		// more than it has.
		rest := max(n, min(a.announced-int64(a.row.respCap), r.account.limit+1))
		n = min(rest, maxChunk)
		if !r.makeRoom(a, rest) {
			return 0
		}
	}
	r.copies.add(a, n)
	return n
}

// makeRoom stops response copies until n more bytes of a's find room and
// reports whether they do. The account is one for every pipeline, and one
// pipeline's long streams can hold it for minutes; a pipeline that stays
// within archive.pipeline_share of it (the share it has of the byte budget)
// takes its room back from one that is over (#741 point 3): the longest copies
// there end, as they would have at their own next chunk, until there is room
// or the pipeline is back at its share. While nobody else needs the room a
// pipeline uses all of it.
//
// It stops nothing unless that makes the room: a pipeline's bytes can be in
// rows that wait for the writer, which nothing stops, and then its small live
// copies would go for a copy that is lost anyway. Nothing here waits: a copy
// that is being written this moment is passed over for the next one. Under
// a.mu.
func (r *Recorder) makeRoom(a *tapAttempt, n int64) bool {
	s := r.policy().PipelineShare
	if s <= 0 || s >= 1 {
		return false
	}
	share := int64(float64(r.account.limit) * s)
	mine := a.row.call.Pipeline
	var live []*tapAttempt
	over := map[string]int64{} // what each pipeline holds above its share
	r.copies.mu.Lock()
	if r.copies.held[mine]+n <= share {
		for v := range r.copies.live {
			p := v.row.call.Pipeline
			if above := r.copies.held[p] - share; p != mine && above > 0 {
				live, over[p] = append(live, v), above
			}
		}
	}
	r.copies.mu.Unlock()
	slices.SortFunc(live, func(x, y *tapAttempt) int { return cmp.Compare(y.held.Load(), x.held.Load()) })
	// Locked until all of them are counted, so that they give what was counted.
	var stop []*tapAttempt
	defer func() {
		for _, v := range stop {
			v.mu.Unlock()
		}
	}()
	missing := r.account.used.Load() + n - r.account.limit
	for _, v := range live {
		if missing <= 0 {
			break
		}
		p := v.row.call.Pipeline
		if over[p] <= 0 || !v.mu.TryLock() {
			continue
		}
		stop = append(stop, v)
		if !v.teeOff && !v.done {
			missing -= int64(v.row.respCap)
			over[p] -= int64(v.row.respCap)
		}
	}
	if missing > 0 {
		return false
	}
	for _, v := range stop {
		if !v.teeOff && !v.done {
			v.stopCopy()
		}
	}
	return true
}

// giveCopy gives back the response copy rw holds, once.
func (r *Recorder) giveCopy(rw *row) {
	if n := int64(rw.respCap); n > 0 {
		r.account.give(n)
		r.copies.sub(rw.call.Pipeline, n)
	}
	rw.resp, rw.respLen, rw.respCap = nil, 0, 0
}

// release gives back everything rw holds on the memory account, once: its
// own bytes and its copy.
func (r *Recorder) release(rw *row) {
	r.account.giveRow(rw.booked)
	rw.booked, rw.req = 0, nil
	r.giveCopy(rw)
}

// warnLoss logs a loss at WARN at most once per lossWarnInterval.
func (r *Recorder) warnLoss(msg, pipeline string) {
	now := time.Now().UnixNano()
	last := r.lastWarn.Load()
	if last != 0 && now-last < int64(lossWarnInterval) {
		return
	}
	if !r.lastWarn.CompareAndSwap(last, now) {
		return
	}
	s := r.Stats()
	slog.Warn(msg, "pipeline", pipeline,
		"dropped_queue_total", s.DroppedQueue, "failed_total", s.Failed,
		"tee_off_memory_total", s.TeeOffMemory)
}

// account is the process-wide memory account of the recording. Nothing on
// it waits. A response copy books its chunks with take, which refuses when
// the limit would be passed. A row's own bytes (its request body and inputs,
// its headers) are booked with takeRow, which refuses only when the own bytes
// of all rows would pass the limit: copies that fill the account cost the
// next chunk of a copy, never another attempt its row (#770). What is booked
// stays under twice the limit: the rows' own bytes stay under it, and so do
// the copies, since a chunk is booked only while used, which counts every
// copy, leaves room for it. Above the limit it stays only until the copies
// that filled it stop or are written: their next chunk finds no room.
type account struct {
	used  atomic.Int64 // everything booked: the rows' own bytes and the copies
	rows  atomic.Int64 // the rows' own bytes
	limit int64
	// afterLoad is a test seam between take's read of used and its
	// compare-and-swap (nil in production).
	afterLoad func()
}

func (a *account) take(n int64) bool {
	if n <= 0 {
		return true
	}
	for {
		u := a.used.Load()
		if a.afterLoad != nil {
			a.afterLoad()
		}
		if u+n > a.limit {
			return false
		}
		if a.used.CompareAndSwap(u, u+n) {
			return true
		}
	}
}

// hooks are the recorder's test seams.
type hooks struct {
	// beforeChunk runs in Write before a chunk of the response copy is
	// booked, under the attempt's lock.
	beforeChunk func()
	// beforeInsert runs in a row's transaction once it holds every gate and
	// block and has read the switches, before its INSERT: an insert in
	// flight.
	beforeInsert func()
}

func (a *account) give(n int64) {
	if n > 0 {
		a.used.Add(-n)
	}
}

// takeRow books n of a row's own bytes: refused only when the rows' own
// bytes would pass the limit, whatever the copies hold.
func (a *account) takeRow(n int64) bool {
	if n <= 0 {
		return true
	}
	for {
		u := a.rows.Load()
		if u+n > a.limit {
			return false
		}
		if a.rows.CompareAndSwap(u, u+n) {
			a.used.Add(n)
			return true
		}
	}
}

// giveRow gives back n of a row's own bytes.
func (a *account) giveRow(n int64) {
	if n > 0 {
		a.rows.Add(-n)
		a.used.Add(-n)
	}
}

// callerLimit counts rows per caller in the current minute.
type callerLimit struct {
	mu     sync.Mutex
	minute int64
	n      map[string]int
}

func (l *callerLimit) allow(key string, perMinute int, now time.Time) bool {
	if perMinute <= 0 {
		return true
	}
	m := now.Unix() / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	if m != l.minute || l.n == nil {
		l.minute, l.n = m, map[string]int{}
	}
	if l.n[key] >= perMinute {
		return false
	}
	l.n[key]++
	return true
}

// budget is the running sum of the archive's stored bytes per pipeline: the
// last measurement (base), plus what the writer committed since
// (since), plus what it admitted and has not committed yet (inflight).
type budget struct {
	mu       sync.Mutex
	base     map[string]int64
	since    map[string]int64
	inflight map[string]int64
}

func (b *budget) usage(pipeline string) (mine, total int64) {
	for _, m := range []map[string]int64{b.base, b.since, b.inflight} {
		for p, v := range m {
			total += v
			if p == pipeline {
				mine += v
			}
		}
	}
	return mine, total
}

// share is the bytes one pipeline may hold.
func share(pol Policy) int64 {
	s := pol.PipelineShare
	if s <= 0 || s > 1 {
		s = 1
	}
	return int64(float64(pol.MaxBytes) * s)
}

// room: the pipeline and the archive are below their limits (Begin's early
// check; admit decides with the row's size).
func (b *budget) room(pipeline string, pol Policy) bool {
	if pol.MaxBytes <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	mine, total := b.usage(pipeline)
	return mine < share(pol) && total < pol.MaxBytes
}

// admit books n bytes for pipeline when they fit: the pipeline's share and
// the whole budget are never passed (a burst between two janitor runs ends
// at the share, the row that would pass it is refused).
func (b *budget) admit(pipeline string, n int64, pol Policy) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if pol.MaxBytes > 0 {
		mine, total := b.usage(pipeline)
		if mine+n > share(pol) || total+n > pol.MaxBytes {
			return false
		}
	}
	b.inflight[pipeline] += n
	return true
}

// commit moves an admitted row's bytes to the committed sum.
func (b *budget) commit(pipeline string, n int64) {
	b.mu.Lock()
	b.inflight[pipeline] -= n
	b.since[pipeline] += n
	b.mu.Unlock()
}

// refund takes back what admit booked for a row that was not written.
func (b *budget) refund(pipeline string, n int64) {
	b.mu.Lock()
	b.inflight[pipeline] -= n
	b.mu.Unlock()
}

func (b *budget) total() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, t := b.usage("")
	return t
}
