// Package callarchive carries what the call archive (issue #677, ENTWURF
// §E1–§E3 of the plan) needs to know about a model call beyond its wire: the
// call context a call site sets (call id, group, pipeline, prompt identity,
// the prompt builder's inputs, the nonces, the scopes whose content the
// prompt shows, the sensitivity) and the attempt context the chain walk sets
// per attempt (backend, chain index, provider class, model, the decode
// options that never go on the wire). Both ride the context.Context of the
// call down to httpx.DoRetryOnce, where the recorder (package
// callarchive/record) reads them.
//
// This package is a leaf: the standard library and the uuid module, nothing
// of ctx. The llm package and the model-facing packages that import it must
// not pull the corpus or the store in through it.
//
// Source: https://github.com/GottZ/ctx
package callarchive

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Call is one call site's call: one logical model call, which the chain walk
// may make as several physical attempts (one archive row each). A call site
// builds it only while Enabled() says recording is on; the recorder decides
// per row whether it is written.
type Call struct {
	// ID is the call's own id (uuid v7), stamped into the llmlog row's
	// metadata.call_id: the bridge from the archive to the llmlog row.
	ID string
	// Group ties calls that are read together: both orders of a guard
	// verdict pair, the pairs of a decide series. "" for none.
	Group string
	// Pipeline is the llmlog pipeline the call logs under.
	Pipeline string
	// The prompt identity of the system prompt (prompts.Identity).
	PromptID, PromptVersion, PromptVariant string
	// Inputs are the prompt builder's inputs, JSON, in the form the
	// package's bench shims take them: what a later build of the builder
	// renders the same case from. Marshalled by the call site at the call,
	// so a later change of the caller's values does not reach the row.
	Inputs json.RawMessage
	// Nonces are the promptguard nonces the build used. The recorder
	// replaces exactly these with the null nonce for the row's request key,
	// never a pattern (a user's own "id=<16 hex>" stays as written).
	Nonces []string
	// Scopes are the scopes of every block whose text or title the prompt
	// shows. The recorder resolves the tenant of each, and writes the row
	// only when every one of them has recording on; empty: no row.
	Scopes []string
	// BlockIDs are the ids of every block whose text or title the prompt
	// shows. The recorder writes the row only while all of them exist, and
	// a hard delete of one of them (a scope purge, a tenant delete) takes
	// the row, whatever scope it names.
	BlockIDs []string
	// Sensitivity is the sensitivity of what the prompt shows: the one the
	// call's chain resolved at, or higher where the chain resolves below the
	// blocks it shows (the daily report reads titles at a constant
	// internal). archive.max_sensitivity is held against it.
	Sensitivity string
	// Caller is who the call is attributed to for the per-caller row limit:
	// an api key id or consumer id, "" for a background run.
	Caller string
	// HomeScope and HomeTenant anchor a request-bound call to the caller it
	// acts for (Owner): the caller's home scope, which is one of Scopes,
	// and the tenant that scope belonged to when the call was made. The
	// recorder writes the row only while HomeScope still belongs to
	// HomeTenant, so a home scope handed to another tenant after the
	// caller's tenant was deleted does not take the row over (#698 point
	// 11). A call whose prompt shows no block (BlockIDs empty) is held to
	// its scopes by this pair alone, and without it the recorder refuses
	// the call. Both "" for a background run.
	HomeScope, HomeTenant string
	// Consumer is the /v1 model consumer the call is made for (#680 layer
	// 4): the backend side of a gateway request and the translation of a
	// recording carry that consumer's content and no block's. The recorder
	// writes such a row only while the consumer records its requests
	// (record_bodies), read at the insert under the consumer's archive gate
	// (store.HoldArchiveConsumer) — a switch-off that commits before the
	// insert leaves no row, and one that comes later waits for the insert —
	// and the row names the consumer's scopes as they stand then: its tenant scope, or
	// every scope of its tenant for a consumer without one. For such a call
	// HomeTenant, HomeScope and Scopes are what the door read: the
	// recorder's early checks use them, the insert reads them again. ""
	// for every other call.
	Consumer string

	began time.Time    // when NewCall made it (Age)
	tries atomic.Int32 // physical attempts begun without an Attempt context
}

// Age is how long ago NewCall made c, on this process's monotonic clock; 0
// for a Call made without it. The recorder puts the call's start before the
// attempt's with it: a fallback attempt that begins after a purge of the
// scope sends what its call read before it (#698 point G).
func (c *Call) Age() time.Duration {
	if c.began.IsZero() {
		return 0
	}
	return time.Since(c.began)
}

// Refused asks the recorder's admission (SetSiteCheck, the one WithSite
// asks) for c: the reason it would refuse the call's attempts for now, 0 for
// a call it admits or without a recorder. A call site of the chat chain asks
// it once c names its pipeline, sensitivity, scopes and anchor and before it
// marshals the builder's inputs, and puts the refusal in the call's place
// (WithRefusal): a call that writes no row copies nothing for it.
func (c *Call) Refused() Refusal {
	f := siteCheck.Load()
	if f == nil {
		return 0
	}
	return (*f)(c.Pipeline, c.Sensitivity, c.HomeTenant, c.Scopes, c.Anchored() && (len(c.Scopes) > 0 || c.Consumer != ""))
}

// Anchored reports whether the recorder can tie every scope of c to the
// tenant it belonged to when the call was made: through the blocks the
// prompt shows (a hard delete of one of them takes the row, and a block of
// a deleted tenant is gone), through the caller's home scope and tenant, or
// through the consumer the call is made for (Consumer: the insert reads the
// consumer's tenant and scopes under the consumer's archive gate). A home scope
// without its tenant is no anchor. An unanchored call writes no row: a
// scope that changed hands between the call and the insert would otherwise
// give its row to the next owner.
func (c *Call) Anchored() bool {
	if c.Consumer != "" {
		return true
	}
	if c.HomeScope != "" && c.HomeTenant == "" {
		return false
	}
	return len(c.BlockIDs) > 0 || c.HomeTenant != ""
}

// Owner is who a model call acts for: for a request the tenant of the
// authenticated caller and the caller's home scope, set once by the handler
// that serves it; for a background call about one scope (the daily report)
// that scope and the tenant it belongs to, read by the call site. A call
// site that builds a Call under it adds the home scope to the call's scopes
// and anchors the call to the tenant (Call.HomeScope, Call.HomeTenant). A
// background run over blocks has none: its blocks anchor it. An owner with
// a home scope and no tenant (its tenant could not be read) anchors
// nothing, whatever blocks the call shows: the call writes no row.
type Owner struct {
	Tenant, HomeScope string
}

type ownerKey struct{}

// WithOwner returns ctx naming o as the owner of the calls made under it.
// An owner without a home scope leaves ctx unchanged.
func WithOwner(ctx context.Context, o Owner) context.Context {
	if o.HomeScope == "" {
		return ctx
	}
	return context.WithValue(ctx, ownerKey{}, o)
}

// OwnerFrom is the owner WithOwner put into ctx; false for none.
func OwnerFrom(ctx context.Context) (Owner, bool) {
	o, ok := ctx.Value(ownerKey{}).(Owner)
	return o, ok
}

// Own adds the owner of ctx to c: its home scope to the scopes and the
// anchor pair. Without an owner c stays as it is (a background call).
func (c *Call) Own(ctx context.Context) {
	o, ok := OwnerFrom(ctx)
	if !ok {
		return
	}
	c.Scopes = SortedSet(append(c.Scopes, o.HomeScope)...)
	c.HomeScope, c.HomeTenant = o.HomeScope, o.Tenant
}

// SortedSet is the sorted set of the non-empty strings of xs.
func SortedSet(xs ...string) []string {
	out := make([]string, 0, len(xs))
	for _, s := range xs {
		if s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Site is what a model call site outside the chat chain — an embedding, a
// cross-encoder rerank (#680 layer 3), the backend side of a /v1 request
// (layer 4) — tells the archive about its call
// besides its pipeline (WithSite): the sensitivity of what it sends, the
// caller it is attributed to, the inputs its body is built from, and the
// scopes and ids of the blocks whose text or title the body carries. The
// call's scopes and its anchor follow the rule of the chat chain (#716): a
// row names the scopes of the blocks its input shows and is held to them by
// those blocks; an input that carries the caller's own text (a search query)
// acts for the caller, whose home scope joins the scopes and anchors the
// call.
type Site struct {
	Sensitivity string
	// Caller is the api key id the call is attributed to (Call.Caller),
	// "" for a background call.
	Caller string
	// Inputs are the inputs the call's body is built from (Call.Inputs),
	// marshalled only for a call the archive admits (WithSite).
	Inputs any
	// Scopes and BlockIDs are those of every block whose text or title the
	// body carries.
	Scopes, BlockIDs []string
	// ForCaller: the body carries the caller's own text. The owner of ctx
	// (WithOwner) joins the call (Call.Own); without one the call gets no
	// context — the caller's text would otherwise go under the scopes of
	// the blocks beside it alone, and the caller's tenant would neither
	// decide nor offboard the row (llm.archiveCall's rule).
	ForCaller bool
	// Consumer, when not nil, is the /v1 consumer the call is made for
	// (#680 layer 4, Call.Consumer): the call carries that consumer's
	// content, and the consumer, not an owner of ctx, anchors it — ForCaller
	// is then not read. A consumer that does not record its requests gets
	// no call context: its refusal (RefusedConsumer) in its place.
	Consumer *Consumer
}

// Consumer is a /v1 model consumer as the door read it (auth.ConsumerAuth)
// for a call made for it (Site.Consumer): its id, its tenant, its tenant
// scope ("" for a consumer without one) and whether it records its
// requests (record_bodies). Recording never covers more of a consumer than
// that switch does: a call of a consumer that does not record writes no
// row, and the recorder reads the switch again at each row's insert.
type Consumer struct {
	ID, Tenant, Scope string
	Records           bool
}

// WithSite puts the call context of a call of pipeline described by s into
// ctx while recording is on (Enabled) and returns it with the call's id, for
// the llmlog row's metadata.call_id; off, or for a ForCaller call without an
// owner, ctx as it is and "". A call for a /v1 consumer that does not record
// (Site.Consumer) gets its refusal (RefusedConsumer) in place of a context.
// Off it costs Enabled's check. The pipeline is
// a parameter and no field of Site: a keyed pipeline literal is a prompt
// site to promptguard's call-site census, and these calls build no prompt.
//
// The archive admits the call before anything is copied or marshalled for
// it (the rule of #680 layer 2, Admits): a call the recorder would refuse —
// its pipeline not listed, its sensitivity above the ceiling, a tenant that
// does not record or no anchor, no room in the budget (SetSiteCheck) — gets
// its refusal in place of a call context (WithRefusal) and "", and costs
// what a call with recording off costs, plus the check. The recorder counts
// its attempts under that reason, as it counted the refused call before.
func WithSite(ctx context.Context, pipeline string, s Site) (context.Context, string) {
	if !Enabled() {
		return ctx, ""
	}
	if k := s.Consumer; k != nil && (!k.Records || k.ID == "") {
		return WithRefusal(ctx, RefusedConsumer), ""
	}
	o, owned := OwnerFrom(ctx)
	if s.ForCaller && !owned && s.Consumer == nil {
		return ctx, ""
	}
	if why := siteRefusal(pipeline, s, o); why != 0 {
		return WithRefusal(ctx, why), ""
	}
	c := NewCall(pipeline)
	c.Group = GroupFrom(ctx)
	if s.Inputs != nil {
		c.Inputs = MarshalInputs(s.Inputs)
	}
	c.Scopes = SortedSet(s.Scopes...)
	c.BlockIDs = SortedSet(s.BlockIDs...)
	c.Sensitivity = s.Sensitivity
	c.Caller = s.Caller
	switch {
	case s.Consumer != nil:
		c.ForConsumer(*s.Consumer)
	case s.ForCaller:
		c.Own(ctx)
	}
	return WithCall(ctx, c), c.ID
}

// ForConsumer makes c a call made for the /v1 consumer k (Call.Consumer):
// the consumer's id, and its tenant and tenant scope as the door read them —
// the scope joins the scopes, for the recorder's early checks.
func (c *Call) ForConsumer(k Consumer) {
	c.Consumer = k.ID
	c.HomeTenant, c.HomeScope = k.Tenant, k.Scope
	c.Scopes = SortedSet(append(c.Scopes, k.Scope)...)
}

// Refusal is why the archive refused a call at its call site (WithSite),
// before the site built its call context: the reason the recorder counts
// the call's attempts under. 0 is none.
type Refusal uint8

// The reasons, in the order the recorder checks them (record.Recorder.Begin).
const (
	// RefusedUnlisted: the pipeline is not in archive.pipelines
	// (skipped_pipeline).
	RefusedUnlisted Refusal = 1 + iota
	// RefusedSensitivity: the call's sensitivity is above
	// archive.max_sensitivity (skipped_sensitivity).
	RefusedSensitivity
	// RefusedTenant: the caller's tenant is not in archive.tenants, a scope
	// of the call is known to belong to a tenant that is not, or the call
	// has no anchor (Call.Anchored) (skipped_tenant).
	RefusedTenant
	// RefusedBudget: the pipeline's share or the archive is full
	// (skipped_budget).
	RefusedBudget
	// RefusedConsumer: the call is made for a /v1 consumer that does not
	// record its requests, record_bodies off (skipped_consumer, #680 layer
	// 4). Checked first, at the call site; the writer reads the switch again
	// at each insert.
	RefusedConsumer
)

// siteCheck is the recorder's admission of a call at its call site; the
// recorder installs it (record.Install). nil: WithSite admits every call.
var siteCheck atomic.Pointer[func(pipeline, sensitivity, tenant string, scopes []string, anchored bool) Refusal]

// SetSiteCheck installs the check WithSite asks before it builds a call
// context (nil: none, every call is built while Enabled). It gets the
// call's pipeline and sensitivity, the tenant of the caller it acts for (""
// for a background call), the scopes of the blocks it shows (and the
// caller's home scope for a call that acts for the caller) and whether
// the call has an anchor (Call.Anchored, with at least one scope), and
// answers the first reason the recorder would refuse the call for.
func SetSiteCheck(f func(pipeline, sensitivity, tenant string, scopes []string, anchored bool) Refusal) {
	if f == nil {
		siteCheck.Store(nil)
		return
	}
	siteCheck.Store(&f)
}

// siteRefusal is the installed check's answer for a call of pipeline
// described by s, made under owner o (a ForCaller call has one): the
// anchor is the owner's tenant for a call that acts for the caller (Own),
// the consumer for a call made for one (its tenant as the door read it),
// the blocks for one over blocks. A call for the caller names the owner's
// home scope too (Own adds it), so the check gets it among the scopes: a
// home scope known to belong to a tenant that does not record refuses the
// call here, as Begin would (#751). It reads s and copies its scopes only
// for such a call.
func siteRefusal(pipeline string, s Site, o Owner) Refusal {
	f := siteCheck.Load()
	if f == nil {
		return 0
	}
	tenant, anchored, scopes := "", anyNonEmpty(s.BlockIDs) && anyNonEmpty(s.Scopes), s.Scopes
	switch {
	case s.Consumer != nil:
		// The consumer anchors the call (Call.Anchored); its tenant as the
		// door read it decides here, and its tenant scope joins the scopes.
		tenant, anchored = s.Consumer.Tenant, true
		if s.Consumer.Scope != "" {
			scopes = append(slices.Clip(s.Scopes), s.Consumer.Scope)
		}
	case s.ForCaller:
		tenant, anchored = o.Tenant, o.Tenant != ""
		scopes = append(slices.Clip(s.Scopes), o.HomeScope)
	}
	return (*f)(pipeline, s.Sensitivity, tenant, scopes, anchored)
}

func anyNonEmpty(xs []string) bool {
	for _, s := range xs {
		if s != "" {
			return true
		}
	}
	return false
}

// WithRefusal returns ctx carrying why in place of a call context: CallFrom
// reads none (also where an outer context carried one), RefusalFrom reads
// why. 0: ctx unchanged.
func WithRefusal(ctx context.Context, why Refusal) context.Context {
	if why == 0 {
		return ctx
	}
	return context.WithValue(ctx, callKey{}, why)
}

// RefusalFrom is the refusal WithRefusal put into ctx, 0 for none.
func RefusalFrom(ctx context.Context) Refusal {
	why, _ := ctx.Value(callKey{}).(Refusal)
	return why
}

// Onto returns onto carrying the call context of ctx — its call, or the
// refusal in its place — and the call (nil for a refusal or none): for a
// wire attempt that runs on a context of its own (a lease's, handed through
// from a unit acquired before the call), so that the recorder reads the
// call, or counts the refusal under its reason, at the attempt. One lookup;
// without either, onto as it is.
func Onto(onto, ctx context.Context) (context.Context, *Call) {
	switch v := ctx.Value(callKey{}).(type) {
	case *Call:
		return context.WithValue(onto, callKey{}, v), v
	case Refusal:
		return context.WithValue(onto, callKey{}, v), nil
	}
	return onto, nil
}

// NewCall returns a call with a fresh id for pipeline.
func NewCall(pipeline string) *Call {
	c := &Call{ID: NewID(), began: time.Now()}
	c.Pipeline = pipeline // assigned, not keyed: no prompt is built here (promptguard's call-site census)
	return c
}

// NewID is a fresh uuid v7 as text ("" if the random source failed, which
// the recorder reads as a call without an id).
func NewID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return ""
	}
	return id.String()
}

// Attempt is one attempt of the chain walk (llm.ChatChainVia): the row the
// attempt went to and the options it decoded its answer with.
type Attempt struct {
	Backend       string
	Index         int
	ProviderClass string
	Model         string
	// PromptID, PromptVersion and PromptVariant are the identity of the
	// variant of the call's prompt this attempt's row picked and sent
	// (llm.PromptVariants); empty when the attempt sent the call's own
	// prompt, whose identity the Call carries.
	PromptID, PromptVersion, PromptVariant string
	// Decode holds the decode options of the attempt that are not on the
	// wire (llm.Options.DecideAfterThinking, whether a reasoning trace may
	// stand in for the answer, the thinking stage, the prompt variant): the
	// options an answer has to be decoded with again to read the same.
	Decode map[string]any

	tries atomic.Int32
}

// Try counts one physical attempt under a and reports whether it repeats
// an earlier one (httpx.DoRetryOnce's retry after a transport error).
func (a *Attempt) Try() (retry bool) { return a.tries.Add(1) > 1 }

// Try counts one physical attempt of a call made without an Attempt context.
func (c *Call) Try() (retry bool) { return c.tries.Add(1) > 1 }

type callKey struct{}
type attemptKey struct{}
type groupKey struct{}

// WithGroup returns ctx naming the group (Call.Group) of the calls made
// under it: a decide series sets one for its pairs, a verdict pair one for
// its two orders.
func WithGroup(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, groupKey{}, id)
}

// GroupFrom is the group WithGroup put into ctx, "" for none.
func GroupFrom(ctx context.Context) string {
	g, _ := ctx.Value(groupKey{}).(string)
	return g
}

// WithCall returns ctx carrying c (nil: ctx unchanged).
func WithCall(ctx context.Context, c *Call) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, callKey{}, c)
}

// CallFrom is the call WithCall put into ctx, nil for none (and for a
// refusal, WithRefusal).
func CallFrom(ctx context.Context) *Call {
	c, _ := ctx.Value(callKey{}).(*Call)
	return c
}

// WithAttempt returns ctx carrying a.
func WithAttempt(ctx context.Context, a *Attempt) context.Context {
	return context.WithValue(ctx, attemptKey{}, a)
}

// AttemptFrom is the attempt WithAttempt put into ctx, nil for none.
func AttemptFrom(ctx context.Context) *Attempt {
	a, _ := ctx.Value(attemptKey{}).(*Attempt)
	return a
}

// enabled reports whether recording is on at all (archive.record); ctxd
// installs it from the settings. nil: off.
var enabled atomic.Pointer[func() bool]

// SetEnabled installs the switch Enabled reads (nil: always off).
func SetEnabled(f func() bool) {
	if f == nil {
		enabled.Store(nil)
		return
	}
	enabled.Store(&f)
}

// Enabled reports whether a call site should build its Call: recording is
// on in this process. One atomic load and the installed check; false costs
// a call site nothing more.
func Enabled() bool {
	f := enabled.Load()
	return f != nil && (*f)()
}

// admits reports whether the archive's settings admit a call of a pipeline
// for a tenant at a sensitivity; ctxd installs it from the recorder's policy.
var admits atomic.Pointer[func(pipeline, tenant, sensitivity string) bool]

// SetAdmits installs the check Admits reads (nil: Admits reads Enabled).
func SetAdmits(f func(pipeline, tenant, sensitivity string) bool) {
	if f == nil {
		admits.Store(nil)
		return
	}
	admits.Store(&f)
}

// Admits reports whether a call of pipeline acting for tenant at
// sensitivity can be recorded at all under the settings now: recording
// on, the pipeline in archive.pipelines, the tenant in archive.tenants,
// the sensitivity at or below archive.max_sensitivity. A call site that
// reads something only for its call context (a database read, a parse
// of its prompt's parts) asks it first, so a call that can write no row
// pays none of it: the recorder would refuse the call anyway (its home
// scope is among its scopes). Without an installed check it is Enabled.
func Admits(pipeline, tenant, sensitivity string) bool {
	if f := admits.Load(); f != nil {
		return (*f)(pipeline, tenant, sensitivity)
	}
	return Enabled()
}

// The levels of archive.headers (issue #697): which headers a row keeps.
// The level that applied when the writer wrote a row is stored in it
// (header_level).
const (
	// HeadersAll keeps every request and response header with its value,
	// the ones that carry a credential included (the default).
	HeadersAll = "all"
	// HeadersNoCredentials keeps every header and leaves out the values of
	// those that carry a credential; the row names them.
	HeadersNoCredentials = "no-credentials"
	// HeadersNone keeps no header.
	HeadersNone = "none"
)

// ValidHeaderLevel reports whether s is one of the levels of
// archive.headers.
func ValidHeaderLevel(s string) bool {
	return s == HeadersAll || s == HeadersNoCredentials || s == HeadersNone
}

// ZoneName is the name of the time zone name as another host reads it, for
// the inputs of a builder that renders a clock: "Local" (time.LoadLocation's
// name for the zone of the process) becomes the zone's own name, from TZ or
// from the link /etc/localtime is; every other name stays, and "Local" where
// neither names a zone.
func ZoneName(name string) string {
	const local = "Local"
	if name != local {
		return name
	}
	if n := time.Local.String(); n != local { // TZ names it, or there is no /etc/localtime (UTC)
		return n
	}
	return linkedZone("/etc/localtime")
}

// linkedZone is the zone the link path points at, "Local" for none.
func linkedZone(path string) string {
	if target, err := os.Readlink(path); err == nil {
		if _, zone, ok := strings.Cut(target, "zoneinfo/"); ok {
			if _, err := time.LoadLocation(zone); err == nil {
				return zone
			}
		}
	}
	return "Local"
}

// MarshalInputs is the JSON of v for Call.Inputs; nil when v does not
// marshal (the row then carries no inputs).
func MarshalInputs(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
