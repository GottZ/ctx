package store

import (
	"context"
	"errors"
	"testing"
)

// TestBlockBoundsCount: what the bounds count (issue #569) — the JSON text of
// the caller's document, a character an answer escapes at its own length, the
// guard's keys not at all.
func TestBlockBoundsCount(t *testing.T) {
	for _, c := range []struct {
		name string
		got  int
		want int
	}{
		{"no tags", blockJSONBytes([]string(nil)), 0},
		{"no metadata", blockJSONBytes(map[string]any{}), 0},
		{"tags", blockJSONBytes([]string{"ab", "ä"}), len(`["ab","ä"]`)},
		{"escaped in an answer", blockJSONBytes(map[string]any{"a": "<>&"}), len(`{"a":"<>&"}`)},
		{"nested", blockJSONBytes(map[string]any{"a": []any{1.5, nil, map[string]any{"b": true}}}), len(`{"a":[1.5,null,{"b":true}]}`)},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d bytes, want %d", c.name, c.got, c.want)
		}
	}
	guard := map[string]any{"guard_status": "clean", "a": "b"}
	if err := (BlockBounds{MetadataBytes: len(`{"a":"b"}`)}).check(blockHolds{}, blockHolds{nil, guard}); err != nil {
		t.Errorf("a document at the bound beside a guard key: %v", err)
	}
}

// TestCheckUpdateBounds: the stage's check of an update is the one the write
// makes — on what the update would leave, refusing only growth.
func TestCheckUpdateBounds(t *testing.T) {
	stored := &Block{Tags: []string{"12345", "1234"}, Metadata: map[string]any{"a": "12345", "b": "12345"}} // 16 and 25 bytes
	ctx := WithBlockBounds(context.Background(), BlockBounds{TagsBytes: 10, MetadataBytes: 20})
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
		{"a larger document", ctx, UpdateBlockData{Metadata: map[string]any{"a": "1234567890123456789"}}, "metadata"},
		{"neither named", ctx, UpdateBlockData{Title: new(string)}, ""},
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
