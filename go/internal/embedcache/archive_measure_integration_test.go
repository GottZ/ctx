//go:build integration

package embedcache_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
)

// TestMeasureEmbedArchiveRows measures what one embed call stores in the call
// archive (#680 layer 3, the projection of its bytes per day): per case one
// call through the production walk (EmbedChain, EmbedBatchOn) against a
// local backend that answers with an answer captured from the serving
// embedding model (CTX_EMBED_WIRE_DIR/embed-batch4.resp.json, an OpenAI-wire
// answer of four synthetic texts; the answer of one text is its frame with
// its first entry) and with that server's response headers, under the
// register row of the serving model (a 92-byte query prefix, no document
// prefix). The texts have the sizes of the production averages of December
// 2026 (prompt tokens × 4 bytes) and are cut from docs/operations.md, text
// of a natural language's compressibility. Skipped without the directory.
//
//	CTX_EMBED_WIRE_DIR=… go test -tags=integration ./internal/embedcache/ -run TestMeasureEmbedArchiveRows -count=1 -v
func TestMeasureEmbedArchiveRows(t *testing.T) {
	dir := os.Getenv("CTX_EMBED_WIRE_DIR")
	if dir == "" {
		t.Skip("CTX_EMBED_WIRE_DIR not set")
	}
	batch, err := os.ReadFile(filepath.Join(dir, "embed-batch4.resp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parts struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(batch, &parts); err != nil || len(parts.Data) != 4 {
		t.Fatalf("the captured answer: %v (%d entries, want 4)", err, len(parts.Data))
	}
	head, _, _ := bytes.Cut(batch, []byte(`"data":[`))
	single := append(append(append(append([]byte{}, head...), `"data":[`...), parts.Data[0]...), `]}`...)
	corpus, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "operations.md"))
	if err != nil {
		t.Fatal(err)
	}
	cut := func(off, n int) string { return string(corpus[off : off+n]) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input json.RawMessage `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		h := w.Header()
		h.Set("Server", "llama.cpp")
		h.Set("Access-Control-Allow-Origin", "")
		h.Set("X-Accel-Buffering", "no")
		h.Set("Content-Type", "application/json; charset=utf-8")
		h.Set("Keep-Alive", "timeout=5, max=100")
		if bytes.HasPrefix(bytes.TrimSpace(req.Input), []byte("[")) {
			_, _ = w.Write(batch)
			return
		}
		_, _ = w.Write(single)
	}))
	defer srv.Close()

	f := newEmbArchFix(t)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := embedcache.Admission{Admitter: d, Class: dispatch.ClassBackground}
	qp := "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: "
	dp := ""
	row := backends.Backend{ID: "m", Name: "spark-embed", Host: srv.URL, Protocol: backends.ProtocolOpenAI,
		ProviderClass: backends.ProviderLlamaCpp, Scope: backends.GlobalScope,
		ModelMap:      map[string]backends.ModelSpec{"default": {Model: "harrier-oss-v1-0.6b"}},
		EmbedProfiles: backends.EmbedProfiles{"harrier-oss-v1-0.6b": {QueryPrefix: &qp, DocumentPrefix: &dp, NativeDims: 1024, StoredDims: 1024}}}

	id := f.blocks["ea-a1"]
	measure := func(name string, side embed.Prefix, texts []string) {
		t.Helper()
		ids := make([]string, len(texts))
		for i := range ids {
			ids[i] = id
		}
		site := callarchive.Site{Sensitivity: "internal", Scopes: []string{"ea-a1"}, BlockIDs: []string{id},
			Inputs: embed.ArchiveInputs{Side: side.Name(), Texts: texts, BlockIDs: ids}}
		if side == embed.PrefixQuery {
			site.Inputs = embed.ArchiveInputs{Side: side.Name(), Texts: texts}
		}
		ctx, callID := callarchive.WithSite(context.Background(), "embed-backfill", site)
		if len(texts) == 1 {
			if _, _, _, _, err := embedcache.EmbedChain(ctx, nil, []backends.Backend{row}, backends.RoleEmbed, texts[0], side, nil, adm); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		} else {
			leases, runCtxs := heldEmbedUnits(t, srv.URL, len(texts))
			if _, _, err := embedcache.EmbedBatchOn(ctx, &row, backends.RoleEmbed, texts, side, nil, leases, runCtxs); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		f.settle(t)
		var reqRaw, respRaw, reqZ, respZ, inZ, hdr, reqHdr, stored int
		if err := f.pool.QueryRow(context.Background(), `SELECT request_bytes, response_bytes, octet_length(request_z), octet_length(response_z),
		    coalesce(octet_length(inputs_z),0), coalesce(octet_length(headers::text),0), coalesce(octet_length(request_headers::text),0), stored_bytes
		  FROM context_call_archive WHERE call_id = $1`, callID).Scan(&reqRaw, &respRaw, &reqZ, &respZ, &inZ, &hdr, &reqHdr, &stored); err != nil {
			t.Fatalf("%s: the row: %v", name, err)
		}
		t.Logf("%s: request %d → %d B, answer %d → %d B, inputs %d B, headers %d + %d B | stored_bytes %d",
			name, reqRaw, reqZ, respRaw, respZ, inZ, reqHdr, hdr, stored)
	}
	measure("query text, 21 tokens (dream-keyword-embed's mean)", embed.PrefixQuery, []string{"Schwellenwert"})
	measure("query text, 33 tokens (query-embed's mean)", embed.PrefixQuery, []string{"wie lange hält das Archiv seine Zeilen und wer liest sie"})
	measure("document, 1 261 tokens (embed-backfill's median)", embed.PrefixDocument, []string{cut(20000, 5044)})
	measure("document, 2 554 tokens (embed-backfill's mean)", embed.PrefixDocument, []string{cut(40000, 10216)})
	measure("document, 1 786 tokens (embed-migrate's mean)", embed.PrefixDocument, []string{cut(60000, 7144)})
	measure("a list of four documents of the mean", embed.PrefixDocument, []string{cut(80000, 10216), cut(100000, 10216), cut(120000, 10216), cut(140000, 10216)})
}
