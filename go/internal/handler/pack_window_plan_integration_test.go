//go:build integration

// The byte-window contract: begin accepts the
// client's planned window count as an optional `windows` field and validates
// ceil(blocks/window_size) <= windows <= blocks, storing it as windows_total.
// Without the field today's block-count plan stays.
//
//	begin_windows_three_of_100   windows=3 for 100 blocks is accepted, three
//	                             windows are delivered, finish answers complete
//	begin_windows_below_ceil     windows < ceil(blocks/window_size) => 422
//	begin_windows_above_blocks   windows > blocks => 422
package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/packfmt"
)

func TestPackImportHonoursWindowPlan_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)

	// 100 blocks, window_size 100: ceil(100/100) = 1, so windows=3 is a legal
	// client plan (the client needs three byte-bounded windows for 0x01-laden
	// blocks) and every window carries at most 100 blocks.
	blocks := make([]pblock, 0, 100)
	for i := 1; i <= 100; i++ {
		blocks = append(blocks, pblock{
			id: fmt.Sprintf("b%03d", i), category: "reference",
			title: fmt.Sprintf("Block %03d", i), body: "body",
		})
	}
	scope, key := h.scopeFor(t, "winplan")
	p := makePack("winplan", 1, blocks)
	man := p.man.(packfmt.Manifest)

	t.Run("begin_windows_three_of_100", func(t *testing.T) {
		code, begin := h.begin(key, p.man, scope, "internal", false, map[string]any{"windows": 3})
		if code != http.StatusOK {
			t.Fatalf("begin windows=3: code=%d resp=%v, want 200", code, begin)
		}
		if got := begin["windows"]; got != float64(3) {
			t.Fatalf("begin answered windows=%v, want 3", got)
		}
		uuid, _ := begin["pack_uuid"].(string)
		if uuid == "" {
			t.Fatalf("begin answered no pack_uuid: %v", begin)
		}
		bounds := [][2]int{{0, 34}, {34, 67}, {67, 100}}
		for idx, b := range bounds {
			list := make([]map[string]string, 0, b[1]-b[0])
			for _, e := range man.Blocks[b[0]:b[1]] {
				list = append(list, map[string]string{"file": e.File, "content": p.files[e.File]})
			}
			code, resp := h.post(key, "pack/import/window", map[string]any{
				"pack_uuid": uuid, "window": idx, "blocks": list,
			})
			if code != http.StatusOK {
				t.Fatalf("window %d: code=%d resp=%v", idx, code, resp)
			}
		}
		code, fin := h.post(key, "pack/import/finish", map[string]any{"pack_uuid": uuid})
		if code != http.StatusOK || fin["state"] != "complete" {
			t.Fatalf("finish: code=%d resp=%v, want 200 complete", code, fin)
		}
		if got := fin["windows_total"]; got != float64(3) {
			t.Fatalf("finish windows_total=%v, want 3", got)
		}
	})

	t.Run("begin_windows_below_ceil", func(t *testing.T) {
		// batch_max_items 2 with 5 blocks: ceil(5/2) = 3, a plan of 2 is too
		// small for the server's block cap.
		h.cfg.cfg.Writes.BatchMaxItems = 2
		defer func() { h.cfg.cfg.Writes.BatchMaxItems = 100 }()
		scope2, key2 := h.scopeFor(t, "winceil")
		p2 := makePack("winceil", 1, []pblock{
			{id: "a", category: "reference", title: "A", body: "a"},
			{id: "b", category: "reference", title: "B", body: "b"},
			{id: "c", category: "reference", title: "C", body: "c"},
			{id: "d", category: "reference", title: "D", body: "d"},
			{id: "e", category: "reference", title: "E", body: "e"},
		})
		code, resp := h.begin(key2, p2.man, scope2, "internal", false, map[string]any{"windows": 2})
		if code != http.StatusUnprocessableEntity || resp["code"] != "pack_invalid" {
			t.Fatalf("windows below ceil: code=%d resp=%v, want 422 pack_invalid", code, resp)
		}
	})

	t.Run("begin_windows_above_blocks", func(t *testing.T) {
		scope3, key3 := h.scopeFor(t, "winabove")
		p3 := makePack("winabove", 1, []pblock{
			{id: "a", category: "reference", title: "A", body: "a"},
			{id: "b", category: "reference", title: "B", body: "b"},
		})
		code, resp := h.begin(key3, p3.man, scope3, "internal", false, map[string]any{"windows": 3})
		if code != http.StatusUnprocessableEntity || resp["code"] != "pack_invalid" {
			t.Fatalf("windows above blocks: code=%d resp=%v, want 422 pack_invalid", code, resp)
		}
	})
}

// TestPackImportWindowPlanAbsentKeepsBlockCount pins that a begin without the
// optional windows field still plans ceil(blocks/window_size).
func TestPackImportWindowPlanAbsentKeepsBlockCount(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	scope, key := h.scopeFor(t, "winabsent")
	p := makePack("winabsent", 1, []pblock{
		{id: "a", category: "reference", title: "A", body: "a"},
		{id: "b", category: "reference", title: "B", body: "b"},
	})
	code, begin := h.begin(key, p.man, scope, "internal", true, nil)
	if code != http.StatusOK || begin["windows"] != float64(1) {
		t.Fatalf("begin without windows: code=%d resp=%v, want 200 windows=1", code, begin)
	}
	// Guard against a silent test fixture failure (the probe is only useful
	// when the manifest is actually accepted).
	if raw, _ := json.Marshal(begin); !strings.Contains(string(raw), `"windows":1`) {
		t.Fatalf("begin answer %s does not carry windows=1", raw)
	}
}
