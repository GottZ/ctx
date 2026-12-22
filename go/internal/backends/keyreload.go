package backends

import (
	"context"
	"log/slog"
	"time"
)

// A row whose api_key_ref did not resolve at the last reload stands in the
// snapshot without its key, and its calls go out without credentials. This
// file is the way back (issue #785): the backend's refusal of such a call
// (ClassKeyUnresolved) starts one reload of the pool.

// KeyUnresolved reports whether the row stands in its snapshot without the
// key its api_key_ref names: the lookup of the reload that read it failed.
func (b *Backend) KeyUnresolved() bool { return b.APIKeyRef != "" && b.APIKey == "" }

// Classify is the class of a failed attempt on b, the row as the attempt
// used it: Classify over its provider class, and ClassKeyUnresolved where
// that is ClassAuth and the attempt went out without the row's key. Every
// chain walker classifies through it: Classify alone does not know the row.
func (b *Backend) Classify(err error) ErrClass {
	class := Classify(err, b.ProviderClass)
	if class == ClassAuth && b.KeyUnresolved() {
		return ClassKeyUnresolved
	}
	return class
}

// HintKeyUnresolved is the BackendStatus hint of a row that stands in the
// snapshot without the key its api_key_ref names (KeyUnresolved). A machine
// code, as the other hints.
const HintKeyUnresolved = "key_unresolved"

// ReloadForKey starts a reload of the pool in the background for the row
// backendID, whose attempt was refused for want of its key
// (ClassKeyUnresolved). ReportFailure calls it with the failure; a walker
// that reports no failure to the pool (the web chat) calls it itself. The
// attempt's request does not wait for the reload: it goes on to the next row
// or fails as before, and the calls after the reload carry the key.
//
// It starts nothing when
//
//   - the snapshot has the key by now, or the row is gone or names no ref any
//     more (the attempt went out before a reload that changed it);
//   - a reload started here still runs: it reads every row's key, so a burst
//     of refusals, on one row or on many, starts one;
//   - a reload started here left the row without its key and the window after
//     it has not passed (keyTries, keyRetryAt).
//
// A row with its key starts none, whatever its backend answers: a key the
// backend refuses is as wrong after a reload.
func (p *Pool) ReloadForKey(backendID string) {
	p.healthM.Lock()
	defer p.healthM.Unlock()
	if b, ok := p.rowByID(backendID); ok && b.KeyUnresolved() {
		p.startKeyReload(&b)
	}
}

// startKeyReload is ReloadForKey for the row b of the current snapshot, which
// stands without its key. healthM is held.
func (p *Pool) startKeyReload(b *Backend) {
	if p.secrets == nil {
		return // no resolver: no reload brings a key
	}
	h := p.healthOf(b.ID)
	if p.keyReloading || time.Now().Before(h.keyRetryAt) {
		return
	}
	p.keyReloading = true
	h.keyReloads++
	// Bounded: a read that blocks must give the reload slot back, every other
	// reload waits behind it. The first window, 30 s, as for the reload after
	// a moved vector space (events.ReloadAfterSpaceMoved).
	bound := sitOutFor(1)
	slog.Warn("backends: a row was refused for want of its key — its api_key_ref did not resolve at the last reload, the pool reloads",
		"backend", b.Name, "api_key_ref", b.APIKeyRef, "reloads", h.keyReloads, "timeout", bound)
	go p.runKeyReload(b.ID, b.Name, bound)
}

// runKeyReload is the reload startKeyReload starts, and its books: every row
// it left without its key — also one that was not asked, the reload looked
// for its key too — gets the window until a refusal may start the next one.
// The window is a failed row's sit-out window (sitOutFor: 30 s, doubled per
// reload in vain, at most 10 minutes), counted from the end of this reload;
// refusals within it do not move it. The row's cooldown ends with it, so the
// row is asked again when an answer can start the next reload, also beside
// rows that serve.
func (p *Pool) runKeyReload(id, name string, bound time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	looked, err := p.reload(ctx)
	cancel()

	p.healthM.Lock()
	defer p.healthM.Unlock()
	p.keyReloading = false
	now := time.Now()
	cur := p.snap.Load()
	if looked == nil {
		looked = cur // it failed: the rows as they stand
	}
	// Another reload may have published after this one: a row it brought the
	// key of is no reload in vain, and neither is one that this reload found
	// with its key and the other lost.
	unresolved := make(map[string]bool)
	for i := range cur.backends {
		if cur.backends[i].KeyUnresolved() {
			unresolved[cur.backends[i].ID] = true
		}
	}
	missing, retryIn := false, time.Duration(0)
	for i := range looked.backends {
		b := &looked.backends[i]
		if !b.KeyUnresolved() || !unresolved[b.ID] {
			continue
		}
		h := p.healthOf(b.ID)
		h.keyTries++
		window := sitOutFor(h.keyTries)
		h.keyRetryAt = now.Add(window)
		if h.keyCooled {
			h.cooldownUntil = h.keyRetryAt
		}
		if b.ID == id {
			missing, retryIn = true, window
		}
	}
	switch {
	case !missing:
		slog.Info("backends: the pool reload for a missing key ended, the row no longer lacks it", "backend", name)
	case err != nil:
		slog.Warn("backends: the pool reload for a missing key failed — the previous snapshot stays, a refusal after the window starts the next one",
			"backend", name, "window", retryIn, "error", err)
	default:
		slog.Warn("backends: the pool reload for a missing key did not bring it — a refusal after the window starts the next one",
			"backend", name, "window", retryIn)
	}
}

// keyCooldown is when the cooldown of a row refused for want of its key ends,
// for a refusal at now: when the next reload for the key may start, and while
// one runs — the refusal just started it, or it runs for another row — after
// that reload's bound; its end sets the window (runKeyReload).
func keyCooldown(h *healthState, now time.Time) time.Time {
	if h.keyRetryAt.After(now) {
		return h.keyRetryAt
	}
	return now.Add(sitOutFor(1))
}

// publish is Reload's swap of the snapshot together with its key step, one
// step for whoever reads the health after the snapshot (Chain, Status): a row
// that has its key now (or names none) starts over — no attempts in vain on
// its books, and a cooldown it got for the missing key (keyCooled) ends with
// its streak: they were about the key, not about the row.
func (p *Pool) publish(s *snapshot) {
	p.healthM.Lock()
	defer p.healthM.Unlock()
	p.snap.Store(s)
	rows := s.backends
	for i := range rows {
		h, ok := p.health[rows[i].ID]
		if !ok || rows[i].KeyUnresolved() {
			continue
		}
		h.keyTries, h.keyRetryAt = 0, time.Time{}
		if h.keyCooled {
			h.keyCooled = false
			h.consecutiveFails = 0
			h.cooldownUntil = time.Time{}
		}
	}
}

// healthOf is the health state of a row, made on first use. healthM is held.
func (p *Pool) healthOf(id string) *healthState {
	h, ok := p.health[id]
	if !ok {
		h = &healthState{}
		p.health[id] = h
	}
	return h
}
