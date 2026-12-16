package cli

import (
	"bytes"
	"strings"
	"testing"
)

// TestEmbedMigrationRegisterSendsThePrefixesAsGiven: `ctx admin
// embed-migration register` sends a prefix flag that was given, also an empty
// one (no prefix), and leaves out one that was not (NULL: ctx's built-in
// prefix). The text goes out byte for byte — a newline the shell put into it
// with $'…' stays a newline.
func TestEmbedMigrationRegisterSendsThePrefixesAsGiven(t *testing.T) {
	rs := newRecordedServer(t, func(map[string]any) string {
		return `{"success":true,"model":{"model_key":"m","family":"f","native_dims":1024,"stored_dims":1024,"matryoshka":false,"quantization":null,"notes":null,"query_prefix":null,"document_prefix":null,"registered_at":"2026-12-16T00:00:00Z"}}`
	})
	const card = "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: "
	base := []string{"admin", "embed-migration", "register", "harrier-oss-v1-0.6b", "--family", "harrier", "--native-dims", "1024", "--stored-dims", "1024"}
	for i, c := range []struct {
		args          []string
		query, doc    any // nil: the field is absent
		hasQ, hasDoc  bool
		wantDataExtra map[string]any
	}{
		{args: []string{"--query-prefix", card, "--document-prefix", ""}, query: card, doc: "", hasQ: true, hasDoc: true},
		{args: nil},
		{args: []string{"--document-prefix", ""}, doc: "", hasDoc: true},
		{args: []string{"--quantization", "Q8_0", "--matryoshka"}, wantDataExtra: map[string]any{"quantization": "Q8_0", "matryoshka": true}},
	} {
		args := append(append([]string{}, base...), c.args...)
		if _, stderr, err := runCLI(t, nil, args...); err != nil {
			t.Fatalf("ctx %v: %v (stderr %s)", args, err, stderr)
		}
		reqs := rs.requests()
		if len(reqs) != i+1 {
			t.Fatalf("ctx %v: %d requests in all, want %d", args, len(reqs), i+1)
		}
		if reqs[i]["action"] != "embed-migration-register" {
			t.Fatalf("action = %v", reqs[i]["action"])
		}
		data, _ := reqs[i]["data"].(map[string]any)
		if data["model_key"] != "harrier-oss-v1-0.6b" || data["family"] != "harrier" || data["native_dims"] != float64(1024) || data["stored_dims"] != float64(1024) {
			t.Errorf("ctx %v: data %v", args, data)
		}
		q, hasQ := data["query_prefix"]
		d, hasDoc := data["document_prefix"]
		if hasQ != c.hasQ || (c.hasQ && q != c.query) {
			t.Errorf("ctx %v: query_prefix = %q (present %v), want %q (present %v)", strings.Join(args, " "), q, hasQ, c.query, c.hasQ)
		}
		if hasDoc != c.hasDoc || (c.hasDoc && d != c.doc) {
			t.Errorf("ctx %v: document_prefix = %q (present %v), want %q (present %v)", strings.Join(args, " "), d, hasDoc, c.doc, c.hasDoc)
		}
		for k, v := range c.wantDataExtra {
			if data[k] != v {
				t.Errorf("ctx %v: %s = %v, want %v", args, k, data[k], v)
			}
		}
	}
}

// TestEmbedMigrationModelsShowsPrefixesQuoted: on a terminal the register is a
// table whose prefixes are Go-quoted, so a newline reads as \n and an empty
// prefix as "" — a prefix typed with a literal backslash-n shows as \\n.
func TestEmbedMigrationModelsShowsPrefixesQuoted(t *testing.T) {
	resp := []byte(`{"success":true,"models":[{"model_key":"harrier-oss-v1-0.6b","family":"harrier","native_dims":1024,"stored_dims":1024,` +
		`"query_prefix":"Q\nQuery: ","document_prefix":"","effective_query_prefix":"Q\nQuery: ","effective_document_prefix":"","used_by":["spark-embed:embed_next"]},` +
		`{"model_key":"qwen3-embedding-8b","family":"qwen3-embedding","native_dims":4096,"stored_dims":1024,"query_prefix":null,"document_prefix":null,` +
		`"effective_query_prefix":"Instruct: x\nContent: ","effective_document_prefix":"Instruct: y\nContent: ","used_by":[]}],` +
		`"unregistered_in_use":[{"model":"some-alias","used_by":["lonius-embed:embed"]}]}`)
	var out bytes.Buffer
	if err := renderEmbedModels(&out, resp); err != nil {
		t.Fatalf("render: %v", err)
	}
	got := out.String()
	for _, want := range []string{`"Q\nQuery: "`, `""`, "(built-in)", "some-alias", "lonius-embed:embed", "spark-embed:embed_next"} {
		if !strings.Contains(got, want) {
			t.Errorf("models output lacks %q:\n%s", want, got)
		}
	}
}

// TestEmbedMigrationQueryPrefixSendsTheValue: `query-prefix <model>
// --query-prefix P` sends P (also empty), `--builtin` sends null; giving both
// or neither is refused before a request.
func TestEmbedMigrationQueryPrefixSendsTheValue(t *testing.T) {
	rs := newRecordedServer(t, func(map[string]any) string {
		return `{"success":true,"model":{"model_key":"m","query_prefix":null}}`
	})
	for _, c := range []struct {
		args    []string
		present bool
		want    any
	}{
		{[]string{"--query-prefix", "Q> "}, true, "Q> "},
		{[]string{"--query-prefix", ""}, true, ""},
		{[]string{"--builtin"}, true, nil},
	} {
		n := len(rs.requests())
		args := append([]string{"admin", "embed-migration", "query-prefix", "m"}, c.args...)
		if _, stderr, err := runCLI(t, nil, args...); err != nil {
			t.Fatalf("ctx %v: %v (%s)", args, err, stderr)
		}
		reqs := rs.requests()
		if len(reqs) != n+1 || reqs[n]["action"] != "embed-migration-query-prefix" {
			t.Fatalf("ctx %v: requests %v", args, reqs)
		}
		data, _ := reqs[n]["data"].(map[string]any)
		v, ok := data["query_prefix"]
		if ok != c.present || v != c.want {
			t.Errorf("ctx %v: query_prefix = %#v (present %v), want %#v", args, v, ok, c.want)
		}
	}
	for _, args := range [][]string{{}, {"--builtin", "--query-prefix", "x"}} {
		n := len(rs.requests())
		if _, _, err := runCLI(t, nil, append([]string{"admin", "embed-migration", "query-prefix", "m"}, args...)...); err == nil || len(rs.requests()) != n {
			t.Errorf("ctx query-prefix %v: err = %v, requests sent %d, want a refusal before any request", args, err, len(rs.requests())-n)
		}
	}
}
