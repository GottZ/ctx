// The synthesis prompt frames a source as untrusted on TWO independent
// anchors — the registry type's retrieval.untrusted (W02-4) AND the
// server-owned pack mark (metadata.pack_name). The mark test pins the
// second anchor: a block with the mark and a type that carries no untrusted
// policy (knowledge) must still be framed, in the Source flag AND in the
// rendered prompt text.
package handler

import (
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/llm"
)

// buildFramedPrompt builds the synthesis prompt for one source carrying flag
// the way the query handler's Step 7 builds it (llm.Source.Untrusted is what
// BuildPrompt reads).
func buildFramedPrompt(flag bool) (system, user string) {
	return llm.BuildPrompt("what does the block say?", []llm.Source{{
		ID:        "b1",
		Title:     "probe",
		Category:  "knowledge",
		Content:   "probe content",
		Score:     1,
		Untrusted: flag,
	}}, nil, llm.SynthesisSettings{})
}

func TestSourceUntrusted_PackMarkFramesWithoutUntrustedType(t *testing.T) {
	set := blocktype.NewRegistry().Snapshot()
	if set.IsUntrusted("knowledge") {
		t.Fatal("premise: knowledge must not carry retrieval.untrusted")
	}

	// Block with the pack mark, type knowledge (no untrusted policy).
	if got := sourceUntrusted(set, "knowledge", true); !got {
		t.Fatal("sourceUntrusted(knowledge, pack-marked) = false — the mark is not a second framing anchor")
	} else {
		system, user := buildFramedPrompt(got)
		if !strings.Contains(system, llm.UntrustedSourceRule) {
			t.Error("prompt lacks the untrusted framing rule for a pack-marked block of a trusted type")
		}
		if !strings.Contains(user, `trust="untrusted"`) {
			t.Error("rendered source lacks trust=\"untrusted\" for a pack-marked block")
		}
	}
}

func TestSourceUntrusted_UnmarkedTrustedTypeUnframed(t *testing.T) {
	set := blocktype.NewRegistry().Snapshot()
	if sourceUntrusted(set, "knowledge", false) {
		t.Fatal("sourceUntrusted(knowledge, unmarked) = true — normal blocks must not change behavior")
	}
	system, user := buildFramedPrompt(false)
	if strings.Contains(system, llm.UntrustedSourceRule) {
		t.Error("prompt carries the untrusted rule for a normal block")
	}
	if strings.Contains(user, `trust="untrusted"`) {
		t.Error("rendered normal source carries trust=\"untrusted\"")
	}
}

func TestSourceUntrusted_PackTypeWithoutMarkStillFramed(t *testing.T) {
	set := blocktype.NewRegistry().Snapshot()
	if !set.IsUntrusted("pack") {
		t.Fatal("premise: pack must carry retrieval.untrusted")
	}
	if !sourceUntrusted(set, "pack", false) {
		t.Fatal("sourceUntrusted(pack, unmarked) = false — the type anchor must stay")
	}
	system, user := buildFramedPrompt(true)
	if !strings.Contains(system, llm.UntrustedSourceRule) || !strings.Contains(user, `trust="untrusted"`) {
		t.Error("prompt is not framed for a pack-typed block without a mark")
	}
}
