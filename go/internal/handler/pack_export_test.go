package handler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/GottZ/ctx/internal/packexport"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
)

// A key in the shape the credentials detector knows.
const packUnitSecret = "AKIAIOSFODNN7EXAMPLE and aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"

// TestPackExportDetectorReadsEveryText holds the detector to every text of a
// block and of a link that travels, not to the content alone: a secret in the
// title, a tag or the metadata leaves with the pack as one in the content
// would.
func TestPackExportDetectorReadsEveryText(t *testing.T) {
	now := pgtype.Timestamptz{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true}
	meta, _ := json.Marshal(map[string]string{"note": packUnitSecret})
	local, _ := json.Marshal(map[string]any{"sensitivity_audit": map[string]string{"note": packUnitSecret}})
	clean := store.PackExportBlock{
		ID: "0b0e7a52-0000-4000-8000-000000000001", Category: "c", Title: "t", Content: "text",
		Type: "note", Sensitivity: "public", CreatedAt: now, UpdatedAt: now, Metadata: []byte(`{}`),
	}
	with := func(change func(*store.PackExportBlock)) store.PackExportBlock {
		row := clean
		change(&row)
		return row
	}
	blocks := map[string]store.PackExportBlock{
		"content":  with(func(r *store.PackExportBlock) { r.Content = packUnitSecret }),
		"title":    with(func(r *store.PackExportBlock) { r.Title = packUnitSecret }),
		"category": with(func(r *store.PackExportBlock) { r.Category = packUnitSecret }),
		"tag":      with(func(r *store.PackExportBlock) { r.Tags = []string{"a", packUnitSecret} }),
		"metadata": with(func(r *store.PackExportBlock) { r.Metadata = meta }),
	}
	for name, row := range blocks {
		block, refusal := packExportBlock(row, true)
		if block != nil || refusal == nil || refusal.Code != packexport.CodeDetectorHit {
			t.Errorf("secret in the %s: block %v, refusal %+v, want a detector refusal", name, block != nil, refusal)
		}
		if refusal != nil && strings.Contains(refusal.Detail, "AKIA") {
			t.Errorf("secret in the %s: the refusal repeats the secret: %q", name, refusal.Detail)
		}
		if block, refusal := packExportBlock(row, false); block == nil || refusal != nil {
			t.Errorf("secret in the %s under a ceiling of credentials: refusal %+v, want the block", name, refusal)
		}
	}
	if block, refusal := packExportBlock(clean, true); block == nil || refusal != nil {
		t.Errorf("a block without a secret: refusal %+v", refusal)
	}
	// A key that stays on the instance is not read: it does not travel.
	if block, refusal := packExportBlock(with(func(r *store.PackExportBlock) { r.Metadata = local }), true); block == nil || refusal != nil {
		t.Errorf("a secret under a key that stays here: refusal %+v, want the block without that key", refusal)
	} else if strings.Contains(string(block.Metadata), "AKIA") {
		t.Errorf("the metadata that travels holds the key that stays: %s", block.Metadata)
	}

	rationale := packUnitSecret
	links := map[string]*packfmt.Link{
		"rationale": {Rationale: &rationale},
		"metadata":  {Metadata: meta},
	}
	for name, link := range links {
		if packLinkSecret(link, true) == "" {
			t.Errorf("secret in a link's %s: no finding", name)
		}
		if got := packLinkSecret(link, false); got != "" {
			t.Errorf("secret in a link's %s under a ceiling of credentials: %q", name, got)
		}
	}
	if got := packLinkSecret(&packfmt.Link{}, true); got != "" {
		t.Errorf("a link without text: %q", got)
	}
}
