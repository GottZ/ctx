//go:build !race

package oai

// The CPU gate of the chat parse (FOLGE-P hardening H-6), outside -race
// builds like the wall-time gate of dispatch (fairness_cost_test.go): the
// race detector weighs the byte-wise decoder far more than encoding/json —
// at most 1.66 against the base under -race on a quiet host, 2.2–2.6 under
// a host load of 9–15 in 4 of the runs of -count=200 (bau report) — while
// without it the parse stays at 0.75 or less on keys of ASCII and escapes,
// under parseCPURatioMaxUTF8 on keys of literal UTF-8 (Delta-Review 2 F-3),
// and is linear in a prefix two keys share, of invalid UTF-8 too
// (Delta-Review 3 R3-0). Every plain `go test` runs it, the CI in its
// integration job (no -race) on every push and pull request.
//
// The gate against the base does not run under coverage (Delta-Review 2 F-2):
// the nightly and the dispatched integration job run with -covermode=atomic,
// which instruments this package's parse and not the oracle in the test file
// — the ratio measures the instrumentation there (up to 5.5 against 2, 4 of 4
// runs red), not the parse. It skips itself then, with the reason in the
// skip. The gate of the shared prefix compares the parse with itself and runs
// there too.
//
// A form that exceeds a bound is measured again (Delta-Review 4 R4-1,
// gateForm): up to cpuPasses passes of the same rounds, and the gate fails
// only when every pass exceeds. A loaded host inflated single measurements
// past the bounds (growth up to 14.89 beside ten busy loops, 9.9 in the CI
// form at a host load of about 45) where the cost is linear; a cost that is
// not linear exceeds in every pass. Each pass that leads to another is
// logged ("FOLGEP cpu retry"), so a green run with repeats stays visible.
// The bounds stay as they are, and no pass is averaged with another.

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// TestParseCPUAgainstTheBase is the gate at 256 KiB per form (the effect is
// per key, so it shows at this size as at 8 MiB; the 8 MiB numbers are in
// the bau report).
func TestParseCPUAgainstTheBase(t *testing.T) {
	skipUnderCoverage(t)
	size := 256 << 10
	if v, err := strconv.Atoi(os.Getenv("CTX_FOLGEP_CPU_BYTES")); err == nil && v > 0 {
		size = v // the report's 8 MiB run
	}
	for _, f := range cpuForms(size) {
		// Both parses answer alike (the answer itself is gate 2's: on a part
		// or an image_url the base named one of the refused keys at random).
		n, o := newParse(f.body, f.l), baseParse(f.body, f.l)
		if n.stage != o.stage || n.code != o.code {
			t.Fatalf("form %s: new %s %q, base %s %q", f.name, n.stage, n.code, o.stage, o.code)
		}
		gateForm(t, f.name, func(pass int) []string {
			ratio, mn, mb := cpuRatio(f, 7)
			t.Logf("FOLGEP cpu form=%s bytes=%d answer=%s/%s new=%v base=%v ratio=%.2f pass=%d", f.name, len(f.body), n.stage, n.code, mn, mb, ratio, pass)
			if ratio > f.bound() {
				return []string{fmt.Sprintf("the parse takes %v, %.2f × the base parse's %v (at most %g ×)", mn, ratio, mb, f.bound())}
			}
			return nil
		})
	}
}

// TestParseCPUIsLinearInASharedPrefix is the gate of Delta-Review 3 R3-0:
// two keys sharing a prefix across the whole body, of invalid UTF-8 bytes
// among others, on the top level, a message and a part. Hardening 2's run
// copy scanned the rest of the shared bytes for a backslash at every invalid
// byte: 8.2 s for one 1 MiB request over the route, 11 min for 8 MiB, where
// the parse before it took 44 ms and 0.42 s. gatePrefixForms holds the cost
// of each form to a linear one, at every size of cpuPrefixSizes.
func TestParseCPUIsLinearInASharedPrefix(t *testing.T) {
	for _, f := range prefixForms(cpuPrefixSizes()[0]) {
		n, o := newParse(f.body, f.l), baseParse(f.body, f.l)
		if n.stage != o.stage || n.code != o.code {
			t.Fatalf("form %s: new %s %q, base %s %q", f.name, n.stage, n.code, o.stage, o.code)
		}
	}
	gatePrefixForms(t, prefixForms, func(f cpuForm) string {
		n := newParse(f.body, f.l)
		return n.stage + "/" + n.code
	})
}

// gatePrefixForms holds the prefix forms to a cost that is linear in the
// prefix: one parse of a body costs as much as cpuPrefixParts parses of the
// same form at a cpuPrefixParts-th of its size. Both sides read as many bytes
// of the same kind with the same code, so the machine weighs on both alike,
// and what counts is the processor time of the thread (threadCPU), so a wait
// for the processor does not count. A linear cost comes to 1, one quadratic
// in the prefix to cpuPrefixParts, and a form fails where it is nearer to the
// second: above the square root. Measured on two cores: 0.52 to 1.92, beside
// eight busy loops on the same two 0.52 to 1.81 (by the wall clock 0.09 to
// 6.80 there); 23 and more with a scan of the rest at every invalid byte.
//
// Until 2026-12-24 the gate took the time at 256 KiB against the one at 64 KiB
// (4 linear, 16 quadratic, at most 8), and against the base parse's (at most 2
// or 4). How two different programs compare is a property of the processor,
// though: with two top-level keys of raw surrogates the chat parse took 0.88
// to 1.18 × the base parse on the runners of thirty nights, and 2.53 or 2.54 ×
// in each of three passes on the one that turned the gate red, with the cost
// growing 4.0 × for 4 × the body. And on a busy core the smaller parse ran
// between two turns of other processes while the larger one waited for some
// (up to 37 × for 4 × the body beside eight busy loops).
//
// The bound against the base parse also found a quadratic cost with a small
// factor, which shows at the largest body now, and a dear but linear one,
// which this gate does not judge: TestParseCPUAgainstTheBase,
// TestEmbedInputCPUAgainstTheBase and the two route tests of a shared invalid
// prefix find it where it is in the decoder or on the forms they have, and
// nothing finds one that is only on raw surrogates or stray continuation
// bytes.
//
// The first form over the bound ends the gate: a cost that is not linear
// takes minutes on the forms after it.
func gatePrefixForms(t *testing.T, forms func(size int) []cpuForm, parse func(f cpuForm) string) {
	t.Helper()
	runtime.LockOSThread() // threadCPU is this thread's
	defer runtime.UnlockOSThread()
	for _, size := range cpuPrefixSizes() {
		parts := forms(size / cpuPrefixParts)
		for i, whole := range forms(size) {
			part := parts[i]
			runtime.GC() // what the form before left behind is not marked during this one
			gateForm(t, fmt.Sprintf("%s@%d", whole.name, len(whole.body)), func(pass int) []string {
				c0 := threadCPU(t)
				answer := parse(whole)
				c1 := threadCPU(t)
				for range cpuPrefixParts {
					if a := parse(part); a != answer {
						t.Fatalf("form %s: the parse answers %q at %d B and %q at %d B", whole.name, answer, len(whole.body), a, len(part.body))
					}
				}
				one, all := c1-c0, threadCPU(t)-c1
				ratio := float64(one) / float64(max(all, 1))
				t.Logf("CPU prefix form=%s bytes=%d/%d answer=%s one=%v parts=%v ratio=%.2f pass=%d", whole.name, len(whole.body), len(part.body), answer, one, all, ratio, pass)
				if limit := math.Sqrt(cpuPrefixParts); ratio > limit {
					return []string{fmt.Sprintf("one parse of %d B takes %v, %.2f × the %v of %d parses of %d B (at most %g ×: the cost is not linear in the shared prefix)", len(whole.body), one, ratio, all, cpuPrefixParts, len(part.body), limit)}
				}
				return nil
			})
			if t.Failed() {
				return
			}
		}
	}
}

// gateForm decides one form of a CPU gate (Delta-Review 4 R4-1). measure
// runs one pass — the form's rounds, as many as every pass has — and returns
// each bound the pass exceeds as the text of its error, none when the pass
// holds. The form holds as soon as one pass holds every bound. A pass that
// exceeds one is logged with the form, the pass and the values, and the form
// is measured again, cpuPasses passes at most; the gate fails only when
// every pass exceeds, and its error names each of them.
func gateForm(t *testing.T, form string, measure func(pass int) []string) {
	t.Helper()
	var passes []string
	for pass := 1; pass <= cpuPasses; pass++ {
		over := measure(pass)
		if len(over) == 0 {
			return
		}
		passes = append(passes, fmt.Sprintf("pass %d: %s", pass, strings.Join(over, "; ")))
		if pass < cpuPasses {
			t.Logf("FOLGEP cpu retry form=%s pass=%d of %d: %s — measuring the form again", form, pass, cpuPasses, strings.Join(over, "; "))
		}
	}
	t.Errorf("form %s: each of %d passes exceeds a bound — %s", form, cpuPasses, strings.Join(passes, " | "))
}

// skipUnderCoverage skips a CPU gate under coverage instrumentation
// (Delta-Review 2 F-2).
func skipUnderCoverage(t *testing.T) {
	t.Helper()
	if mode := testing.CoverMode(); mode != "" {
		t.Skipf("coverage instrumentation (-covermode=%s) weighs the parse, not the oracle in the test file: the ratio would measure the instrumentation — the gate runs in the CI integration job without coverage (push, pull request)", mode)
	}
}
