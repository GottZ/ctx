//go:build integration

// The call archive (#680 layer 3) on the query path's embed calls. The
// question's embed (query-embed) acts for the caller: its row names the
// caller's home scope and no block, is attributed to the caller's key, and
// its inputs are the question on the query side. The read path's embed
// backfill (embed-backfill) embeds a block, not the caller's text: its row
// names the block's scope and id and no caller, also when the block is a
// foreign tenant's that the caller reads through a grant — and while that
// tenant does not record, its block's embed writes no row. A question the
// cache answers makes no wire call and no row.
//
//	go test -tags=integration ./internal/handler/ -run TestQueryArchivesItsEmbedCalls -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
)

func TestQueryArchivesItsEmbedCalls(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	ctx := context.Background()
	f, backend := bfsSetup(t), ownfNewRecorder(t)
	granted := ownfGrantedCaller(t, f)
	var foreign string
	if err := f.pool.QueryRow(ctx, `SELECT tenant_id::text FROM context_tenant_scopes WHERE scope = $1`, bfsForeignScope).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	callerKey := AuthResultFromContext(granted).ApiKeyID

	pol := record.Policy{Record: true, Tenants: map[string]bool{store.DefaultTenantID: true},
		Pipelines:      map[string]bool{"query-embed": true, "embed-backfill": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	rec := record.New(record.Options{Pool: f.pool, Version: "test", Policy: func() record.Policy { return pol }})
	record.Install(rec)
	callarchive.SetEnabled(func() bool { return pol.Record })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	query := func() {
		t.Helper()
		ownfQuery(t, f, backend, granted, nil, true)
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := rec.Settle(sctx); err != nil {
			t.Fatal(err)
		}
		if err := llmlog.Settle(sctx, f.pool); err != nil {
			t.Fatal(err)
		}
	}
	type row struct {
		pipeline, callID, caller string
		scopes, blocks           []string
		inputs                   embed.ArchiveInputs
	}
	rows := func() []row {
		t.Helper()
		rs, err := f.pool.Query(ctx, `SELECT a.pipeline, a.call_id::text, coalesce(l.api_key_id::text, ''), a.scopes,
		    coalesce(a.block_ids::text[], '{}'), a.inputs_z
		  FROM context_call_archive a LEFT JOIN context_llm_log l ON l.metadata->>'call_id' = a.call_id::text
		 WHERE a.pipeline IN ('query-embed', 'embed-backfill') ORDER BY a.created_at, a.id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			var inZ []byte
			if err := rs.Scan(&r.pipeline, &r.callID, &r.caller, &r.scopes, &r.blocks, &inZ); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(qaeUnz(t, inZ), &r.inputs); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	idOf := func(title string) string {
		t.Helper()
		var id string
		if err := f.pool.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1`, title).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Only the caller's tenant records: the question's embed is the
	// caller's; the caller's own pending block is embedded under its scope;
	// the foreign tenant's block is embedded too, and writes no row.
	f.write(t, f.callerCtx, bfsCallerTitle)
	f.write(t, f.foreignCtx, bfsForeignTitle)
	query()
	if !f.embedded(t, bfsCallerTitle) || !f.embedded(t, bfsForeignTitle) {
		t.Fatal("premise: the read path's backfill embeds both blocks")
	}
	got := rows()
	var qe, bf []row
	for _, r := range got {
		if r.pipeline == "query-embed" {
			qe = append(qe, r)
		} else {
			bf = append(bf, r)
		}
	}
	if len(qe) != 1 || !slices.Equal(qe[0].scopes, []string{"private"}) || len(qe[0].blocks) != 0 || qe[0].caller != callerKey {
		t.Fatalf("query-embed rows %+v, want one of the caller's home scope, no block, the caller's key", qe)
	}
	if in := qe[0].inputs; in.Side != "query" || len(in.Texts) != 1 || in.Texts[0] != bw2GoldenQuery {
		t.Errorf("query-embed inputs %+v, want the question on the query side", in)
	}
	callerBlock := idOf(bfsCallerTitle)
	if len(bf) != 1 || !slices.Equal(bf[0].scopes, []string{"private"}) || !slices.Equal(bf[0].blocks, []string{callerBlock}) || bf[0].caller != "" {
		t.Fatalf("embed-backfill rows %+v, want the caller's block alone, under its scope, no caller", bf)
	}
	if in := bf[0].inputs; in.Side != "document" || !slices.Equal(in.BlockIDs, []string{callerBlock}) || len(in.Texts) != 1 {
		t.Errorf("embed-backfill inputs %+v", in)
	}

	// Both tenants record: a new foreign block's embed names the foreign
	// scope and the block — not the caller's home scope —, and the same
	// question again is a cache hit: no wire call, no row.
	pol.Tenants = map[string]bool{store.DefaultTenantID: true, foreign: true}
	f.write(t, f.foreignCtx, bfsForeignNewer)
	query()
	got = rows()
	newer := idOf(bfsForeignNewer)
	last := got[len(qe)+len(bf):]
	if len(last) != 1 || last[0].pipeline != "embed-backfill" || !slices.Equal(last[0].scopes, []string{bfsForeignScope}) ||
		!slices.Equal(last[0].blocks, []string{newer}) {
		t.Fatalf("rows of the second query %+v, want one embed-backfill row of the foreign block under its scope alone", last)
	}
}

func qaeUnz(t *testing.T, b []byte) []byte {
	t.Helper()
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	out, err := dec.DecodeAll(b, nil)
	if err != nil {
		t.Fatalf("zstd: %v", err)
	}
	return out
}
