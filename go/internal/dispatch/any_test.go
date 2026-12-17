package dispatch

// AcquireAny / TryAcquireAny (balance.md §2.3): the door that chooses among
// the targets of equal-priority rows. Choice and admission share one mutex
// section, so concurrent callers never see the same free slot.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

const (
	anyOriginB = "http://gpu-b:8089"
	anyOriginC = "http://gpu-c:8089"
)

func slotsPolicy(slots map[string]int) Policy {
	p := Policy{Targets: map[string]TargetPolicy{}}
	for o, s := range slots {
		p.Targets[o] = TargetPolicy{Slots: s}
	}
	return p
}

func bgCands(origins ...string) []Candidate {
	out := make([]Candidate, len(origins))
	for i, o := range origins {
		out[i] = Candidate{Request: Request{Target: Target{Origin: o}, Class: ClassBackground, Role: "embed"}}
	}
	return out
}

func originOf(cands []Candidate, idx int) string { return cands[idx].Request.Target.Origin }

// A busy first target does not hold the request: the free one admits it at once.
func TestAcquireAnyTakesTheFreeTarget(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1}))
	holder, _, err := d.Acquire(context.Background(), Request{Target: Target{Origin: testOrigin}, Class: ClassBackground, Role: "embed"})
	if err != nil {
		t.Fatalf("holder: %v", err)
	}
	defer holder.Release()

	cands := bgCands(testOrigin, anyOriginB)
	done := make(chan struct{})
	var idx int
	var l *Lease
	go func() {
		idx, l, _, err = d.AcquireAny(context.Background(), cands)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("AcquireAny waited on the busy target while the other one was free")
	}
	if err != nil || l == nil {
		t.Fatalf("AcquireAny = (%v, %v)", l, err)
	}
	defer l.Release()
	if got := originOf(cands, idx); got != anyOriginB {
		t.Fatalf("admitted on %s, want the free %s", got, anyOriginB)
	}
}

// The relative load decides between free targets: 2 of 4 held weighs more
// than 0 of 2.
func TestAcquireAnyLeastRelativeLoad(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 4, anyOriginB: 2}))
	for i := 0; i < 2; i++ {
		l, _, err := d.Acquire(context.Background(), Request{Target: Target{Origin: testOrigin}, Class: ClassBackground, Role: "embed"})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Release()
	}
	cands := bgCands(testOrigin, anyOriginB)
	idx, l, _, err := d.AcquireAny(context.Background(), cands)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if got := originOf(cands, idx); got != anyOriginB {
		t.Fatalf("admitted on %s (3/4), want %s (1/2)", got, anyOriginB)
	}
}

// No herd: many callers at once fill every slot of every target and none
// waits while a slot is free.
func TestAcquireAnyConcurrentCallersFillEverySlot(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 3, anyOriginB: 2, anyOriginC: 1}))
	cands := bgCands(testOrigin, anyOriginB, anyOriginC)
	const n = 6
	var wg sync.WaitGroup
	leases := make(chan *Lease, n)
	counts := make([]int, len(cands))
	var mu sync.Mutex
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			idx, l, _, err := d.AcquireAny(context.Background(), cands)
			if err != nil {
				t.Errorf("AcquireAny: %v", err)
				return
			}
			mu.Lock()
			counts[idx]++
			mu.Unlock()
			leases <- l
		}()
	}
	close(start)
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("a caller waited although six slots were free for six callers")
	}
	close(leases)
	for l := range leases {
		l.Release()
	}
	if counts[0] != 3 || counts[1] != 2 || counts[2] != 1 {
		t.Fatalf("admissions per target = %v, want [3 2 1]", counts)
	}
}

// A lower stage is asked first; a higher stage takes the request only when
// no member of a lower stage is free.
func TestAcquireAnyStageOrder(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 4}))
	cands := bgCands(testOrigin, anyOriginB)
	cands[1].Stage = 1
	idx, l, _, err := d.AcquireAny(context.Background(), cands)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if originOf(cands, idx) != testOrigin {
		t.Fatalf("stage 0 free but admitted on %s", originOf(cands, idx))
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	idx2, l2, _, err := d.AcquireAny(ctx2, cands)
	if err != nil {
		t.Fatalf("stage 0 full, stage 1 free: %v", err)
	}
	defer l2.Release()
	if originOf(cands, idx2) != anyOriginB {
		t.Fatalf("stage 0 full, stage 1 free, but admitted on %s", originOf(cands, idx2))
	}
}

// Every target full: the waiter goes where the fewest wait per slot, and the
// release there admits it.
func TestAcquireAnyWaitsWhereTheQueueIsShortest(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1}))
	reqA := Request{Target: Target{Origin: testOrigin}, Class: ClassBackground, Role: "embed"}
	reqB := Request{Target: Target{Origin: anyOriginB}, Class: ClassBackground, Role: "embed"}
	hA, _, _ := d.Acquire(context.Background(), reqA)
	hB, _, _ := d.Acquire(context.Background(), reqB)
	defer hA.Release()
	// Two waiters queue on A.
	waitCtx, cancelWaiters := context.WithCancel(context.Background())
	defer cancelWaiters()
	for i := 0; i < 2; i++ {
		go func() {
			if l, _, err := d.Acquire(waitCtx, reqA); err == nil {
				l.Release()
			}
		}()
	}
	waitFor(t, "two waiters on A", func() bool { return backgroundWaiting(d, testOrigin) == 2 })

	cands := bgCands(testOrigin, anyOriginB)
	type res struct {
		idx int
		l   *Lease
		err error
	}
	got := make(chan res, 1)
	go func() {
		idx, l, _, err := d.AcquireAny(context.Background(), cands)
		got <- res{idx, l, err}
	}()
	waitFor(t, "the new waiter queued on B", func() bool { return backgroundWaiting(d, anyOriginB) == 1 })
	hB.Release()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if originOf(cands, r.idx) != anyOriginB {
			t.Fatalf("admitted on %s, want %s", originOf(cands, r.idx), anyOriginB)
		}
		r.l.Release()
	case <-time.After(3 * time.Second):
		t.Fatal("the release on B did not admit the waiter")
	}
}

// Both full with equal queues: the target whose leases end sooner is the
// shorter wait.
func TestAcquireAnyWaitWeighsLeaseDuration(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1}))
	d.SeedLeaseSamplesForTest(testOrigin, ClassBackground, 8, 2*time.Second)
	d.SeedLeaseSamplesForTest(anyOriginB, ClassBackground, 8, 20*time.Millisecond)
	hA, _, _ := d.Acquire(context.Background(), Request{Target: Target{Origin: testOrigin}, Class: ClassBackground, Role: "embed"})
	hB, _, _ := d.Acquire(context.Background(), Request{Target: Target{Origin: anyOriginB}, Class: ClassBackground, Role: "embed"})
	defer hA.Release()
	cands := bgCands(testOrigin, anyOriginB)
	got := make(chan int, 1)
	go func() {
		idx, l, _, err := d.AcquireAny(context.Background(), cands)
		if err == nil {
			l.Release()
		}
		got <- idx
	}()
	waitFor(t, "the waiter queued", func() bool {
		return backgroundWaiting(d, testOrigin)+backgroundWaiting(d, anyOriginB) == 1
	})
	if backgroundWaiting(d, anyOriginB) != 1 {
		t.Fatalf("waiter queued on the slow target")
	}
	hB.Release()
	if idx := <-got; originOf(cands, idx) != anyOriginB {
		t.Fatalf("admitted on %s", originOf(cands, idx))
	}
}

// Without slots (pass-through) the count of running leases decides.
func TestAcquireAnyPassThroughSpreadsByRunningLeases(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), Policy{})
	cands := bgCands(testOrigin, anyOriginB)
	counts := map[string]int{}
	var held []*Lease
	for i := 0; i < 4; i++ {
		idx, l, _, err := d.AcquireAny(context.Background(), cands)
		if err != nil {
			t.Fatal(err)
		}
		counts[originOf(cands, idx)]++
		held = append(held, l)
	}
	for _, l := range held {
		l.Release()
	}
	if counts[testOrigin] != 2 || counts[anyOriginB] != 2 {
		t.Fatalf("pass-through admissions = %v, want 2 and 2", counts)
	}
}

// Ties rotate: two idle targets, one request at a time, both are used.
func TestAcquireAnyTiesRotate(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 2, anyOriginB: 2}))
	cands := bgCands(testOrigin, anyOriginB)
	seen := map[string]int{}
	for i := 0; i < 8; i++ {
		idx, l, _, err := d.AcquireAny(context.Background(), cands)
		if err != nil {
			t.Fatal(err)
		}
		seen[originOf(cands, idx)]++
		l.Release()
	}
	if seen[testOrigin] == 0 || seen[anyOriginB] == 0 {
		t.Fatalf("sequential idle acquires all went to one target: %v", seen)
	}
}

// Two rows on one target count as one target: the other target is not
// outvoted by the duplicate.
func TestAcquireAnySameTargetCountsOnce(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 2, anyOriginB: 2}))
	cands := bgCands(testOrigin, testOrigin, anyOriginB)
	seen := map[string]int{}
	for i := 0; i < 40; i++ {
		idx, l, _, err := d.AcquireAny(context.Background(), cands)
		if err != nil {
			t.Fatal(err)
		}
		if idx == 1 {
			t.Fatalf("the second row of a target was chosen; the first row of the target stands for it")
		}
		seen[originOf(cands, idx)]++
		l.Release()
	}
	if seen[testOrigin] != 20 || seen[anyOriginB] != 20 {
		t.Fatalf("idle ties over two targets (three rows) = %v, want 20/20", seen)
	}
}

// The non-blocking door chooses the free target and otherwise answers
// ErrWouldBlock at once without a waiter.
func TestTryAcquireAny(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1}))
	hA, _, _ := d.Acquire(context.Background(), Request{Target: Target{Origin: testOrigin}, Class: ClassBackground, Role: "embed"})
	defer hA.Release()
	cands := bgCands(testOrigin, anyOriginB)
	idx, l, _, err := d.TryAcquireAny(context.Background(), cands)
	if err != nil || originOf(cands, idx) != anyOriginB {
		t.Fatalf("TryAcquireAny = (%d, %v), want the free %s", idx, err, anyOriginB)
	}
	_, _, _, err = d.TryAcquireAny(context.Background(), cands)
	if !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("both full: %v, want ErrWouldBlock", err)
	}
	if backgroundWaiting(d, testOrigin)+backgroundWaiting(d, anyOriginB) != 0 {
		t.Fatal("the non-blocking door left a waiter")
	}
	l.Release()
}

// Candidates must be one request.
func TestAcquireAnyRefusesMixedRequests(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), Policy{})
	cands := bgCands(testOrigin, anyOriginB)
	cands[1].Request.Role = "chat"
	if _, _, _, err := d.AcquireAny(context.Background(), cands); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("mixed roles: %v, want ErrNoCandidate", err)
	}
	if _, _, _, err := d.TryAcquireAny(context.Background(), nil); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("no candidate: %v, want ErrNoCandidate", err)
	}
}

// Interactive demand still holds every background candidate (the herald
// term), and the wait ends when the demand does.
func TestAcquireAnyBackgroundYieldsToInteractive(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 2, anyOriginB: 2}))
	done := d.InteractiveArrived()
	cands := bgCands(testOrigin, anyOriginB)
	got := make(chan error, 1)
	go func() {
		_, l, _, err := d.AcquireAny(context.Background(), cands)
		if err == nil {
			l.Release()
		}
		got <- err
	}()
	waitFor(t, "background waits behind the demand", func() bool {
		return backgroundWaiting(d, testOrigin)+backgroundWaiting(d, anyOriginB) == 1
	})
	done()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the end of the demand did not admit the background waiter")
	}
}

func backgroundWaiting(d *Dispatcher, origin string) int {
	for _, ts := range d.Snapshot().Targets {
		if ts.Origin == canonicalOrigin(origin) {
			return ts.Background.Waiting
		}
	}
	return 0
}

// The package helpers fall back to the first candidate for an admitter
// without the door.
func TestAcquireAmongFallsBackToTheFirstCandidate(t *testing.T) {
	d, _ := newTestDispatcher(t, DefaultSettings(), Policy{})
	plain := struct{ Admitter }{d}
	cands := bgCands(anyOriginB, testOrigin)
	idx, l, _, err := AcquireAmong(context.Background(), plain, cands)
	if err != nil || idx != 0 {
		t.Fatalf("AcquireAmong without the door = (%d, %v), want the first candidate", idx, err)
	}
	l.Release()
}

// Waiting on several targets: a waiter queued on one full target is admitted
// on another one as soon as that frees first — it does not hang on its own
// queue while an equivalent slot idles.
func TestAcquireAnyWaiterTakesTheTargetThatFreesFirst(t *testing.T) {
	for _, class := range []Class{ClassBackground, ClassInteractive} {
		t.Run(class.String(), func(t *testing.T) {
			d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1}))
			ctx := context.Background()
			if class == ClassInteractive {
				ctx = ictx(principal("any"))
			}
			reqOf := func(o string) Request { return Request{Target: Target{Origin: o}, Class: class, Role: "chat"} }
			hA, _, err := d.Acquire(ctx, reqOf(testOrigin))
			if err != nil {
				t.Fatal(err)
			}
			hB, _, err := d.Acquire(ctx, reqOf(anyOriginB))
			if err != nil {
				t.Fatal(err)
			}
			cands := []Candidate{{Request: reqOf(testOrigin)}, {Request: reqOf(anyOriginB)}}
			type res struct {
				idx int
				l   *Lease
				err error
			}
			got := make(chan res, 1)
			go func() {
				idx, l, _, err := d.AcquireAny(ctx, cands)
				got <- res{idx, l, err}
			}()
			waiting := func(o string) int {
				for _, ts := range d.Snapshot().Targets {
					if ts.Origin == canonicalOrigin(o) {
						return ts.Background.Waiting + ts.Interactive.Waiting
					}
				}
				return 0
			}
			waitFor(t, "the waiter queued", func() bool { return waiting(testOrigin)+waiting(anyOriginB) == 1 })
			// Free the target the waiter is NOT queued on.
			other, keep := hA, hB
			want := testOrigin
			if waiting(testOrigin) == 1 {
				other, keep, want = hB, hA, anyOriginB
			}
			other.Release()
			select {
			case r := <-got:
				if r.err != nil {
					t.Fatal(r.err)
				}
				if originOf(cands, r.idx) != want {
					t.Fatalf("admitted on %s, want %s (the one that freed)", originOf(cands, r.idx), want)
				}
				if waiting(testOrigin)+waiting(anyOriginB) != 0 {
					t.Fatal("the admitted waiter is still queued on its first target")
				}
				r.l.Release()
			case <-time.After(3 * time.Second):
				t.Fatal("the waiter hung on its own queue while the other target was free")
			}
			keep.Release()
			// The released slot of the first target is free, not handed to a ghost.
			idx, l, _, err := d.TryAcquireAny(ctx, cands)
			if err != nil {
				t.Fatalf("after all releases: %v (idx %d)", err, idx)
			}
			l.Release()
		})
	}
}

// No double admission under churn: never more leases on a target than its
// slots, every caller admitted exactly once, nothing left queued.
func TestAcquireAnyChurnNeverOverAdmits(t *testing.T) {
	origins := []string{testOrigin, anyOriginB, anyOriginC}
	d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 2, anyOriginC: 1}))
	slots := map[string]int{testOrigin: 1, anyOriginB: 2, anyOriginC: 1}
	cands := bgCands(origins...)
	var mu sync.Mutex
	held := map[string]int{}
	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				idx, l, _, err := d.AcquireAny(context.Background(), cands)
				if err != nil {
					t.Errorf("AcquireAny: %v", err)
					return
				}
				o := originOf(cands, idx)
				mu.Lock()
				held[o]++
				if held[o] > slots[o] {
					t.Errorf("%s holds %d leases, slots %d", o, held[o], slots[o])
				}
				mu.Unlock()
				if (g+i)%3 == 0 {
					time.Sleep(time.Duration(g%4) * 100 * time.Microsecond)
				}
				mu.Lock()
				held[o]--
				mu.Unlock()
				l.Release()
			}
		}(g)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("churn did not finish: a waiter was lost")
	}
	for _, ts := range d.Snapshot().Targets {
		if ts.Held != 0 || ts.Background.Waiting != 0 {
			t.Fatalf("after churn %s: held %d, waiting %d", ts.Origin, ts.Held, ts.Background.Waiting)
		}
	}
}

// An interactive request does not preempt background work on a full target
// while an equivalent target has a free slot; with every target full it
// waits and preempts where it waits (MW18 unchanged).
func TestAcquireAnyInteractivePreemptsOnlyWhenAllAreFull(t *testing.T) {
	p := Policy{Targets: map[string]TargetPolicy{
		testOrigin: {Slots: 1, PreemptBackground: true},
		anyOriginB: {Slots: 1, PreemptBackground: true},
	}}
	d, _ := newTestDispatcher(t, DefaultSettings(), p)
	bgA, bgCtxA, err := d.Acquire(context.Background(), Request{Target: Target{Origin: testOrigin}, Class: ClassBackground, Role: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	defer bgA.Release()
	ireq := func(o string) Request { return Request{Target: Target{Origin: o}, Class: ClassInteractive, Role: "chat"} }
	cands := []Candidate{{Request: ireq(testOrigin)}, {Request: ireq(anyOriginB)}}
	idx, l, _, err := d.AcquireAny(ictx(principal("p")), cands)
	if err != nil || originOf(cands, idx) != anyOriginB {
		t.Fatalf("interactive = (%d, %v), want the free %s", idx, err, anyOriginB)
	}
	if bgCtxA.Err() != nil {
		t.Fatal("background work on A was preempted although B was free")
	}
	var preempts int64
	for _, ts := range d.Snapshot().Targets {
		preempts += ts.Preempt.PreemptsTotal
	}
	if preempts != 0 {
		t.Fatalf("preempts = %d, want 0", preempts)
	}
	l.Release()
}

// The wait choice skips a target whose queue cap would refuse the request
// while another candidate has room (review finding 3).
func TestAcquireAnyWaitChoiceRespectsTheQueueCap(t *testing.T) {
	s := DefaultSettings()
	s.BackgroundQueueMax = 2
	d, _ := newTestDispatcher(t, s, slotsPolicy(map[string]int{testOrigin: 4, anyOriginB: 1}))
	reqA := Request{Target: Target{Origin: testOrigin}, Class: ClassBackground, Role: "embed"}
	reqB := Request{Target: Target{Origin: anyOriginB}, Class: ClassBackground, Role: "embed"}
	for i := 0; i < 4; i++ {
		l, _, _ := d.Acquire(context.Background(), reqA)
		defer l.Release()
	}
	hB, _, _ := d.Acquire(context.Background(), reqB)
	waitCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 2; i++ {
		go func() {
			if l, _, err := d.Acquire(waitCtx, reqA); err == nil {
				l.Release()
			}
		}()
	}
	waitFor(t, "A's queue at its cap", func() bool { return backgroundWaiting(d, testOrigin) == 2 })
	got := make(chan error, 1)
	go func() {
		_, l, _, err := d.AcquireAny(context.Background(), bgCands(testOrigin, anyOriginB))
		if err == nil {
			l.Release()
		}
		got <- err
	}()
	waitFor(t, "the waiter queued on B", func() bool { return backgroundWaiting(d, anyOriginB) == 1 })
	hB.Release()
	if err := <-got; err != nil {
		t.Fatalf("AcquireAny = %v, want admission on B (A's queue was full)", err)
	}
}

// A foreign interactive waiter keeps its class rank on the target that
// frees: it goes before that target's own aged background head (review
// finding 4).
func TestAcquireAnyForeignInteractiveBeforeAgedBackground(t *testing.T) {
	s := DefaultSettings()
	s.BackgroundAgingAfter = 30 * time.Millisecond
	d, _ := newTestDispatcher(t, s, slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1}))
	bg := func(o string) Request { return Request{Target: Target{Origin: o}, Class: ClassBackground, Role: "chat"} }
	hA, _, _ := d.Acquire(context.Background(), bg(testOrigin))
	defer hA.Release()
	hB, _, _ := d.Acquire(context.Background(), bg(anyOriginB))
	done := d.InteractiveArrived() // demand: background waits behind the herald
	defer done()
	bgDone := make(chan *Lease, 1)
	go func() {
		l, _, err := d.Acquire(context.Background(), bg(anyOriginB))
		if err != nil {
			bgDone <- nil
			return
		}
		bgDone <- l
	}()
	waitFor(t, "B's background head queued", func() bool { return backgroundWaiting(d, anyOriginB) == 1 })
	time.Sleep(60 * time.Millisecond) // the head ages past BackgroundAgingAfter
	ireq := func(o string) Request { return Request{Target: Target{Origin: o}, Class: ClassInteractive, Role: "chat"} }
	type res struct {
		idx int
		l   *Lease
		err error
	}
	got := make(chan res, 1)
	go func() {
		idx, l, _, err := d.AcquireAny(ictx(principal("p")), []Candidate{{Request: ireq(testOrigin)}, {Request: ireq(anyOriginB)}})
		got <- res{idx, l, err}
	}()
	waitFor(t, "the interactive waiter queued on A", func() bool {
		for _, ts := range d.Snapshot().Targets {
			if ts.Origin == canonicalOrigin(testOrigin) && ts.Interactive.Waiting == 1 {
				return true
			}
		}
		return false
	})
	hB.Release()
	select {
	case r := <-got:
		if r.err != nil || r.idx != 1 {
			t.Fatalf("interactive = (%d, %v), want admission on B", r.idx, r.err)
		}
		r.l.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("B's aged background head took the unit before the waiting interactive request")
	}
	done()
	if l := <-bgDone; l != nil {
		l.Release()
	}
}

// Several rows on one target: the row of the lowest stage stands for the
// target, not the first row in chain order (CodeRabbit on #646). With an
// affinity key stage 0 is the key's home row; a free home row keeps the
// conversation, and with every target full it waits on the home row's
// target. A1 (stage 2) and A2 (stage 0, home) share one origin, B (stage 1)
// is another.
func TestAcquireAnySameTargetKeepsItsLowestStage(t *testing.T) {
	staged := func() []Candidate {
		cands := bgCands(testOrigin, testOrigin, anyOriginB)
		cands[0].Stage, cands[1].Stage, cands[2].Stage = 2, 0, 1
		return cands
	}
	t.Run("free", func(t *testing.T) {
		d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 2, anyOriginB: 2}))
		cands := staged()
		idx, l, _, err := d.AcquireAny(context.Background(), cands)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Release()
		if idx != 1 {
			t.Fatalf("admitted on candidate %d (%s, stage %d), want 1: the home row (stage 0) has a free slot",
				idx, originOf(cands, idx), cands[idx].Stage)
		}
	})
	t.Run("full", func(t *testing.T) {
		d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1}))
		hA, _, err := d.Acquire(context.Background(), Request{Target: Target{Origin: testOrigin}, Class: ClassBackground, Role: "embed"})
		if err != nil {
			t.Fatal(err)
		}
		hB, _, err := d.Acquire(context.Background(), Request{Target: Target{Origin: anyOriginB}, Class: ClassBackground, Role: "embed"})
		if err != nil {
			t.Fatal(err)
		}
		defer hB.Release()
		cands := staged()
		type res struct {
			idx int
			l   *Lease
			err error
		}
		got := make(chan res, 1)
		go func() {
			idx, l, _, err := d.AcquireAny(context.Background(), cands)
			got <- res{idx, l, err}
		}()
		waitFor(t, "the waiter queued", func() bool {
			return backgroundWaiting(d, testOrigin)+backgroundWaiting(d, anyOriginB) == 1
		})
		if backgroundWaiting(d, testOrigin) != 1 {
			t.Fatalf("the waiter queued on %s (stage 1), want %s: the home row's target (stage 0) is the lowest stage", anyOriginB, testOrigin)
		}
		hA.Release()
		select {
		case r := <-got:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.idx != 1 {
				t.Fatalf("admitted on candidate %d, want 1 (the home row)", r.idx)
			}
			r.l.Release()
		case <-time.After(3 * time.Second):
			t.Fatal("the release on the home row's target did not admit the waiter")
		}
	})
}

// Ties rotate within each group (CodeRabbit on #646): calls that alternate
// between two disjoint groups of two targets, each released before the next
// call, use every target of both groups. One counter shared by all groups
// advanced by two between a group's calls, so modulo two each group started
// on the same target every time and its other target never served. Three
// targets of one group take turns as well.
func TestAcquireAnyTiesRotatePerGroup(t *testing.T) {
	const anyOriginD = "http://gpu-d:8089"
	t.Run("two groups alternate", func(t *testing.T) {
		d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 2, anyOriginB: 2, anyOriginC: 2, anyOriginD: 2}))
		groups := [][]Candidate{bgCands(testOrigin, anyOriginB), bgCands(anyOriginC, anyOriginD)}
		seen := map[string]int{}
		for i := 0; i < 8; i++ {
			cands := groups[i%2]
			idx, l, _, err := d.AcquireAny(context.Background(), cands)
			if err != nil {
				t.Fatal(err)
			}
			seen[originOf(cands, idx)]++
			l.Release()
		}
		for _, o := range []string{testOrigin, anyOriginB, anyOriginC, anyOriginD} {
			if seen[o] != 2 {
				t.Fatalf("idle ties of two alternating groups = %v, want 2 on each target", seen)
			}
		}
	})
	t.Run("three targets", func(t *testing.T) {
		d, _ := newTestDispatcher(t, DefaultSettings(), slotsPolicy(map[string]int{testOrigin: 2, anyOriginB: 2, anyOriginC: 2}))
		cands := bgCands(testOrigin, anyOriginB, anyOriginC)
		seen := map[string]int{}
		for i := 0; i < 9; i++ {
			idx, l, _, err := d.AcquireAny(context.Background(), cands)
			if err != nil {
				t.Fatal(err)
			}
			seen[originOf(cands, idx)]++
			l.Release()
		}
		for _, o := range []string{testOrigin, anyOriginB, anyOriginC} {
			if seen[o] != 3 {
				t.Fatalf("idle ties over three targets = %v, want 3 on each", seen)
			}
		}
	})
}

// The timing of the wait choice is decided over the candidates the choice
// may queue on (CodeRabbit on #646): a candidate whose queue is at its cap
// is skipped by the choice, so its missing lease samples do not turn the
// duration weighting off for the others. A: nobody queued, leases of 1 s;
// B: one queued, leases of 10 ms; C: queue at its cap, no samples. Timed, B
// is the shorter wait (3 × 10 ms against 2 × 1 s); by depth alone it is A.
func TestAcquireAnyWaitTimingIgnoresACappedCandidate(t *testing.T) {
	s := DefaultSettings()
	s.BackgroundQueueMax = 2
	d, _ := newTestDispatcher(t, s, slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1, anyOriginC: 1}))
	d.SeedLeaseSamplesForTest(testOrigin, ClassBackground, 8, time.Second)
	d.SeedLeaseSamplesForTest(anyOriginB, ClassBackground, 8, 10*time.Millisecond)
	req := func(o string) Request {
		return Request{Target: Target{Origin: o}, Class: ClassBackground, Role: "embed"}
	}
	for _, o := range []string{testOrigin, anyOriginB, anyOriginC} {
		h, _, err := d.Acquire(context.Background(), req(o))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
	}
	waitCtx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	queue := func(o string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l, _, err := d.Acquire(waitCtx, req(o)); err == nil {
				l.Release()
			}
		}()
	}
	queue(anyOriginB)
	queue(anyOriginC)
	queue(anyOriginC)
	waitFor(t, "B with one waiter, C at its cap", func() bool {
		return backgroundWaiting(d, anyOriginB) == 1 && backgroundWaiting(d, anyOriginC) == 2
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, l, _, err := d.AcquireAny(waitCtx, bgCands(testOrigin, anyOriginB, anyOriginC)); err == nil {
			l.Release()
		}
	}()
	waitFor(t, "the waiter queued", func() bool {
		return backgroundWaiting(d, testOrigin)+backgroundWaiting(d, anyOriginB) == 2
	})
	if a := backgroundWaiting(d, testOrigin); a != 0 {
		t.Fatalf("the waiter queued on %s (2 × 1 s) by depth, want %s (3 × 10 ms): the capped %s turned the timing off", testOrigin, anyOriginB, anyOriginC)
	}
}

// A foreign background waiter takes the aging escape on the target that
// frees (CodeRabbit on #646): under sustained interactive demand a
// background waiter of two targets that has aged past
// background_aging_after is admitted by the other target when that frees a
// unit — as that target's own aged head would be — and counted there as an
// aged admission. On a target whose coupling invariant forbids the escape
// (an interactive role without preempt_background) it keeps waiting.
func TestAcquireAnyForeignBackgroundTakesTheAgingEscape(t *testing.T) {
	for _, coupled := range []bool{true, false} {
		name := "escape"
		if !coupled {
			name = "no escape without preemption"
		}
		t.Run(name, func(t *testing.T) {
			s := DefaultSettings()
			s.BackgroundAgingAfter = 30 * time.Millisecond
			p := Policy{Targets: map[string]TargetPolicy{
				testOrigin: {Slots: 1},
				anyOriginB: {Slots: 1},
			}}
			if !coupled {
				p.Targets[testOrigin] = TargetPolicy{Slots: 1, InteractiveRole: true}
				p.Targets[anyOriginB] = TargetPolicy{Slots: 1, InteractiveRole: true}
			}
			d, _ := newTestDispatcher(t, s, p)
			bg := func(o string) Request {
				return Request{Target: Target{Origin: o}, Class: ClassBackground, Role: "embed"}
			}
			hA, _, err := d.Acquire(context.Background(), bg(testOrigin))
			if err != nil {
				t.Fatal(err)
			}
			hB, _, err := d.Acquire(context.Background(), bg(anyOriginB))
			if err != nil {
				t.Fatal(err)
			}
			done := d.InteractiveArrived() // sustained demand: the herald holds background
			defer done()
			cands := bgCands(testOrigin, anyOriginB)
			type res struct {
				idx int
				l   *Lease
				err error
			}
			waitCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			got := make(chan res, 1)
			go func() {
				idx, l, _, err := d.AcquireAny(waitCtx, cands)
				got <- res{idx, l, err}
			}()
			waitFor(t, "the waiter queued", func() bool {
				return backgroundWaiting(d, testOrigin)+backgroundWaiting(d, anyOriginB) == 1
			})
			time.Sleep(60 * time.Millisecond) // the waiter ages past BackgroundAgingAfter
			// Free the target the waiter is NOT queued on.
			other, keep, want := hB, hA, anyOriginB
			if backgroundWaiting(d, anyOriginB) == 1 {
				other, keep, want = hA, hB, testOrigin
			}
			defer keep.Release()
			other.Release()
			agedAdmits := func() int64 {
				for _, ts := range d.Snapshot().Targets {
					if ts.Origin == canonicalOrigin(want) {
						return ts.Preempt.AgedAdmitsTotal
					}
				}
				return -1
			}
			if !coupled {
				select {
				case r := <-got:
					if r.l != nil {
						r.l.Release()
					}
					t.Fatalf("admitted on %s (err %v) through the aging escape on a target with an interactive role and no preemption", originOf(cands, r.idx), r.err)
				case <-time.After(200 * time.Millisecond):
				}
				if n := agedAdmits(); n != 0 {
					t.Fatalf("aged admissions on %s = %d, want 0", want, n)
				}
				cancel()
				<-got
				return
			}
			select {
			case r := <-got:
				if r.err != nil {
					t.Fatal(r.err)
				}
				defer r.l.Release()
				if originOf(cands, r.idx) != want {
					t.Fatalf("admitted on %s, want %s (the one that freed)", originOf(cands, r.idx), want)
				}
				if !r.l.agedAdmit {
					t.Fatal("the lease is not marked as an aged admission")
				}
				if n := agedAdmits(); n != 1 {
					t.Fatalf("aged admissions on %s = %d, want 1", want, n)
				}
				if backgroundWaiting(d, testOrigin)+backgroundWaiting(d, anyOriginB) != 0 {
					t.Fatal("the admitted waiter is still queued on its first target")
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("the aged background waiter stayed queued while %s was free under interactive demand", want)
			}
		})
	}
}

// A foreign background waiter whose other target freed BEFORE it aged (the
// independent review of F-W10, finding 2): no release follows on that
// target, so no wake asks for it when the waiter passes
// background_aging_after — the reaper's tick does (FA trigger (b),
// dispatcher.go reapNow: with the escape armed every tick wakes every
// target), as for the target's own aged head. Admitted there within one
// reap interval (5 s) of aging, counted as an aged admission.
func TestAcquireAnyForeignBackgroundAgedOnAnIdleTargetTakesTheReapTick(t *testing.T) {
	const aging = 300 * time.Millisecond
	s := DefaultSettings()
	s.BackgroundAgingAfter = aging
	d, _ := newTestDispatcher(t, s, slotsPolicy(map[string]int{testOrigin: 1, anyOriginB: 1}))
	bg := func(o string) Request { return Request{Target: Target{Origin: o}, Class: ClassBackground, Role: "embed"} }
	hA, _, err := d.Acquire(context.Background(), bg(testOrigin))
	if err != nil {
		t.Fatal(err)
	}
	hB, _, err := d.Acquire(context.Background(), bg(anyOriginB))
	if err != nil {
		t.Fatal(err)
	}
	done := d.InteractiveArrived() // sustained demand: the herald holds background
	defer done()
	cands := bgCands(testOrigin, anyOriginB)
	type res struct {
		idx int
		l   *Lease
		err error
	}
	waitCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan res, 1)
	start := time.Now()
	go func() {
		idx, l, _, err := d.AcquireAny(waitCtx, cands)
		got <- res{idx, l, err}
	}()
	waitFor(t, "the waiter queued", func() bool {
		return backgroundWaiting(d, testOrigin)+backgroundWaiting(d, anyOriginB) == 1
	})
	// Free the target the waiter is NOT queued on while it is still young.
	other, keep, want := hB, hA, anyOriginB
	if backgroundWaiting(d, anyOriginB) == 1 {
		other, keep, want = hA, hB, testOrigin
	}
	defer keep.Release()
	other.Release()
	if time.Since(start) >= aging {
		t.Skipf("the host took %v to free the other target, past the aging of %v: the case needs a free target before the waiter ages", time.Since(start), aging)
	}
	select {
	case r := <-got:
		if r.l != nil {
			r.l.Release()
		}
		t.Fatalf("admitted on %s (err %v) before it aged, under interactive demand", originOf(cands, r.idx), r.err)
	case <-time.After(aging - time.Since(start) + 100*time.Millisecond):
	}
	d.ReapForTest(time.Now()) // the reaper's tick
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatal(r.err)
		}
		defer r.l.Release()
		if originOf(cands, r.idx) != want {
			t.Fatalf("admitted on %s, want %s (the free one)", originOf(cands, r.idx), want)
		}
		if !r.l.agedAdmit {
			t.Fatal("the lease is not marked as an aged admission")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("the aged background waiter stayed queued after the reap tick while %s was free", want)
	}
}
