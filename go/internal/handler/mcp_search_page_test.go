package handler

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// TestFitSearchBudget: rows fit until the next would cross the budget; the
// first row always fits, and a block is never split.
func TestFitSearchBudget(t *testing.T) {
	for _, c := range []struct {
		name  string
		sizes []int
		want  int
	}{
		{"empty", nil, 0},
		{"all fit", []int{10, 20, 30}, 3},
		{"exactly the budget", []int{50, 50}, 2},
		{"one byte over", []int{50, 51}, 1},
		{"oversized first row alone", []int{500, 1}, 1},
		{"oversized later row ends the page", []int{10, 500, 1}, 1},
	} {
		if got := fitSearchBudget(c.sizes, 100); got != c.want {
			t.Errorf("%s: fit = %d, want %d", c.name, got, c.want)
		}
	}
	if mcpSearchRowsBudget < 50*1024 {
		t.Errorf("budget %d is below the write gate's content cap (50 KiB): a gated block would not fit a page alone", mcpSearchRowsBudget)
	}
	// The budget measures what the caller receives: content, metadata, escaping.
	row := store.BlockPreview{ID: "a", Content: "<&>", Metadata: map[string]any{"k": strings.Repeat("m", 100)}}
	want, _ := json.Marshal(row)
	if got := serializedSizes([]store.BlockPreview{row}); got[0] != len(want) || got[0] < 100+3*6 {
		t.Errorf("serialized size = %v, want the marshaled row (%d bytes)", got, len(want))
	}
}

func previewIDsOf(rows []store.BlockPreview) []string {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids
}

// TestRenderMCPSearchForms pins the two answer forms without a database.
func TestRenderMCPSearchForms(t *testing.T) {
	when := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	rows := []store.BlockPreview{
		{ID: "a", Title: "A", Content: strings.Repeat("a", 40*1024), UpdatedAt: when},
		{ID: "b", Title: "B", Content: strings.Repeat("b", 40*1024), UpdatedAt: when.Add(-time.Second)},
	}
	next := &store.SearchCursor{UpdatedAt: when.Add(-time.Second), ID: "b"}

	t.Run("legacy_without_signals_is_the_array_alone", func(t *testing.T) {
		res, answered := renderMCPSearch(searchInput{Limit: 10}, searchPage{Rows: rows, Limit: 10})
		if len(answered) != 2 {
			t.Errorf("answered rows = %v, want both rows of the page", previewIDsOf(answered))
		}
		want, _ := json.MarshalIndent(rows, "", "  ")
		if len(res.Content) != 1 || mcpTextOf(res) != string(want) || res.StructuredContent != nil || res.Meta != nil {
			t.Errorf("legacy answer = %d blocks, structured %#v, meta %#v; want the array alone", len(res.Content), res.StructuredContent, res.Meta)
		}
	})

	t.Run("legacy_signals_ride_beside_the_array", func(t *testing.T) {
		res, _ := renderMCPSearch(searchInput{Limit: 200}, searchPage{Rows: rows, Limit: 50, NextAfter: next})
		want, _ := json.MarshalIndent(rows, "", "  ")
		if mcpTextOf(res) != string(want) {
			t.Error("legacy text changed")
		}
		sig, ok := res.Meta[mcpSearchPageMetaKey].(mcpSearchSignals)
		if !ok || sig.Limit != 50 || sig.RequestedLimit != 200 || sig.NextAfter != next || res.StructuredContent != nil {
			t.Errorf("meta = %#v, structured %#v; want _meta with limit 50, requested_limit 200 and the cursor, no structuredContent", res.Meta, res.StructuredContent)
		}
	})

	// #342: the text is all a model is sure to see, so a search that left types
	// out says so there, with hits and without. The text is then the page object:
	// a second text block would leave no JSON to a client that joins the blocks.
	t.Run("the_text_says_which_types_were_not_searched", func(t *testing.T) {
		leftOut := []string{"checkpoint", "insight"}
		for name, tc := range map[string]struct {
			in   searchInput
			rows []store.BlockPreview
			meta bool // the names also ride in _meta, as since v5.103.85
		}{
			"no hit":               {searchInput{Query: "q"}, []store.BlockPreview{}, true},
			"no hit, nil rows":     {searchInput{Query: "q"}, nil, true},
			"hits":                 {searchInput{Query: "q"}, rows, false},
			"no hit, with content": {searchInput{Query: "q", IncludeContent: true}, []store.BlockPreview{}, false},
			"hits, with content":   {searchInput{Query: "q", IncludeContent: true}, rows[:1], false},
		} {
			res, answered := renderMCPSearch(tc.in, searchPage{Rows: tc.rows, Limit: 10, TypesLeftOut: leftOut})
			var got struct {
				Limit        int                  `json:"limit"`
				TypesLeftOut []string             `json:"types_left_out"`
				Note         string               `json:"note"`
				Results      []store.BlockPreview `json:"results"`
			}
			if err := json.Unmarshal([]byte(mcpTextOf(res)), &got); err != nil || len(res.Content) != 1 {
				t.Errorf("%s: %d text blocks, %v: %.80s; want one JSON object", name, len(res.Content), err, mcpTextOf(res))
				continue
			}
			if !reflect.DeepEqual(got.TypesLeftOut, leftOut) || got.Note != mcpSearchLeftOutNote || got.Limit != 10 {
				t.Errorf("%s: types_left_out %v, note %q, limit %d", name, got.TypesLeftOut, got.Note, got.Limit)
			}
			// null would not be a list of rows to a client (ctx_checkpoint refuses it).
			if got.Results == nil || len(got.Results) != len(tc.rows) || len(answered) != len(tc.rows) {
				t.Errorf("%s: results %v, answered %d; want the %d rows, never null", name, got.Results, len(answered), len(tc.rows))
			}
			// Before the rows: a client that cuts a long answer keeps it.
			if text := mcpTextOf(res); strings.Index(text, `"note"`) > strings.Index(text, `"results"`) {
				t.Errorf("%s: the note stands behind the rows", name)
			}
			sig, ok := res.Meta[mcpSearchPageMetaKey].(mcpSearchSignals)
			if ok != tc.meta || (ok && !reflect.DeepEqual(sig.TypesLeftOut, leftOut)) {
				t.Errorf("%s: _meta %#v, want the names there: %t", name, res.Meta, tc.meta)
			}
		}
	})

	// A lowered limit still rides in _meta next to hits, where it did before.
	t.Run("a_lowered_limit_stays_in_meta", func(t *testing.T) {
		res, _ := renderMCPSearch(searchInput{Query: "q", Limit: 200}, searchPage{Rows: rows, Limit: 50, TypesLeftOut: []string{"insight"}})
		var got mcpSearchAnswer
		if err := json.Unmarshal([]byte(mcpTextOf(res)), &got); err != nil || got.RequestedLimit != 200 {
			t.Errorf("text: %v, requested_limit %d, want 200", err, got.RequestedLimit)
		}
		if sig, ok := res.Meta[mcpSearchPageMetaKey].(mcpSearchSignals); !ok || sig.Limit != 50 || sig.RequestedLimit != 200 {
			t.Errorf("_meta = %#v, want limit 50 and requested_limit 200", res.Meta)
		}
	})

	// Nothing left out: the array of before, byte for byte, and no note.
	t.Run("nothing_left_out_says_nothing", func(t *testing.T) {
		res, _ := renderMCPSearch(searchInput{Query: "q"}, searchPage{Rows: []store.BlockPreview{}, Limit: 10})
		if mcpTextOf(res) != "[]" || res.Meta != nil {
			t.Errorf("empty array answer = %q, meta %#v; want [] alone", mcpTextOf(res), res.Meta)
		}
		res, _ = renderMCPSearch(searchInput{Query: "q", IncludeContent: true}, searchPage{Rows: rows[:1], Limit: 10})
		if strings.Contains(mcpTextOf(res), `"note"`) || strings.Contains(mcpTextOf(res), "types_left_out") {
			t.Errorf("page object with nothing left out: %.120s", mcpTextOf(res))
		}
	})

	t.Run("content_budget_ends_the_browse_page_at_a_row", func(t *testing.T) {
		res, answered := renderMCPSearch(searchInput{IncludeContent: true}, searchPage{Rows: rows, Limit: 10})
		// The rows it returns are the rows the answer carries — what the read
		// record books (#345), not the page the core handed in.
		if len(answered) != 1 || answered[0].ID != "a" {
			t.Errorf("answered rows = %v, want the one row the page carries (a)", previewIDsOf(answered))
		}
		var got struct {
			NextAfter *store.SearchCursor `json:"next_after"`
			Truncated bool                `json:"truncated"`
			Results   []store.BlockPreview `json:"results"`
		}
		if err := json.Unmarshal([]byte(mcpTextOf(res)), &got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(got.Results) != 1 || !got.Truncated || got.NextAfter == nil || got.NextAfter.ID != "a" {
			t.Errorf("page = %d rows, truncated %t, next_after %v; want 1, true, after row a", len(got.Results), got.Truncated, got.NextAfter)
		}
		if res.StructuredContent != nil || res.Meta != nil {
			t.Error("the page object carries its signals in the text; no structuredContent")
		}
		if !strings.HasPrefix(mcpTextOf(res), "{\n  \"next_after\"") {
			t.Errorf("the cursor must lead the object (survives a client cutting a long answer): %.60s", mcpTextOf(res))
		}
	})

	t.Run("content_budget_on_a_query_has_no_cursor", func(t *testing.T) {
		res, _ := renderMCPSearch(searchInput{Query: "q", IncludeContent: true}, searchPage{Rows: rows, Limit: 10})
		var got mcpSearchAnswer
		if err := json.Unmarshal([]byte(mcpTextOf(res)), &got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(got.Results) != 1 || !got.Truncated || got.NextAfter != nil {
			t.Errorf("query page = %d rows, truncated %t, next_after %v; want 1, true, none", len(got.Results), got.Truncated, got.NextAfter)
		}
	})
}

// TestMCPSearchSchemaAdvertisesPaging reads tools/list over the real transport:
// `after` is an optional object whose two fields are optional (so `{}` is a
// valid first page), include_content an optional boolean, and the limit names
// its cap.
func TestMCPSearchSchemaAdvertisesPaging(t *testing.T) {
	var list struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				InputSchema struct {
					Properties map[string]struct {
						Type        any            `json:"type"`
						Description string         `json:"description"`
						Properties  map[string]any `json:"properties"`
						Required    []string       `json:"required"`
					} `json:"properties"`
					Required []string `json:"required"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mcpWireCall(t, MCPConfig{}, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), &list); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	for _, tool := range list.Result.Tools {
		if tool.Name != "search" {
			continue
		}
		props := tool.InputSchema.Properties
		after, ok := props["after"]
		if !ok || len(after.Required) != 0 || after.Properties["after_updated"] == nil || after.Properties["after_id"] == nil {
			t.Errorf("after = %+v; want an object with optional after_updated and after_id", after)
		}
		if ic, ok := props["include_content"]; !ok || ic.Type != "boolean" {
			t.Errorf("include_content = %+v; want an optional boolean", ic)
		}
		if !strings.Contains(props["limit"].Description, "max 50") || !strings.Contains(tool.Description, "50") {
			t.Errorf("the cap is not named: limit %q, tool %q", props["limit"].Description, tool.Description)
		}
		if !reflect.DeepEqual(tool.InputSchema.Required, []string(nil)) {
			t.Errorf("required = %v, want none", tool.InputSchema.Required)
		}
		return
	}
	t.Fatal("tools/list has no search tool")
}
