//go:build integration

// The call archive (#680, layer 4) on the translation of a /v1 recording:
// the call is the recording's consumer's — its row names the consumer's
// scopes (every scope of its tenant for a consumer without a tenant scope),
// is grouped with the recording and keeps the builder's inputs —, and a
// consumer that does not record its requests leaves no row, whether the
// call site knows it (Consumer.Records) or only the insert reads it.
//
//	go test -tags=integration ./internal/llm/ -run TestArchiveRecordingTranslate -count=1 -v
package llm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
)

func TestArchiveRecordingTranslateIsTheConsumers(t *testing.T) {
	f := newArchFix(t)
	p := *f.pol.Load()
	p.Pipelines = map[string]bool{llm.RecordingTranslatePipeline: true}
	f.pol.Store(&p)
	ctx := context.Background()
	consumer := func(label string, records bool) string {
		c, _, _, err := store.CreateConsumerWithKey(ctx, f.pool, store.ModelConsumerSpec{TenantID: f.a, Label: label, RecordBodies: records},
			nil, store.AuditStamp{})
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	recording, quiet := consumer("translate-rec", true), consumer("translate-quiet", false)
	answer := `{"choices":[{"index":0,"message":{"role":"assistant","content":"## Rendering"},"finish_reason":"stop"}]}`
	b := newWireBackend(t, func(*http.Request) []byte { return []byte(answer) }, nil)
	pool := seedPool(backends.Backend{ID: "tr", Name: "tr", Host: b.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Locality: "local", Enabled: true, Roles: []string{backends.RoleChat}, NumCtx: 100000})
	in := llm.RecordingTranslateInput{Address: "request/messages/0", Kind: "text", Role: "user", Text: "Bonjour, une question.",
		Chunk: 0, Chunks: 1, Language: "de"}
	translate := func(k callarchive.Consumer, recID string) {
		t.Helper()
		call := llm.RecordingTranslateCall{DB: f.pool, Pool: pool, WindowFallback: 0, Admission: integrationAdmission(t),
			Consumer: k, RecordingID: recID}
		if _, err := llm.TranslateRecordingBlock(ctx, call, in); err != nil {
			t.Fatalf("TranslateRecordingBlock: %v", err)
		}
	}
	recID := callarchive.NewID()
	translate(callarchive.Consumer{ID: recording, Records: true}, recID)
	f.settle(t)
	rows := f.rows(t, llm.RecordingTranslatePipeline)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	r := rows[0]
	received, sent := b.last(t)
	if !bytes.Equal(r.req, received) || !bytes.Equal(r.resp, sent) {
		t.Errorf("the row is not the wire:\n req %s\n got %s", r.req, received)
	}
	if !slices.Equal(r.scopes, []string{"al-a1", "al-a2"}) || len(r.blockIDs) != 0 {
		t.Errorf("scopes %v block_ids %v, want every scope of the consumer's tenant and no block", r.scopes, r.blockIDs)
	}
	var group string
	if err := f.pool.QueryRow(ctx, `SELECT group_id::text FROM context_call_archive WHERE call_id = $1::uuid`, r.callID).Scan(&group); err != nil || group != recID {
		t.Errorf("group_id %q (err %v), want the recording's id %q", group, err, recID)
	}
	var got llm.RecordingTranslateInput
	if err := json.Unmarshal(r.inputs, &got); err != nil || got != in {
		t.Errorf("inputs %s (err %v), want the builder's input %+v", r.inputs, err, in)
	}
	if len(r.nonces) != 1 || !bytes.Contains(r.req, []byte(r.nonces[0])) {
		t.Errorf("nonces %v, want the one the prompt carries", r.nonces)
	}
	if r.callID == "" || f.llmlogCallID(t, llm.RecordingTranslatePipeline) != r.callID {
		t.Errorf("call_id %q is not the llmlog row's", r.callID)
	}

	// Not recording at the call site (also where the consumer's row says
	// on); not recording at the insert.
	translate(callarchive.Consumer{ID: quiet}, callarchive.NewID())
	translate(callarchive.Consumer{ID: recording}, callarchive.NewID())
	translate(callarchive.Consumer{ID: quiet, Records: true}, callarchive.NewID())
	f.settle(t)
	if n := len(f.rows(t, llm.RecordingTranslatePipeline)); n != 1 {
		t.Errorf("a consumer that does not record: %d rows in all, want 1", n)
	}
	if s := f.rec.Stats(); s.SkippedConsumer != 3 {
		t.Errorf("stats %+v, want three skipped_consumer (two at the call site, one at the insert)", s)
	}
}
