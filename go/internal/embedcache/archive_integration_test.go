//go:build integration

// The call archive (#680 layer 3) on the two embed wires: an embed call whose
// site set a call context (callarchive.WithSite) leaves one row per wire
// attempt whose request is the body the backend received and whose answer
// is the body it sent, byte for byte — also from a backend that echoes the
// key it got into its answer and a response header (the archive blanks
// nothing) —, whose inputs and attempt render the request again, and which
// names the scopes and ids of the blocks it embedded. Both walks are held to
// it: EmbedChain (one text) and EmbedBatchOn (a list under units acquired
// before the call, whose run contexts never saw the call context).
//
// External test package: internal/callarchive/record → store → embedcache.
//
//	go test -tags=integration ./internal/embedcache/ -run TestArchiveEmbed -count=1 -v
package embedcache_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// embArchFix is a database with two tenants (A listed, B not), blocks of
// both, and an installed recorder.
type embArchFix struct {
	pool *pgxpool.Pool
	rec  *record.Recorder
	a    string
	// blocks by scope: ea-a1, ea-a2 belong to A, eb-b1 to B.
	blocks map[string]string
}

func newEmbArchFix(t *testing.T) *embArchFix {
	t.Helper()
	ctx := context.Background()
	f := &embArchFix{pool: testdb.SetupTestDB(t), blocks: map[string]string{}}
	tenant := func(slug string, scopes ...string) string {
		tn, err := store.CreateTenant(ctx, f.pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scopes {
			if _, err := store.AssignTenantScope(ctx, f.pool, tn.ID, s, nil); err != nil {
				t.Fatal(err)
			}
			b, err := store.UpsertBlock(ctx, f.pool, "learnings", "Block of "+s, "Text of the block in "+s+".", nil, nil, s, true,
				store.SensitivityWrite{Value: backends.SensInternal}, "")
			if err != nil {
				t.Fatal(err)
			}
			f.blocks[s] = b.ID
		}
		return tn.ID
	}
	f.a = tenant("arch-emb-a", "ea-a1", "ea-a2")
	tenant("arch-emb-b", "eb-b1")
	pol := record.Policy{Record: true, Tenants: map[string]bool{f.a: true},
		Pipelines:      map[string]bool{"embed-backfill": true, "query-embed": true},
		MaxSensitivity: string(backends.SensCredentials), MaxBytes: 1 << 30, PipelineShare: 1}
	f.rec = record.New(record.Options{Pool: f.pool, Version: "test", Policy: func() record.Policy { return pol }})
	record.Install(f.rec)
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	return f
}

func (f *embArchFix) settle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := f.rec.Settle(ctx); err != nil {
		t.Fatal(err)
	}
}

type embArchRow struct {
	callID, wire, path, backend, model, sensitivity string
	attempt                                         *int16
	scopes, blockIDs                                []string
	req, resp, inputs                               []byte
	decode                                          map[string]any
	reqHeaders                                      []map[string]any
	headers                                         map[string]any
	complete                                        bool
}

func (f *embArchFix) rows(t *testing.T, pipeline string) []embArchRow {
	t.Helper()
	rs, err := f.pool.Query(context.Background(), `SELECT call_id::text, coalesce(wire,''), coalesce(path,''), coalesce(backend_name,''),
	    coalesce(model,''), coalesce(sensitivity,''), attempt, scopes, coalesce(block_ids::text[], '{}'), request_z, response_z, inputs_z,
	    coalesce(decode, '{}'::jsonb), coalesce(request_headers, '[]'::jsonb), coalesce(headers, '{}'::jsonb), response_complete
	  FROM context_call_archive WHERE pipeline = $1 ORDER BY created_at, id`, pipeline)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []embArchRow
	for rs.Next() {
		var r embArchRow
		var reqZ, respZ, inZ []byte
		if err := rs.Scan(&r.callID, &r.wire, &r.path, &r.backend, &r.model, &r.sensitivity, &r.attempt, &r.scopes, &r.blockIDs,
			&reqZ, &respZ, &inZ, &r.decode, &r.reqHeaders, &r.headers, &r.complete); err != nil {
			t.Fatal(err)
		}
		r.req, r.resp, r.inputs = unzstd(t, reqZ), unzstd(t, respZ), unzstd(t, inZ)
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func unzstd(t *testing.T, b []byte) []byte {
	t.Helper()
	if b == nil {
		return nil
	}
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

// echoEmbed is an embed backend of one wire that answers every input with a
// vector and echoes the Authorization it got into its answer and into the
// response header X-Echo-Key; it keeps what it received and what it sent.
type echoEmbed struct {
	srv            *httptest.Server
	mu             sync.Mutex
	received, sent [][]byte
}

func newEchoEmbed(t *testing.T) *echoEmbed {
	t.Helper()
	e := &echoEmbed{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Input json.RawMessage `json:"input"`
		}
		_ = json.Unmarshal(raw, &req)
		n := 1
		var list []string
		if json.Unmarshal(req.Input, &list) == nil {
			n = len(list)
		}
		vec := make([]float64, embed.TargetDims)
		for i := range vec {
			vec[i] = float64(i%7) - 3.25
		}
		key := r.Header.Get("Authorization")
		var answer map[string]any
		if r.URL.Path == "/v1/embeddings" {
			data := make([]map[string]any, n)
			for i := range data {
				data[i] = map[string]any{"index": i, "object": "embedding", "embedding": vec}
			}
			answer = map[string]any{"object": "list", "data": data, "usage": map[string]int{"prompt_tokens": 7 * n}, "echo": key}
		} else {
			vecs := make([][]float64, n)
			for i := range vecs {
				vecs[i] = vec
			}
			answer = map[string]any{"embeddings": vecs, "prompt_eval_count": 7 * n, "echo": key}
		}
		out, _ := json.Marshal(answer)
		e.mu.Lock()
		e.received, e.sent = append(e.received, raw), append(e.sent, out)
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Echo-Key", key)
		_, _ = w.Write(out)
		// The end of an answer without a length comes in a write of its own;
		// here it always comes after the reader has the answer.
		w.(http.Flusher).Flush()
		time.Sleep(5 * time.Millisecond)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *echoEmbed) last(t *testing.T) (received, sent []byte) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.received) == 0 {
		t.Fatal("the backend got no call")
	}
	return e.received[len(e.received)-1], e.sent[len(e.sent)-1]
}

// renderEmbedBody renders an internal embed request from a row's inputs,
// its model and its attempt's options, as Embed (one text: the bare-string
// body, encoding/json) and EmbedBatch (a list: encoding/json without HTML
// escaping, truncate:false on the ollama wire) build it.
func renderEmbedBody(t *testing.T, wire, model string, decode map[string]any, in embed.ArchiveInputs) []byte {
	t.Helper()
	prefix, _ := decode["prefix"].(string)
	texts := make([]string, len(in.Texts))
	for i, s := range in.Texts {
		texts[i] = prefix + s
	}
	var input any = texts
	if len(texts) == 1 {
		input = texts[0]
	}
	type opts struct {
		NumCtx int `json:"num_ctx,omitempty"`
	}
	var body any
	switch wire {
	case "ollama-embed":
		req := struct {
			Model    string `json:"model"`
			Input    any    `json:"input"`
			Truncate *bool  `json:"truncate,omitempty"`
			Options  *opts  `json:"options,omitempty"`
		}{Model: model, Input: input}
		if len(texts) > 1 {
			req.Truncate = new(bool)
		}
		if n, _ := decode["num_ctx"].(float64); n > 0 {
			req.Options = &opts{NumCtx: int(n)}
		}
		body = req
	case "openai-embed":
		body = struct {
			Model string `json:"model"`
			Input any    `json:"input"`
		}{Model: model, Input: input}
	default:
		t.Fatalf("wire %q", wire)
	}
	if len(texts) == 1 {
		out, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// heldEmbedUnits are n background leases on url's origin, acquired without
// a call context — as a backfill round acquires its units before its
// transaction.
func heldEmbedUnits(t *testing.T, url string, n int) ([]*dispatch.Lease, []context.Context) {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	o, err := dispatch.NormalizeOrigin(url)
	if err != nil {
		t.Fatal(err)
	}
	d.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{o: {Slots: n}}})
	var ls []*dispatch.Lease
	var rcs []context.Context
	for range n {
		l, rc, err := d.TryAcquire(context.Background(), dispatch.Request{Target: dispatch.Target{Origin: url}, Class: dispatch.ClassBackground, Role: "embed"})
		if err != nil {
			t.Fatalf("unit: %v", err)
		}
		ls, rcs = append(ls, l), append(rcs, rc)
	}
	t.Cleanup(func() {
		for _, l := range ls {
			l.Release()
		}
	})
	return ls, rcs
}

// TestArchiveEmbedWiresAreByteEqual is acceptance 2 of #680 for the two embed
// wires, against a backend that echoes its key: per wire, one text through
// EmbedChain and a list of two through EmbedBatchOn.
func TestArchiveEmbedWiresAreByteEqual(t *testing.T) {
	const key = "sk-embed-archive-0123456789abcdef"
	f := newEmbArchFix(t)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := embedcache.Admission{Admitter: d, Class: dispatch.ClassBackground}
	strp := func(s string) *string { return &s }
	reg := backends.EmbedProfiles{"m-emb": {QueryPrefix: strp("Q> "), DocumentPrefix: strp("D> "), NativeDims: embed.TargetDims}}

	for _, c := range []struct {
		wire, path string
		protocol   backends.Protocol
	}{
		{"ollama-embed", "/api/embed", backends.ProtocolOllama},
		{"openai-embed", "/v1/embeddings", backends.ProtocolOpenAI},
	} {
		t.Run(c.wire, func(t *testing.T) {
			e := newEchoEmbed(t)
			row := backends.Backend{ID: c.wire, Name: "row-" + c.wire, Host: e.srv.URL, Protocol: c.protocol, APIKey: key,
				ProviderClass: backends.ProviderGeneric, Scope: backends.GlobalScope, NumCtx: 4096,
				ModelMap: map[string]backends.ModelSpec{"default": {Model: "m-emb"}}, EmbedProfiles: reg}
			check := func(t *testing.T, r embArchRow, scopes, ids []string, texts []string) {
				t.Helper()
				received, sent := e.last(t)
				if r.wire != c.wire || r.path != c.path || r.backend != row.Name || r.model != "m-emb" || r.attempt == nil || *r.attempt != 0 {
					t.Errorf("row wire %q path %q backend %q model %q attempt %v", r.wire, r.path, r.backend, r.model, r.attempt)
				}
				if !bytes.Equal(r.req, received) {
					t.Errorf("request_z is not the body the backend received:\n got %s\nwant %s", r.req, received)
				}
				if !bytes.Equal(r.resp, sent) || !r.complete {
					t.Errorf("response_z is not the body the backend sent (complete %v):\n got %.200s\nwant %.200s", r.complete, r.resp, sent)
				}
				if !strings.Contains(string(r.resp), key) {
					t.Error("the answer that echoes the key does not hold it")
				}
				if vs, _ := r.headers["X-Echo-Key"].([]any); len(vs) != 1 || vs[0] != "Bearer "+key {
					t.Errorf("response header X-Echo-Key = %v, want the key", r.headers["X-Echo-Key"])
				}
				var sentKey string
				for _, rq := range r.reqHeaders {
					hs, _ := rq["headers"].([]any)
					for _, h := range hs {
						if p, _ := h.([]any); len(p) == 2 && strings.EqualFold(p[0].(string), "authorization") {
							sentKey, _ = p[1].(string)
						}
					}
				}
				if sentKey != "Bearer "+key {
					t.Errorf("request header Authorization = %q in the row, want the key", sentKey)
				}
				if !slices.Equal(r.scopes, scopes) || !slices.Equal(r.blockIDs, ids) || r.sensitivity != string(backends.SensInternal) {
					t.Errorf("scopes %v block_ids %v sensitivity %q, want %v %v internal", r.scopes, r.blockIDs, r.sensitivity, scopes, ids)
				}
				var in embed.ArchiveInputs
				if err := json.Unmarshal(r.inputs, &in); err != nil {
					t.Fatalf("inputs %s: %v", r.inputs, err)
				}
				if in.Side != "document" || !slices.Equal(in.Texts, texts) {
					t.Errorf("inputs %+v, want the document side and the texts %q", in, texts)
				}
				if got := renderEmbedBody(t, r.wire, r.model, r.decode, in); !bytes.Equal(got, received) {
					t.Errorf("the inputs and the attempt do not render the request again:\n got %s\nwant %s", got, received)
				}
				if r.decode["prefix"] != "D> " || r.decode["provider_class"] != string(backends.ProviderGeneric) || r.decode["target_dims"] != float64(embed.TargetDims) {
					t.Errorf("decode %v", r.decode)
				}
			}

			t.Run("one_text_through_the_chain", func(t *testing.T) {
				id := f.blocks["ea-a1"]
				text := "Block of ea-a1\n\nText of the block in ea-a1."
				ctx, callID := callarchive.WithSite(context.Background(), "embed-backfill", callarchive.Site{
					Sensitivity: string(backends.SensInternal), Scopes: []string{"ea-a1"}, BlockIDs: []string{id},
					Inputs: embed.ArchiveInputs{Side: "document", Texts: []string{text}, BlockIDs: []string{id}},
				})
				before := len(f.rows(t, "embed-backfill"))
				if _, _, _, wired, err := embedcache.EmbedChain(ctx, nil, []backends.Backend{row}, backends.RoleEmbed, text, embed.PrefixDocument, nil, adm); err != nil || !wired {
					t.Fatalf("EmbedChain: wired %v err %v", wired, err)
				}
				f.settle(t)
				rows := f.rows(t, "embed-backfill")
				if len(rows) != before+1 {
					t.Fatalf("%d rows, want %d", len(rows), before+1)
				}
				if rows[len(rows)-1].callID != callID {
					t.Errorf("call_id %q, want the site's %q", rows[len(rows)-1].callID, callID)
				}
				check(t, rows[len(rows)-1], []string{"ea-a1"}, []string{id}, []string{text})
			})

			t.Run("a_list_under_units_acquired_before", func(t *testing.T) {
				ids := []string{f.blocks["ea-a1"], f.blocks["ea-a2"]}
				texts := []string{"first <text> & more", "second text"}
				ctx, _ := callarchive.WithSite(context.Background(), "embed-backfill", callarchive.Site{
					Sensitivity: string(backends.SensInternal), Scopes: []string{"ea-a1", "ea-a2"}, BlockIDs: ids,
					Inputs: embed.ArchiveInputs{Side: "document", Texts: texts, BlockIDs: ids},
				})
				leases, runCtxs := heldEmbedUnits(t, e.srv.URL, 2)
				before := len(f.rows(t, "embed-backfill"))
				if _, att, err := embedcache.EmbedBatchOn(ctx, &row, backends.RoleEmbed, texts, embed.PrefixDocument, nil, leases, runCtxs); err != nil {
					t.Fatalf("EmbedBatchOn: %v (%+v)", err, att)
				}
				f.settle(t)
				rows := f.rows(t, "embed-backfill")
				if len(rows) != before+1 {
					t.Fatalf("%d rows, want %d — the list's units ran on contexts without the call", len(rows), before+1)
				}
				want := slices.Clone(ids)
				slices.Sort(want)
				check(t, rows[len(rows)-1], []string{"ea-a1", "ea-a2"}, want, texts)
			})
		})
	}
}

// TestArchiveEmbedRowsFollowTheirBlocksAndCaller is the tenant rule of the
// embed calls: a document embed is its blocks' (a block of the tenant that
// does not record keeps the call out, also next to a block of one that
// does); a query embed is its caller's — the home scope its scope and its
// anchor, no block —, and without an owner it writes nothing. The backend
// is called every time.
func TestArchiveEmbedRowsFollowTheirBlocksAndCaller(t *testing.T) {
	f := newEmbArchFix(t)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	adm := embedcache.Admission{Admitter: d, Class: dispatch.ClassInteractive}
	e := newEchoEmbed(t)
	row := backends.Backend{ID: "r", Name: "r", Host: e.srv.URL, Protocol: backends.ProtocolOpenAI,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
	embedOnce := func(ctx context.Context, text string, side embed.Prefix) {
		t.Helper()
		if _, _, _, wired, err := embedcache.EmbedChain(ctx, nil, []backends.Backend{row}, backends.RoleEmbed, text, side, nil, adm); err != nil || !wired {
			t.Fatalf("EmbedChain: wired %v err %v", wired, err)
		}
		f.settle(t)
	}
	docSite := func(scopes ...string) callarchive.Site {
		ids := make([]string, len(scopes))
		for i, s := range scopes {
			ids[i] = f.blocks[s]
		}
		return callarchive.Site{Sensitivity: "internal", Scopes: scopes, BlockIDs: ids,
			Inputs: embed.ArchiveInputs{Side: "document", Texts: []string{"t"}, BlockIDs: ids}}
	}

	ctx, _ := callarchive.WithSite(context.Background(), "embed-backfill", docSite("eb-b1"))
	embedOnce(ctx, "t", embed.PrefixDocument)
	ctx, _ = callarchive.WithSite(context.Background(), "embed-backfill", docSite("ea-a1", "eb-b1"))
	embedOnce(ctx, "t", embed.PrefixDocument)
	if n := len(f.rows(t, "embed-backfill")); n != 0 {
		t.Fatalf("%d rows for blocks of a tenant that does not record, want 0", n)
	}

	querySite := callarchive.Site{Sensitivity: "personal", Caller: "key-a", ForCaller: true,
		Inputs: embed.ArchiveInputs{Side: "query", Texts: []string{"which port?"}}}
	ctx, noOwner := callarchive.WithSite(context.Background(), "query-embed", querySite)
	if noOwner != "" || callarchive.CallFrom(ctx) != nil {
		t.Errorf("the caller's text without an owner got a call context (%q)", noOwner)
	}
	embedOnce(ctx, "which port?", embed.PrefixQuery)
	owned := callarchive.WithOwner(context.Background(), callarchive.Owner{Tenant: f.a, HomeScope: "ea-a2"})
	ctx, callID := callarchive.WithSite(owned, "query-embed", querySite)
	embedOnce(ctx, "which port?", embed.PrefixQuery)
	rows := f.rows(t, "query-embed")
	if len(rows) != 1 || rows[0].callID != callID {
		t.Fatalf("%d query-embed rows (%+v), want the owned call's only", len(rows), rows)
	}
	if r := rows[0]; !slices.Equal(r.scopes, []string{"ea-a2"}) || len(r.blockIDs) != 0 || r.sensitivity != "personal" {
		t.Errorf("query-embed row scopes %v blocks %v sensitivity %q, want the caller's home scope, no block", r.scopes, r.blockIDs, r.sensitivity)
	}
	if e.calls() != 4 {
		t.Errorf("%d backend calls, want 4 — recording must not change a call", e.calls())
	}
}

func (e *echoEmbed) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.received)
}
