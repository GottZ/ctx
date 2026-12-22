package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/cli"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
)

// TestBlockBoundDefaultsFitTheCLI holds the derivation of the two defaults of
// issue #569 (config.WritesConfig). The ctx CLI reads 10 MiB of an answer
// (internal/cli maxResponseSize) and cuts the rest, so a block whose tags or metadata pass it makes an
// answer the CLI cannot parse, for every reader of its scope. At the bounds,
// with every byte one of the three an answer escapes to six, the CLI still
// reads
//
//   - the largest page of compact rows (store.SearchMaxLimit), each carrying
//     its tags whole — and 32 KiB is the largest binary size that holds it;
//   - one block whole, its tags, metadata and content at their caps.
func TestBlockBoundDefaultsFitTheCLI(t *testing.T) {
	const worst = "<" // one byte of the bound, six of the answer
	bounds := config.Defaults().Writes
	id := "01a29c1c-bab1-77ad-ba05-601b1536c418"
	now := time.Date(2026, 12, 22, 4, 53, 53, 123456789, time.UTC)
	// tagsOf is a list of tags of store.MaxTagBytes that takes n bytes as JSON.
	tagsOf := func(n int) []string {
		var tags []string
		for n -= 2; n > 4; n -= store.MaxTagBytes + 3 {
			tags = append(tags, strings.Repeat(worst, min(store.MaxTagBytes, n-3)))
		}
		return tags
	}
	name := strings.Repeat(worst, 50) // a scope's and a type's column width
	page := func(tagBytes int) any {
		rows := make([]store.BlockPreview, store.SearchMaxLimit)
		for i := range rows {
			rows[i] = store.BlockPreview{ID: id, Category: strings.Repeat(worst, 100), Tags: tagsOf(tagBytes),
				Title: strings.Repeat(worst, 500), ContentPreview: strings.Repeat(worst, 200), ContentLength: store.MaxBlockContentBytes,
				Scope: name, Sensitivity: "credentials", TypeName: name, LifecycleState: "canonical", TypeSource: "manual",
				Untrusted: true, UntrustedOrigin: name, UpdatedAt: now, CreatedAt: now}
		}
		return map[string]any{"success": true, "results": rows, "count": len(rows)}
	}
	whole := map[string]any{"success": true, "block": store.Block{ID: id, Category: strings.Repeat(worst, 100),
		Title: strings.Repeat(worst, 500), Content: strings.Repeat(worst, store.MaxBlockContentBytes),
		Tags: tagsOf(bounds.BlockTagsMaxBytes), Metadata: map[string]any{"a": strings.Repeat(worst, bounds.BlockMetadataMaxBytes)},
		Scope: name, TypeName: name, CreatedAt: now, UpdatedAt: now}}

	for _, c := range []struct {
		what   string
		answer any
		fits   bool
	}{
		{"a page of rows at the tag bound", page(bounds.BlockTagsMaxBytes), true},
		{"a page of rows at twice the tag bound", page(2 * bounds.BlockTagsMaxBytes), false},
		{"a block at every cap", whole, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(c.answer) // as handler.writeJSON encodes it
		}))
		body, err := cli.NewClient(cli.Config{BaseURL: srv.URL, Key: "k"}).Post("search", map[string]any{})
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		if json.Valid(body) != c.fits {
			t.Errorf("%s: the CLI read %d bytes of the answer, parsable %v, want %v", c.what, len(body), !c.fits, c.fits)
		}
		t.Logf("%s: %d bytes read", c.what, len(body))
	}
}
