package backends

// The backend side of the hop contract (design/04 §4.3, §4.4; F-W4): the
// hop target of a row — derived from the row alone, never from request data —
// and the pool as the fedhop.Observer of the boot.

import (
	"log/slog"
	"time"

	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/fedhop"
)

// HopTarget is the hop descriptor of a wire call to b. The tier hangs on the
// provider class, like the ZDR force (precedent client.go): openrouter is
// TierNone, the one third party that cannot forward to a ctx instance, so it
// gets no hop header at all; every other class — generic, llamacpp, ctx
// until its federation tier lands, an unknown or empty one, any protocol
// including anthropic — is TierLoop and carries one opaque Ctx-Hop token.
// provider_class is an unverified declaration (Finding 6): a ctx instance
// registered as generic or llamacpp must still see the loop marker. The tier
// is always set explicitly — fedhop's zero Tier is TierLoop, not TierNone.
//
// kind selects the embed-space pin of a federation embed target; no tier
// derived here uses it yet.
//
// The target carries the row's loop fingerprint (origin and provider class)
// as its Config: what fedhop.Observe learns from the answer applies to the
// row only while it still has that configuration (MarkSelfLoop, NoteServed).
func (b *Backend) HopTarget(kind fedhop.WireKind) fedhop.Target {
	t := fedhop.Target{BackendID: b.ID, Config: loopFingerprint(b)}
	if b.ProviderClass == ProviderOpenRouter {
		t.Tier = fedhop.TierNone
	} else {
		t.Tier = fedhop.TierLoop
	}
	return t
}

// HintAnswersAsCtxInstance is the BackendStatus hint of a row that answered
// with Ctx-Instance (design/04 §4.4): the backend is a ctx instance, but the
// row does not say so, so its calls carry the loop marker only and none of
// the federation context. A machine code — the admin UI words it. Never on
// a provider_class ctx row: that row already says so (F-W5).
const HintAnswersAsCtxInstance = "answers_as_ctx_instance"

// HintSelfLoop is the BackendStatus hint of a row that proved to lead back
// to this instance (MarkSelfLoop): it is out of every chain for
// SelfLoopRemaining more seconds. A machine code — the admin UI words it.
const HintSelfLoop = "self_loop"

// NotePeerInstance is the fedhop.Observer half that learns from answers: a
// row whose backend answered with a valid Ctx-Instance carries the
// HintAnswersAsCtxInstance status hint from then on (until the process
// restarts — the learned state with its reset rules is F-W11's). The first
// such answer of a row logs one WARN; later answers stay silent, so a load
// balancer over several instances cannot turn the hint into a log line per
// request. The instance id appears in that log line only, never in the
// status. A backend id that names no row (empty) is ignored.
func (p *Pool) NotePeerInstance(backendID, instance string) {
	if backendID == "" {
		return
	}
	p.healthM.Lock()
	h, ok := p.health[backendID]
	if !ok {
		h = &healthState{}
		p.health[backendID] = h
	}
	first := h.peerInstance == ""
	h.peerInstance = instance
	p.healthM.Unlock()
	if first {
		slog.Warn("backends: row answers as a ctx instance, but its provider_class does not say so — its calls carry no federation context",
			"backend", backendID, "instance", instance)
	}
}

// MarkSelfLoop is the fedhop.Observer half that reports a row leading back
// to this instance: a 508 that echoed one of this instance's own hop tokens,
// or an answer naming this instance's own id in Ctx-Instance (fedhop.Observe).
// The row leaves every chain (Pool.Chain, TrustCeilings) for
// failover.LoopHold under its fingerprint — origin and provider class — and
// shows HintSelfLoop in the status; the take-back rules are
// failover.Loops'. config is the fingerprint the proving call was made
// under (fedhop.Target.Config, HopTarget): a proof of a call made before the
// row's origin or provider class changed is ignored — it says nothing about
// the row as it is now. Only the server that answers on the row can produce
// either proof for it (a proof is read from an answer, for the row it came
// on), so no foreign server can take another row out. The first mark of a
// row logs one WARN; a backend id that names no row is ignored.
//
// The look at the row and the mark are one step against the drop of the
// reload that changes it (loopM, retainLoops): a mark either lands before
// that drop and goes with it, or sees the new configuration and is ignored.
func (p *Pool) MarkSelfLoop(backendID, config string) {
	p.loopM.Lock()
	defer p.loopM.Unlock()
	b, ok := p.rowByID(backendID)
	if !ok || loopFingerprint(&b) != config {
		return
	}
	now := time.Now()
	_, already := p.loops.Holds(backendID, config, now)
	p.loops.Mark(backendID, config, now)
	if !already {
		slog.Warn("backends: row leads back to this instance — out of every chain until its URL or provider class changes, it serves a call without naming this instance, or the hold runs out",
			"backend", b.Name, "hold", failover.LoopHold)
	}
}

// NoteServed is the fedhop.Observer half that reads a 2xx answer of a row
// that did not name this instance: the row leads somewhere that serves, a
// self-loop mark taken under config — the fingerprint the serving call was
// made under — is taken back (failover.Loops.Clear; free without a mark). The
// late success of a call made before the row changed leaves a mark of its
// new configuration alone. A backend id that names no row is ignored.
func (p *Pool) NoteServed(backendID, config string) {
	if backendID == "" {
		return
	}
	p.loops.Clear(backendID, config)
}

// retainLoops drops the self-loop marks of the rows a reload changed: a row
// whose origin or provider class moved, or that is gone (failover.Loops.
// Retain). Reload runs it after it published rows, under loopM, so no mark
// of the configuration it replaced is written after it (MarkSelfLoop).
func (p *Pool) retainLoops(rows []Backend) {
	p.loopM.Lock()
	defer p.loopM.Unlock()
	var fps map[string]string
	p.loops.Retain(func(row string) (string, bool) {
		if fps == nil {
			fps = make(map[string]string, len(rows))
			for i := range rows {
				fps[rows[i].ID] = loopFingerprint(&rows[i])
			}
		}
		fp, ok := fps[row]
		return fp, ok
	})
}

// rowByID is the row of the current snapshot with id.
func (p *Pool) rowByID(id string) (Backend, bool) {
	if id == "" {
		return Backend{}, false
	}
	for _, b := range p.snap.Load().backends {
		if b.ID == id {
			return b, true
		}
	}
	return Backend{}, false
}

// loopFingerprint is what a self-loop mark of b is taken under: its origin
// and its provider class — a reload that changes either takes the mark back.
func loopFingerprint(b *Backend) string {
	origin, err := dispatch.NormalizeOrigin(b.Host)
	if err != nil {
		origin = b.Host
	}
	return origin + "|" + b.ProviderClass
}

// selfLooped reports whether b is out of the chains at now as a self-loop,
// and for how much longer. Free for an unmarked row (one atomic load).
func (p *Pool) selfLooped(b *Backend, now time.Time) (time.Duration, bool) {
	if !p.loops.Marked(b.ID) {
		return 0, false
	}
	return p.loops.Holds(b.ID, loopFingerprint(b), now)
}
