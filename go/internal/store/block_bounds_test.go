package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestBlockBoundsCount: what the bounds count (issue #569) — the JSON text
// PostgreSQL stores, without the keys ctx writes itself. That the two sides
// count the same, Go before a statement and PostgreSQL in it, is
// TestBlockBoundsCountAsPostgreSQL.
func TestBlockBoundsCount(t *testing.T) {
	const at = 10 // {"a": "b"}
	bounds := BlockBounds{MetadataBytes: at}
	for _, c := range []struct {
		name  string
		doc   map[string]any
		bytes int
	}{
		{"none", nil, 0},
		{"empty", map[string]any{}, 0},
		{"at the bound", map[string]any{"a": "b"}, at},
		{"beside the guard's keys", map[string]any{"a": "b", "guard_status": "clean", "guard_verdict": map[string]any{"x": strings.Repeat("y", 1000)}}, at},
		{"beside the detector's", map[string]any{"a": "b", "sensitivity_detector": map[string]any{"kind": "aws-key", "reason": "AWS access key id pattern"}}, at},
		{"beside the audit entry", map[string]any{"a": "b", "sensitivity_audit": map[string]any{
			"by": "01a29c1c-bab1-77ad-ba05-601b1536c418", "at": "2026-12-22T09:00:00Z", "from": "credentials", "to": "internal"}}, at},
		{"beside a comment's number and default author", map[string]any{"a": "b", "local_seq": 12, "author": commentAuthorDefault}, at},
		// A value longer than any ctx writes there is a caller's, and counts.
		{"a caller's text under the detector's key", map[string]any{"sensitivity_detector": strings.Repeat("x", 100)}, len(`{"sensitivity_detector": ""}`) + 100},
		{"a caller's text under the audit's key", map[string]any{"sensitivity_audit": strings.Repeat("x", 200)}, len(`{"sensitivity_audit": ""}`) + 200},
		{"an author", map[string]any{"author": "somebody"}, len(`{"author": "somebody"}`)},
	} {
		if got := sizesOf(nil, c.doc).metadata; got != c.bytes {
			t.Errorf("%s: %d bytes, want %d", c.name, got, c.bytes)
		}
		if err := bounds.check(blockSizes{}, sizesOf(nil, c.doc)); (err != nil) != (c.bytes > at) {
			t.Errorf("%s: refused %v, want %v", c.name, err, c.bytes > at)
		}
	}
}

// TestDetectorVerdictsDoNotCount: ownMetadataKeys holds the longest value of
// each key, so every verdict the credentials detector gives stays uncounted.
func TestDetectorVerdictsDoNotCount(t *testing.T) {
	kinds := map[string]bool{}
	const random = "aB3xK9mP2qR7vT5wZ1nL8jH4gF6dS0cVeY2uI4oP"
	for _, content := range []string{ // assembled, so no scanner reads a secret in this file
		"key AKIA" + strings.Repeat("Z", 16),
		"-----BEGIN RSA " + "PRIVATE KEY-----",
		"eyJ" + strings.Repeat("a", 12) + ".eyJ" + strings.Repeat("b", 14) + "." + strings.Repeat("c", 20),
		"ghp_" + strings.Repeat("a", 36),
		"DB_PASSWORD=" + random,
		"blob " + random,
		"raw " + strings.Repeat("0123456789abcdef", 4),
	} {
		_, md, m := ApplyWriteDetector(content, SensitivityWrite{}, nil)
		if m == nil {
			t.Errorf("no verdict on %q", content)
			continue
		}
		kinds[m.Kind] = true
		if n := sizesOf(nil, md).metadata; n != 0 {
			t.Errorf("the verdict %s counts %d bytes", m.Kind, n)
		}
	}
	if len(kinds) != 7 {
		t.Errorf("%d kinds of verdict seen, want the detector's 7: %v", len(kinds), kinds)
	}
}

// TestCheckUpdateBounds: the stage's check of an update is the one the write
// makes — on what the update would leave, refusing only growth.
func TestCheckUpdateBounds(t *testing.T) {
	stored := &Block{Tags: []string{"12345", "1234"}, Metadata: map[string]any{"a": "12345", "b": "12345"}} // 17 and 28 bytes
	ctx := WithBlockBounds(context.Background(), BlockBounds{TagsBytes: 10, MetadataBytes: 20})
	audit := map[string]any{"by": "k", "at": "now", "from": "credentials", "to": "internal"}
	for _, c := range []struct {
		name string
		ctx  context.Context
		d    UpdateBlockData
		over string // the field refused, "" for none
	}{
		{"a new key", ctx, UpdateBlockData{MetadataMerge: map[string]any{"c": "1"}}, "metadata"},
		{"a larger value", ctx, UpdateBlockData{MetadataMerge: map[string]any{"a": "123456"}}, "metadata"},
		{"the same size, over the bound", ctx, UpdateBlockData{MetadataMerge: map[string]any{"a": "54321"}}, ""},
		{"a key less", ctx, UpdateBlockData{MetadataMerge: map[string]any{"a": nil}}, ""},
		{"a new key for a larger one", ctx, UpdateBlockData{MetadataMerge: map[string]any{"a": nil, "c": "1"}}, ""},
		{"no metadata", ctx, UpdateBlockData{Tags: []string{"123456"}}, ""},
		{"fewer tags, still over", ctx, UpdateBlockData{Tags: []string{"1234567"}}, ""},
		{"larger tags", ctx, UpdateBlockData{Tags: []string{"12345", "12345"}}, "tags"},
		{"a smaller document, still over", ctx, UpdateBlockData{Metadata: map[string]any{"a": "123456789012345"}}, ""},
		{"a larger document", ctx, UpdateBlockData{Metadata: map[string]any{"a": "12345678901234567890"}}, "metadata"},
		{"neither named", ctx, UpdateBlockData{Title: new(string)}, ""},
		{"tags beside a downgrade's audit entry", ctx, UpdateBlockData{Tags: []string{"1"}, SensitivityAudit: audit}, ""},
		{"no bounds", context.Background(), UpdateBlockData{MetadataMerge: map[string]any{"c": "1"}, Tags: []string{"12345", "12345"}}, ""},
	} {
		var bound *BlockBoundError
		field := ""
		if err := CheckUpdateBounds(c.ctx, stored, c.d); errors.As(err, &bound) {
			field = bound.Field
		}
		if field != c.over {
			t.Errorf("%s: refused %q, want %q", c.name, field, c.over)
		}
	}
}

// TestLocalPartOfAPulledBlock: over the bound, the keys the forge pull writes
// do not make room for a caller's: both parts keep the bound by themselves.
func TestLocalPartOfAPulledBlock(t *testing.T) {
	pad := func(n int) string { return strings.Repeat("m", n) }
	bounds := BlockBounds{MetadataBytes: 100}
	for _, c := range []struct {
		name          string
		stored, after map[string]any
		refused       bool
	}{
		{"pulled and local within the bound together", nil, map[string]any{"labels": []any{pad(30)}, "x": pad(30)}, false},
		{"the pulled part gives way to a first local one", map[string]any{"labels": []any{pad(80)}}, map[string]any{"labels": []any{}, "x": pad(70)}, false},
		{"and to a second", map[string]any{"labels": []any{pad(80)}, "x": pad(70)}, map[string]any{"labels": []any{}, "x": pad(70), "y": pad(60)}, true},
		{"a local part over the bound shrinks", map[string]any{"labels": []any{pad(80)}, "x": pad(150)}, map[string]any{"labels": []any{pad(80)}, "x": pad(140)}, false},
		{"over the bound, unchanged", map[string]any{"labels": []any{pad(80)}, "x": pad(150)}, map[string]any{"labels": []any{pad(80)}, "x": pad(150)}, false},
	} {
		if err := bounds.check(sizesOf(nil, c.stored), sizesOf(nil, c.after)); (err != nil) != c.refused {
			t.Errorf("%s: %v, want refused %v", c.name, err, c.refused)
		}
	}
}
