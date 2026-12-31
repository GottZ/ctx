// The MCP `query` tool takes `sensitivity`, the least level its question is
// handled at. ctx works the level out itself (pool.default_query_sensitivity
// of the caller's tenant, credentials for a text in which the detector finds
// one), and the field only raises it: what counts is the higher of the two.
//
// The tool delegates to the REAL query handler here. The pool holds an embed
// and a translate backend of each trust, the least trusted first in the chain,
// so the one that gets the question is the lowest it was allowed to go to. The
// broken database pool ends the request behind the embed wire.
// mcp_query_sensitivity_integration_test.go has the stages after it.
//
// The probes that call the handler decode a raw JSON argument object, which
// drops a field the tool does not have: the RED state. Over the wire a tool
// without the field refuses the call.
//
//	go test -short ./internal/handler/ -run TestMCPQuerySensitivity -count=1 -v
package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
)

// mqsTiers are the levels in ascending order, each with the least trusted
// backend that takes it. The tests compute what they expect from the position
// in this list, not from backends.MaxSensitivity.
var mqsTiers = []struct {
	level string
	trust backends.Trust
}{
	{"public", backends.TrustPublic},
	{"internal", backends.TrustNonPersonal},
	{"personal", backends.TrustNoCredentials},
	{"credentials", backends.TrustFull},
}

// mqsWire records which backend got which call.
type mqsWire struct {
	mu  sync.Mutex
	got []string // "<trust> <path>"
}

func (w *mqsWire) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.got
	w.got = nil
	return out
}

// mqsPool seeds one backend of each trust for embed and translate, the less
// trusted the earlier in the chain.
func mqsPool(t *testing.T) (*backends.Pool, *mqsWire) {
	t.Helper()
	wire := &mqsWire{}
	vec := strings.TrimSuffix(strings.Repeat("0,2,", 512), ",")
	rows := make([]backends.Backend, len(mqsTiers))
	for i, tier := range mqsTiers {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wire.mu.Lock()
			wire.got = append(wire.got, string(tier.trust)+" "+r.URL.Path)
			wire.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/embed" {
				_, _ = fmt.Fprintf(w, `{"embeddings":[[%s]]}`, vec)
				return
			}
			_, _ = fmt.Fprint(w, `{"message":{"role":"assistant","content":"what is the status of the database"},"eval_count":1,"prompt_eval_count":1}`)
		}))
		t.Cleanup(srv.Close)
		rows[i] = backends.Backend{
			ID: string(tier.trust), Name: string(tier.trust), Host: srv.URL, Protocol: backends.ProtocolOllama, Model: "m",
			Trust: tier.trust, Enabled: true, Priority: len(mqsTiers) - i, Roles: []string{backends.RoleEmbed, backends.RoleTranslate},
		}
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	return bpool, wire
}

// TestMCPQuerySensitivityOnlyRaises: every default, every value of the field
// and a question with and without a credential in its text. The question goes
// to the backends of the highest of the three, for the translation and for the
// embedding. The rows without the field are the behaviour before it existed.
// The default is the tenant's, above a _global value of public: a request on
// /api/query may lower its question that far, the field may not.
func TestMCPQuerySensitivityOnlyRaises(t *testing.T) {
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	const (
		plain = "wie ist der status der datenbank"
		// The line ctx_checkpoint puts into the excerpt of a long message
		// whose left-out middle holds a credential (0.21.7).
		marked = plain + "\n… password=left-out-of-this-excerpt …\n" + plain
	)
	fields := []struct {
		json string
		rank int // in mqsTiers; -1: the field asks for nothing
	}{
		{``, -1}, {`,"sensitivity":""`, -1},
		{`,"sensitivity":"public"`, 0}, {`,"sensitivity":"internal"`, 1},
		{`,"sensitivity":"personal"`, 2}, {`,"sensitivity":"credentials"`, 3},
	}
	bpool, wire := mqsPool(t)
	for def, tier := range mqsTiers {
		st := &countingStore{}
		st.cfg.Store(qlConfig(t, "public", tier.level))
		h := NewQueryHandler(brokenPool(t), st, bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
		tool := mcpQueryHandler(MCPConfig{QueryHandler: http.HandlerFunc(h.HandleQuery)})
		for _, field := range fields {
			for _, text := range []struct {
				name, question string
				rank           int
			}{{"plain", plain, -1}, {"with_a_credential", marked, 3}} {
				t.Run(fmt.Sprintf("default_%s%s/%s", tier.level, field.json, text.name), func(t *testing.T) {
					in := typeFilterArgs[queryInput](t, `{"question":"q","synthesize":false`+field.json+`}`)
					in.Question = text.question
					wire.take()
					if _, _, err := tool(typeFilterCtx(), nil, in); err != nil {
						t.Fatalf("query tool: transport error %v", err)
					}
					trust := string(mqsTiers[max(def, field.rank, text.rank)].trust)
					want := trust + " /api/chat, " + trust + " /api/embed"
					if got := strings.Join(wire.take(), ", "); got != want {
						t.Errorf("the question went to %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// TestMCPQuerySensitivityUnknownValueIsRefused: a value that is not one of the
// four levels is an error that names them, before anything runs: neither
// ignored nor read as some level.
func TestMCPQuerySensitivityUnknownValueIsRefused(t *testing.T) {
	for _, value := range []string{"secret", "Credentials", " personal", "full-trust", "3"} {
		t.Run(value, func(t *testing.T) {
			rec := &recordingQueryDelegate{}
			res, _, err := mcpQueryHandler(MCPConfig{QueryHandler: rec})(typeFilterCtx(), nil,
				typeFilterArgs[queryInput](t, fmt.Sprintf(`{"question":"q","sensitivity":%q}`, value)))
			if err != nil {
				t.Fatalf("query tool: transport error %v", err)
			}
			text := mcpTextOf(res)
			if !res.IsError {
				t.Errorf("IsError=false (%s), want a refusal", text)
			}
			for _, tier := range mqsTiers {
				if !strings.Contains(text, tier.level) {
					t.Errorf("text %q does not name the level %s", text, tier.level)
				}
			}
			if env, ok := res.StructuredContent.(mcpErrorEnvelope); !ok || env.Code != "invalid_sensitivity" {
				t.Errorf("structured content = %#v, want the invalid_sensitivity code", res.StructuredContent)
			}
			if rec.body != nil {
				t.Errorf("the query ran all the same: %s", rec.body)
			}
		})
	}
}

// TestMCPQuerySensitivityLeavesTheDelegatedBody: the level does not travel as
// /api/query's own `sensitivity`, which replaces the default in either
// direction. The body is the one of a call without the field.
func TestMCPQuerySensitivityLeavesTheDelegatedBody(t *testing.T) {
	const want = `{"limit":5,"query":"q"}`
	for _, raw := range []string{`{"question":"q"}`, `{"question":"q","sensitivity":"public"}`, `{"question":"q","sensitivity":"credentials"}`} {
		if body := delegatedQueryBody(t, MCPConfig{}, raw); string(body) != want {
			t.Errorf("%s: delegated body = %s, want %s", raw, body, want)
		}
	}
}

// TestMCPQuerySensitivityBesideARefusedDefault: where a settings row on the
// default does not take effect, a question counts as credentials (issue #750).
// A lower field neither lowers that nor hides why. With credentials in the
// field the row is not the reason: the question would stay there without it.
func TestMCPQuerySensitivityBesideARefusedDefault(t *testing.T) {
	refused, _ := config.Build([]config.Override{{Key: defaultQuerySensKey, Refused: true}}, nil)
	srv, hits := fakeEmbedServer(t)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{
		ID: "e", Name: "e", Host: srv.URL, Protocol: backends.ProtocolOllama, Model: "m",
		Trust: backends.TrustNoCredentials, Enabled: true, Priority: 1, Roles: []string{backends.RoleEmbed},
	}})
	h := NewQueryHandler(brokenPool(t), config.NewStore(refused), bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
	for field, saysWhy := range map[string]bool{``: true, `,"sensitivity":"public"`: true, `,"sensitivity":"credentials"`: false} {
		res, _, err := mcpQueryHandler(MCPConfig{QueryHandler: http.HandlerFunc(h.HandleQuery)})(typeFilterCtx(), nil,
			typeFilterArgs[queryInput](t, `{"question":"alpha bravo","synthesize":false`+field+`}`))
		if err != nil {
			t.Fatalf("query tool: transport error %v", err)
		}
		if env, ok := res.StructuredContent.(mcpErrorEnvelope); !ok || env.Code != "no_eligible_backend" ||
			strings.Contains(mcpTextOf(res), "a settings row on "+defaultQuerySensKey+" does not take effect") != saysWhy {
			t.Errorf("field %q: answer %q (%#v), want no_eligible_backend, the row as the reason: %v", field, mcpTextOf(res), res.StructuredContent, saysWhy)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("embed hits = %d, want 0", n)
	}
}

// TestMCPQuerySensitivityOverTheWire runs the field through the SDK layer a
// client talks to: tools/list offers it as an optional string, a call that
// carries it is raised, and an unknown value answers the code.
func TestMCPQuerySensitivityOverTheWire(t *testing.T) {
	var list struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]struct {
						Type any `json:"type"`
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
		if tool.Name != "query" {
			continue
		}
		if got := tool.InputSchema.Properties["sensitivity"].Type; got != "string" || slices.Contains(tool.InputSchema.Required, "sensitivity") {
			t.Errorf("sensitivity: type %v, required %v; want an optional string", got, tool.InputSchema.Required)
		}
	}

	bpool, wire := mqsPool(t)
	st := &countingStore{}
	cfg := snapshotTestConfig()
	cfg.Pool.DefaultQuerySensitivity = backends.SensInternal
	st.cfg.Store(cfg)
	h := NewQueryHandler(brokenPool(t), st, bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
	call := func(sensitivity string) string {
		return string(mcpWireCall(t, MCPConfig{QueryHandler: http.HandlerFunc(h.HandleQuery)},
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"query","arguments":{"question":"alpha bravo","synthesize":false,"sensitivity":"`+sensitivity+`"}}}`))
	}
	for value, want := range map[string]string{
		"public": "non-personal /api/embed", "personal": "no-credentials /api/embed", "credentials": "full-trust /api/embed",
	} {
		call(value)
		if got := strings.Join(wire.take(), ", "); got != want {
			t.Errorf("%s: the question went to %q, want %q", value, got, want)
		}
	}
	if answer := call("secret"); !strings.Contains(answer, `"code":"invalid_sensitivity"`) || len(wire.take()) != 0 {
		t.Errorf("answer to an unknown value: %s, want the invalid_sensitivity code and no call", answer)
	}
}
