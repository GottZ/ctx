//go:build integration

// Issue #452, dream links and the supersedes reconcile: a link is a verdict of
// the model on two texts, the source as the cycle picked it and the target as
// the candidate search (or the recurrence's phase 1) read it. The model
// answers for seconds to minutes; a text written meanwhile must not get a
// verdict on the text it replaced: no link lands on it, and a target is not
// retired as a snapshot for what it no longer says.
//
// Every test runs whole cycles (RunDreamCycle) and the production writes
// (UpdateBlock); only the chat wire is a stub. The window is forced by the
// stub, which blocks in the eval or the recurrence confirm until the test has
// written, and by a commit hold, not by sleeps.
//
// Run with:
//
//	go test -tags=integration ./internal/dream/ -run 'TestDreamLinks|TestDreamCooldown' -count=1 -v
package dream_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	lvScope = "linkversion-it"
	lvWait  = 30 * time.Second

	lvNewText  = "Now about the tidal power plant in the north bay."
	lvNewTitle = "Harbour crane schedule, tidal plant"
)

// lvRig is one database with three blocks of a scope and a dream router whose
// chat wire is the stub: source is the block the cycle picks, target and other
// are its eval candidates (parked, so the pick leaves them alone). target is
// the older version of source by category, title and age, so a supersedes
// verdict on the pair passes every structural gate.
type lvRig struct {
	pool                  *pgxpool.Pool
	dsn                   string
	router                *dream.Router
	set                   *blocktype.Set
	source, target, other string

	mu      sync.Mutex
	answers map[string]func() (string, error) // by a phrase of the system prompt
	hold    chan struct{}                     // nil: answer at once
	entered chan struct{}
	holdOn  string
}

func newLVRig(t *testing.T) *lvRig {
	t.Helper()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	backend := crBackend()
	seedKeywordEmbed(t, pool, backend)
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{backend})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	rig := &lvRig{
		pool: pool, dsn: dsn, set: reg.Snapshot(), answers: map[string]func() (string, error){},
		router: &dream.Router{Pool: p, Blocktypes: reg, Admit: llm.Admission{Admitter: d, Class: dispatch.ClassBackground}},
	}
	rig.target = rig.block(t, "decisions", "Harbour crane schedule", "The crane runs on Mondays.", true)
	rig.other = rig.block(t, "projects", "Deployment checklist notes", "The checklist of the harbour crane.", true)
	rig.source = rig.block(t, "decisions", "Harbour crane schedule v2", "The crane runs on Fridays.", false)
	swapChatJSON(t, func(ctx context.Context, _, _, _ string, _ *bool, systemPrompt, _ string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		content, err := rig.reply(ctx, systemPrompt)
		if err != nil {
			return nil, err
		}
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: content}, EvalCount: 20, PromptTokens: 200}, nil
	})
	return rig
}

// block stores a block the way a client does and makes it ready for a cycle:
// its vector, the one cached keyword, a quality of 1 (the weighted confidence
// is the model's), and a far cooldown when parked.
func (rig *lvRig) block(t *testing.T, category, title, content string, parked bool) string {
	t.Helper()
	ctx := context.Background()
	b, err := store.UpsertBlock(ctx, rig.pool, category, title, content, nil, nil, lvScope, true,
		store.SensitivityWrite{Value: backends.SensInternal, Manual: true}, "")
	if err != nil {
		t.Fatalf("store %q: %v", title, err)
	}
	rig.ready(t, b.ID)
	if parked {
		rig.exec(t, `UPDATE context_blocks SET dream_cooldown_until = now() + interval '30 days' WHERE id = $1`, b.ID)
	}
	return b.ID
}

// ready embeds the block (the pick takes embedded blocks only) and gives it
// the cached keyword, both of which a title or content write takes away.
func (rig *lvRig) ready(t *testing.T, id string) {
	t.Helper()
	v := crVec()
	if err := store.StoreEmbedding(context.Background(), rig.pool, id, "m-capretry-it", v.Slice()); err != nil {
		t.Fatalf("embed: %v", err)
	}
	rig.exec(t, `UPDATE context_blocks SET quality_score = 1, dream_keywords = ARRAY['`+crKeyword+`'] WHERE id = $1`, id)
}

func (rig *lvRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := rig.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// answer scripts the reply to every call whose system prompt carries marker.
func (rig *lvRig) answer(marker string, fn func() (string, error)) {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	rig.answers[marker] = fn
}

// evalSays is the eval's answer: one link per target, relationship and
// confidence as given.
func (rig *lvRig) evalSays(links ...dream.Link) {
	parts := make([]string, len(links))
	for i, l := range links {
		parts[i] = `{"target_id":"` + l.TargetID + `","type":"` + l.Relationship + `","confidence":0.95}`
	}
	rig.answer(crEvalMarker, func() (string, error) { return "[" + strings.Join(parts, ",") + "]", nil })
}

func (rig *lvRig) reply(ctx context.Context, systemPrompt string) (string, error) {
	rig.mu.Lock()
	fn := func() (string, error) { return crBenign, nil }
	for marker, f := range rig.answers {
		if strings.Contains(systemPrompt, marker) {
			fn = f
		}
	}
	hold, entered := rig.hold, rig.entered
	if hold != nil && strings.Contains(systemPrompt, rig.holdOn) {
		rig.hold, rig.entered = nil, nil
	} else {
		hold = nil
	}
	rig.mu.Unlock()
	if hold != nil {
		close(entered)
		select {
		case <-hold:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return fn()
}

// lvCycle is one dream cycle in the background.
type lvCycle struct {
	done    chan struct{}
	written int
	err     error
}

func (rig *lvRig) start() *lvCycle {
	c := &lvCycle{done: make(chan struct{})}
	go func() {
		defer close(c.done)
		ctx, cancel := context.WithTimeout(context.Background(), lvWait)
		defer cancel()
		c.written, c.err = dream.RunDreamCycle(ctx, rig.pool, rig.router, dream.DreamOptions(), lvBackoff,
			[]string{lvScope}, dream.NoThrottle)
	}()
	return c
}

// lvBackoff is the production default curve.
var lvBackoff = dream.BackoffConfig{Mode: "exp", Factor: 1.6, MinHours: 12, CapHours: 1080, InertOffset: 7}

func (c *lvCycle) wait(t *testing.T) *lvCycle {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(lvWait):
		t.Fatalf("the cycle did not finish within %s", lvWait)
	}
	return c
}

// startHeld starts a cycle and returns once the call whose system prompt
// carries marker is under way; the call answers after release.
func (rig *lvRig) startHeld(t *testing.T, marker string) (c *lvCycle, release func()) {
	t.Helper()
	hold, entered := make(chan struct{}), make(chan struct{})
	rig.mu.Lock()
	rig.hold, rig.entered, rig.holdOn = hold, entered, marker
	rig.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	c = rig.start()
	select {
	case <-entered:
	case <-c.done:
		t.Fatalf("the cycle ended before the call under test: written=%d err=%v", c.written, c.err)
	case <-time.After(lvWait):
		t.Fatalf("the call under test did not begin within %s", lvWait)
	}
	return c, release
}

// during runs one cycle and calls write while the call whose system prompt
// carries marker is under way.
func (rig *lvRig) during(t *testing.T, marker string, write func()) *lvCycle {
	t.Helper()
	c, release := rig.startHeld(t, marker)
	write()
	release()
	return c.wait(t)
}

func (rig *lvRig) update(t *testing.T, id string, data store.UpdateBlockData) {
	t.Helper()
	if b, _, err := store.UpdateBlock(context.Background(), rig.pool, id, data, []string{lvScope}); err != nil || b == nil {
		t.Fatalf("update %s: %v", id, err)
	}
}

// lvLink is a stored link; the zero value stands for none.
type lvLink struct {
	rel string
	raw float32
}

func (rig *lvRig) link(t *testing.T, target string) lvLink {
	t.Helper()
	var l lvLink
	err := rig.pool.QueryRow(context.Background(),
		`SELECT relationship, raw_confidence FROM context_dream_links WHERE source_block_id = $1 AND target_block_id = $2`,
		rig.source, target).Scan(&l.rel, &l.raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("read link: %v", err)
	}
	return l
}

func (rig *lvRig) wantKnowledge(t *testing.T, id string) {
	t.Helper()
	var lifecycle string
	var by *string
	if err := rig.pool.QueryRow(context.Background(),
		`SELECT lifecycle_state, superseded_by::text FROM context_blocks WHERE id = $1`, id).Scan(&lifecycle, &by); err != nil {
		t.Fatalf("read lifecycle: %v", err)
	}
	if lifecycle != "knowledge" || by != nil {
		t.Errorf("the rewritten target is %s (superseded_by set: %v), want knowledge: the verdict was on the text it replaced", lifecycle, by != nil)
	}
}

// lvBooking is what a cycle left on the source for the next pick.
type lvBooking struct {
	evalCount int
	inert     bool
	checked   bool
	cooldown  time.Duration // 0: due now
}

func (rig *lvRig) booking(t *testing.T) lvBooking {
	t.Helper()
	var b lvBooking
	var secs float64
	if err := rig.pool.QueryRow(context.Background(),
		`SELECT dream_eval_count, dream_last_inert, dream_checked_at IS NOT NULL,
		        COALESCE(GREATEST(EXTRACT(EPOCH FROM dream_cooldown_until - now()), 0), 0)::float8
		   FROM context_blocks WHERE id = $1`, rig.source).Scan(&b.evalCount, &b.inert, &b.checked, &secs); err != nil {
		t.Fatalf("read booking: %v", err)
	}
	b.cooldown = time.Duration(secs * float64(time.Second))
	return b
}

// earlierLink writes source→target topical the way an earlier cycle did.
func (rig *lvRig) earlierLink(t *testing.T) {
	t.Helper()
	n, err := dream.WriteLinks(context.Background(), rig.pool, rig.set, rig.source, lvScope, 1,
		[]dream.Link{{TargetID: rig.target, Relationship: "topical", Confidence: 0.75}})
	if err != nil || n != 1 {
		t.Fatalf("earlier link: written=%d err=%v", n, err)
	}
}

var lvEarlier = lvLink{"topical", 0.75}

func lvStr(s string) *string { return &s }

// TestDreamLinksToAReplacedTarget: the target's text is replaced while the
// eval runs. Its verdict (supersedes, which retires the target) does not land:
// the target stays knowledge and the link an earlier cycle wrote stays as it
// was — the cycle has no verdict on the text the target holds. The link to the
// block that kept its text lands, and the cycle is booked as usual. A write of
// the target's tags alone voids nothing.
func TestDreamLinksToAReplacedTarget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		data  store.UpdateBlockData
		lands bool
	}{
		{"content replaced", store.UpdateBlockData{Content: lvStr(lvNewText)}, false},
		{"title replaced", store.UpdateBlockData{Title: lvStr(lvNewTitle)}, false},
		{"tags written", store.UpdateBlockData{Tags: []string{"field-work"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLVRig(t)
			rig.earlierLink(t)
			rig.evalSays(dream.Link{TargetID: rig.target, Relationship: "supersedes"}, dream.Link{TargetID: rig.other, Relationship: "topical"})

			c := rig.during(t, crEvalMarker, func() { rig.update(t, rig.target, tc.data) })
			if c.err != nil {
				t.Fatalf("cycle: %v", c.err)
			}

			if got := rig.link(t, rig.other); got != (lvLink{"topical", 0.95}) {
				t.Errorf("link to the unchanged candidate = %+v, want the cycle's topical link", got)
			}
			if b := rig.booking(t); b.evalCount != 1 || b.cooldown < time.Hour {
				t.Errorf("the source is booked %+v, want one completed eval and its back-off", b)
			}
			if tc.lands {
				if got := rig.link(t, rig.target); got != (lvLink{"supersedes", 0.95}) || raceLifecycle(t, rig.pool, rig.target) != "snapshot" {
					t.Errorf("a write of tags voided the verdict: link %+v", got)
				}
				return
			}
			if got := rig.link(t, rig.target); got != lvEarlier {
				t.Errorf("link to the rewritten target = %+v, want the earlier %+v untouched", got, lvEarlier)
			}
			rig.wantKnowledge(t, rig.target)
		})
	}
}

// TestDreamLinksOfAReplacedSource: the source's text is replaced while the
// eval runs. No link of the cycle lands, the earlier one stays, and the target
// is not retired.
func TestDreamLinksOfAReplacedSource(t *testing.T) {
	for _, tc := range []struct {
		name string
		data store.UpdateBlockData
	}{
		{"content replaced", store.UpdateBlockData{Content: lvStr(lvNewText)}},
		{"title replaced", store.UpdateBlockData{Title: lvStr(lvNewTitle)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLVRig(t)
			rig.earlierLink(t)
			rig.evalSays(dream.Link{TargetID: rig.target, Relationship: "supersedes"}, dream.Link{TargetID: rig.other, Relationship: "topical"})

			c := rig.during(t, crEvalMarker, func() { rig.update(t, rig.source, tc.data) })
			if c.err != nil || c.written != 0 {
				t.Errorf("cycle: written=%d err=%v, want 0 links and no error", c.written, c.err)
			}
			if got := rig.link(t, rig.target); got != lvEarlier {
				t.Errorf("link to the target = %+v, want the earlier %+v untouched", got, lvEarlier)
			}
			if got := rig.link(t, rig.other); got != (lvLink{}) {
				t.Errorf("a link of the replaced source text landed: %+v", got)
			}
			rig.wantKnowledge(t, rig.target)
		})
	}
}

// TestDreamLinksOnlyToAReplacedTarget: every link the eval found points to a
// target whose text was replaced. Nothing is written. The cycle is a completed
// one (a retry in five minutes would repeat for as long as the target is
// rewritten) and no "nothing relates": the back-off has no inert offset.
func TestDreamLinksOnlyToAReplacedTarget(t *testing.T) {
	rig := newLVRig(t)
	rig.evalSays(dream.Link{TargetID: rig.target, Relationship: "supersedes"})
	c := rig.during(t, crEvalMarker, func() { rig.update(t, rig.target, store.UpdateBlockData{Content: lvStr(lvNewText)}) })
	if c.err != nil || c.written != 0 {
		t.Errorf("cycle: written=%d err=%v, want 0 links and no error", c.written, c.err)
	}
	if got := rig.link(t, rig.target); got != (lvLink{}) {
		t.Errorf("a link to the rewritten target landed: %+v", got)
	}
	rig.wantKnowledge(t, rig.target)
	if b := rig.booking(t); b.evalCount != 1 || b.inert || b.cooldown < 12*time.Hour || b.cooldown > 24*time.Hour {
		t.Errorf("the source is booked %+v, want one completed eval and the back-off of a cycle that found links (19.2h)", b)
	}
}

// TestDreamLinksNoVerdictOnAReplacedTarget: "no link" is a verdict on the text
// the eval showed as well. The target was rewritten while the eval ran, so the
// link of an earlier cycle to it stays; to a target that kept its text it is
// swept, as before.
func TestDreamLinksNoVerdictOnAReplacedTarget(t *testing.T) {
	for _, tc := range []struct {
		name string
		data store.UpdateBlockData
		want lvLink
	}{
		{"content replaced", store.UpdateBlockData{Content: lvStr(lvNewText)}, lvEarlier},
		{"title replaced", store.UpdateBlockData{Title: lvStr(lvNewTitle)}, lvEarlier},
		{"tags written", store.UpdateBlockData{Tags: []string{"field-work"}}, lvLink{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLVRig(t)
			rig.earlierLink(t)
			rig.evalSays(dream.Link{TargetID: rig.other, Relationship: "topical"})
			c := rig.during(t, crEvalMarker, func() { rig.update(t, rig.target, tc.data) })
			if c.err != nil || c.written != 1 {
				t.Fatalf("cycle: written=%d err=%v, want the link to the other candidate", c.written, c.err)
			}
			if got := rig.link(t, rig.target); got != tc.want {
				t.Errorf("earlier link to the target = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestDreamLinksWaitForATargetWrite: the write of the target's new text holds
// the row, not yet committed, when the batch reads the target: the batch still
// reads the old text and writes its link, and its reconcile then waits for the
// row. Once the write commits, the row the reconcile locked holds the new
// text: it must not become a snapshot, and the link must not stay.
func TestDreamLinksWaitForATargetWrite(t *testing.T) {
	rig := newLVRig(t)
	rig.earlierLink(t)
	rig.evalSays(dream.Link{TargetID: rig.target, Relationship: "supersedes"})
	held, hold := testdb.HoldCommitPool(t, rig.dsn, func(sql string) bool { return strings.Contains(sql, "UPDATE context_blocks SET") })
	c, release := rig.startHeld(t, crEvalMarker)
	writer := make(chan error, 1)
	go func() {
		_, _, err := store.UpdateBlock(context.Background(), held, rig.target, store.UpdateBlockData{Content: lvStr(lvNewText)}, []string{lvScope})
		writer <- err
	}()
	pid := hold.Wait(t)
	release()
	testdb.WaitBlockedBy(t, rig.pool, pid, c.done, "the dream batch", "")
	hold.Release()
	if err := <-writer; err != nil {
		t.Fatalf("target write: %v", err)
	}
	if c.wait(t); c.err != nil || c.written != 0 {
		t.Errorf("cycle: written=%d err=%v, want 0 links and no error", c.written, c.err)
	}
	if got := rig.link(t, rig.target); got != lvEarlier {
		t.Errorf("link to the rewritten target = %+v, want the earlier %+v untouched", got, lvEarlier)
	}
	rig.wantKnowledge(t, rig.target)
	if b := rig.booking(t); b.evalCount != 0 || b.cooldown > dream.CooldownTransientMinutes*time.Minute {
		t.Errorf("the source is booked %+v, want the transient cooldown and no completed eval", b)
	}
}

// TestDreamLinksRecurrentToAReplacedTarget: the recurrence confirm is a
// verdict on both texts too; the target's is replaced while it answers.
func TestDreamLinksRecurrentToAReplacedTarget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		data  store.UpdateBlockData
		lands bool
	}{
		{"content replaced", store.UpdateBlockData{Content: lvStr(lvNewText)}, false},
		{"title replaced", store.UpdateBlockData{Title: lvStr(lvNewTitle)}, false},
		{"unchanged", store.UpdateBlockData{Tags: []string{"field-work"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLVRig(t)
			// Phase 1 pairs blocks that share a temporal dimension: the
			// target's rows as its store writes them, the source's come from
			// the cycle's own temporal review.
			var content string
			var createdAt time.Time
			if err := rig.pool.QueryRow(context.Background(),
				`SELECT content, created_at FROM context_blocks WHERE id = $1`, rig.target).Scan(&content, &createdAt); err != nil {
				t.Fatalf("read target: %v", err)
			}
			if applied, err := store.RefreshTemporal(context.Background(), rig.pool, rig.target, content, createdAt); err != nil || !applied {
				t.Fatalf("target's temporal rows: applied=%v err=%v", applied, err)
			}
			rig.answer(crEvalMarker, func() (string, error) { return "[]", nil })
			rig.answer(ruRecurMarker, func() (string, error) { return recurResp().Message.Content, nil })

			c := rig.during(t, ruRecurMarker, func() { rig.update(t, rig.target, tc.data) })
			if c.err != nil {
				t.Fatalf("cycle: %v", c.err)
			}
			want := lvLink{}
			if tc.lands {
				want = lvLink{"recurrent", 0.95}
			}
			if got := rig.link(t, rig.target); got != want {
				t.Errorf("recurrent link = %+v, want %+v", got, want)
			}
		})
	}
}
