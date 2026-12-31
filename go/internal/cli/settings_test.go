package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The settings envelope cases (TestCheckSettingsEnvelope) moved to
// envelope_test.go when the two checkers became one (T03-13).

// toJSONValue decides the transport shape; the server normalizes the type.
// Literal scalars pass through, arbitrary text becomes a JSON string.
func TestToJSONValue(t *testing.T) {
	cases := map[string]string{
		"0.7":          `0.7`,
		"42":           `42`,
		"true":         `true`,
		`"quoted"`:     `"quoted"`,
		"qwen3.5:9b":   `"qwen3.5:9b"`,
		"45d":          `"45d"`,
		"hello world":  `"hello world"`,
		"[1,2]":        `"[1,2]"`, // arrays are not scalars — stringified, server 422s
		`{"a":1}`:      `"{\"a\":1}"`,
		"private,work": `"private,work"`,
	}
	for in, want := range cases {
		if got := string(toJSONValue(in)); got != want {
			t.Errorf("toJSONValue(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestRenderCell(t *testing.T) {
	if got := renderCell([]any{"private", "shared"}); got != "private,shared" {
		t.Errorf("slice cell = %q", got)
	}
	if got := renderCell(0.7); got != "0.7" {
		t.Errorf("float cell = %q", got)
	}
	if got := renderCell("(set via env)"); got != "(set via env)" {
		t.Errorf("string cell = %q", got)
	}
}

// Client.Do carries method, path, auth header and body to the REST surface
// and returns body + status untouched.
func TestClientDo(t *testing.T) {
	var gotMethod, gotPath, gotKey, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotKey = r.Method, r.URL.Path, r.Header.Get("X-Context-Key")
		buf := make([]byte, 256)
		n, _ := r.Body.Read(buf)
		gotBody = string(buf[:n])
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"success":false,"error":"validation: nope"}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL + "/", Key: "test-key", HTTPClient: srv.Client()}
	resp, status, err := c.Do(http.MethodPut, "/api/settings/rerank.blend_weight",
		map[string]any{"value": toJSONValue("1.5")})
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/settings/rerank.blend_weight" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotKey != "test-key" {
		t.Errorf("auth header = %q", gotKey)
	}
	if gotBody != `{"value":1.5}` {
		t.Errorf("body = %s", gotBody)
	}
	if status != http.StatusUnprocessableEntity {
		t.Errorf("status = %d", status)
	}
	// The 422 envelope must turn into a command error downstream.
	if err := checkEnvelope(resp, envelopeRequired); err == nil || !strings.Contains(err.Error(), "validation") {
		t.Errorf("envelope err = %v", err)
	}
}

// mcp.instructions (#315): --text picks one text raw for diff, and the table
// cell names the state instead of carrying the prose.
func TestInstructionsTextAndCell(t *testing.T) {
	v1 := shippedRow{ID: 1, Since: "v0.26.0", Text: "old wording"}
	v2 := shippedRow{ID: 2, Since: "v5.49.0", Text: "new wording"}
	own := settingRow{Key: "mcp.instructions", Value: "own\ntext", Instructions: &instructionsRow{
		State: "custom", Custom: true, Current: v2, Base: &v1, ChangedSinceBase: true, History: []shippedRow{v1, v2}}}
	for which, want := range map[string]string{"value": "own\ntext", "current": "new wording", "base": "old wording", "1": "old wording", "2": "new wording"} {
		if got, err := instructionsText(own, which); err != nil || got != want {
			t.Errorf("--text %s = %q, %v; want %q", which, got, err, want)
		}
	}
	if _, err := instructionsText(own, "3"); err == nil {
		t.Errorf("--text 3 (no such wording) did not fail")
	}
	if _, err := instructionsText(settingRow{Key: "rerank.enabled"}, "value"); err == nil {
		t.Errorf("--text on another key did not fail")
	}
	noBase := own
	noBase.Instructions = &instructionsRow{State: "custom", Custom: true, Current: v2, History: []shippedRow{v1, v2}}
	if _, err := instructionsText(noBase, "base"); err == nil {
		t.Errorf("--text base without a base did not fail")
	}

	if got := instructionsCell(own); got != "(own text, based on #1; ctx ships #2)" {
		t.Errorf("cell of a custom text with an older base = %q", got)
	}
	if got := instructionsCell(noBase); got != "(own text, 8 characters)" {
		t.Errorf("cell of a custom text = %q", got)
	}
	shipped := settingRow{Value: "new wording", Instructions: &instructionsRow{State: "shipped", Matches: 2, Current: v2}}
	if got := instructionsCell(shipped); got != "(shipped #2)" || strings.Contains(got, "\n") {
		t.Errorf("cell of the shipped wording = %q", got)
	}
	// off: the server sends nothing, whatever text is configured (#327 review)
	offShipped := shipped
	offShipped.Instructions = &instructionsRow{State: "off", Matches: 2, Current: v2}
	if got := instructionsCell(offShipped); got != "(off, sends nothing; shipped #2)" {
		t.Errorf("cell of the shipped wording while off = %q", got)
	}
	offOwn := noBase
	offOwn.Instructions = &instructionsRow{State: "off", Custom: true, Current: v2, History: []shippedRow{v1, v2}}
	if got := instructionsCell(offOwn); got != "(off, sends nothing; own text, 8 characters)" {
		t.Errorf("cell of a custom text while off = %q", got)
	}
}

// --scope names the row at another scope of the tenant on get, set and unset
// (#597). It goes out as one query value; an empty one goes out too, so the
// server refuses it instead of the command acting on the caller's own row.
func TestSettingsScopeFlag(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = strings.TrimSpace(r.Method + " " + r.RequestURI + " " + string(body))
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"get", "query.rate_limit_write"}, "GET /api/settings/query.rate_limit_write"},
		{[]string{"get", "query.rate_limit_write", "--scope", "acme:side"}, "GET /api/settings/query.rate_limit_write?scope=acme%3Aside"},
		{[]string{"set", "query.rate_limit_write", "50", "--scope", "a&b=c"}, `PUT /api/settings/query.rate_limit_write?scope=a%26b%3Dc {"value":50}`},
		{[]string{"unset", "archive.opt_out", "--scope=acme:side"}, "DELETE /api/settings/archive.opt_out?scope=acme%3Aside"},
		{[]string{"unset", "archive.opt_out", "--scope="}, "DELETE /api/settings/archive.opt_out?scope="},
		{[]string{"unset", "archive.opt_out"}, "DELETE /api/settings/archive.opt_out"},
		{[]string{"unset", "pool.llm_audit_min_sensitivity", "--confirm-sensitivity-downgrade"},
			"DELETE /api/settings/pool.llm_audit_min_sensitivity?confirm_sensitivity_downgrade=true"},
		{[]string{"unset", "pool.llm_audit_min_sensitivity", "--confirm-sensitivity-downgrade", "--scope", "acme:side"},
			"DELETE /api/settings/pool.llm_audit_min_sensitivity?confirm_sensitivity_downgrade=true&scope=acme%3Aside"},
		{[]string{"set", "pool.scope_sensitivity_floor", `{"acme:main":"internal"}`, "--confirm-sensitivity-downgrade"},
			`PUT /api/settings/pool.scope_sensitivity_floor {"confirm_sensitivity_downgrade":true,"value":"{\"acme:main\":\"internal\"}"}`},
	} {
		got = ""
		cmd := settingsCmd(func() (*Client, error) {
			return &Client{BaseURL: srv.URL, Key: "k", HTTPClient: srv.Client()}, nil
		})
		cmd.SetArgs(tc.args)
		if err := cmd.Execute(); err != nil || got != tc.want {
			t.Errorf("%q sent %q (%v), want %q", tc.args, got, err, tc.want)
		}
	}
}

// The table view of `settings get` lists the tenant's rows, the one in effect
// marked, a floor as JSON, and names the scope of a row that does not take
// effect.
func TestTenantRowLines(t *testing.T) {
	var s settingRow
	if err := json.Unmarshal([]byte(`{"key":"pool.scope_sensitivity_floor","tenant_rows":[
		{"scope":"acme:main","value":{},"in_effect":false},
		{"scope":"acme:side","value":{"acme:main":"credentials"},"in_effect":true}],
		"refused":{"scopes":["acme:x"],"settings_unread":false}}`), &s); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"  tenant rows (the strictest holds for the whole tenant; --scope addresses one):",
		"    acme:main = {}",
		`    acme:side = {"acme:main":"credentials"}  (in effect)`,
		"  refused:    the row at acme:x does not take effect; value and source are not what the settings hold",
	}
	if got := tenantRowLines(s); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := tenantRowLines(settingRow{Key: "rerank.enabled"}); got != nil {
		t.Errorf("a setting of the scope alone: %q", got)
	}
}
