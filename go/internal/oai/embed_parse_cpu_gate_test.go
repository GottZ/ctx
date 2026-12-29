//go:build !race

package oai

// The CPU gate of the embeddings parse (W02-09 rebase round 2, part A),
// outside -race builds, and against the base outside coverage builds, like
// FOLGE-P's gate of the chat parse (parse_cpu_gate_test.go, the reasons
// there): since the port the embeddings parse classifies, repeats and orders
// its keys with FOLGE-P's levelKeys, keyIndex and cmpKeys, and inherits their
// cost — Delta-Review 3 R3-0 (a prefix of invalid UTF-8 two keys share,
// quadratic under FOLGE-P's hardening 2) would have reached this parse
// through the same cmpKeys (FOLGE-P Fremd-Review 3 §10). Every form of
// embedCPUForms stays within its bound against the parse before the port, and
// the cost of the prefix forms is linear in the prefix. A form over a bound
// is measured again like the chat parse's (gateForm, cpuPasses; FOLGE-P
// Delta-Review 4 R4-1): the gate fails only when every pass exceeds, each
// repeat is logged, the bounds stay.

import (
	"fmt"
	"testing"
)

func TestEmbedParseCPUAgainstTheBase(t *testing.T) {
	skipUnderCoverage(t)
	for _, f := range embedCPUForms(256 << 10) {
		if d := embedOutcomeDiff(f.body); d != "" {
			t.Fatalf("form %s: the parses answer differently: %s", f.name, d)
		}
		gateForm(t, f.name, func(pass int) []string {
			ratio, mn, mb := embedCPURatio(f.body, 7)
			t.Logf("W0209 cpu form=%s bytes=%d answer=%s new=%v base=%v ratio=%.2f pass=%d", f.name, len(f.body), embedOutcomeOf(parseEmbedTop(f.body, nil)), mn, mb, ratio, pass)
			if ratio > f.bound() {
				return []string{fmt.Sprintf("the parse takes %v, %.2f × the base parse's %v (at most %g ×)", mn, ratio, mb, f.bound())}
			}
			return nil
		})
	}
}

// TestEmbedParseCPUIsLinearInASharedPrefix is the chat parse's gate
// (TestParseCPUIsLinearInASharedPrefix, gatePrefixForms) on the one key level
// of an embeddings request.
func TestEmbedParseCPUIsLinearInASharedPrefix(t *testing.T) {
	for _, f := range embedPrefixForms(cpuPrefixSizes()[0]) {
		if d := embedOutcomeDiff(f.body); d != "" {
			t.Fatalf("form %s: the parses answer differently: %s", f.name, d)
		}
	}
	gatePrefixForms(t, embedPrefixForms, func(f cpuForm) string {
		return embedOutcomeOf(parseEmbedTop(f.body, nil))
	})
}
