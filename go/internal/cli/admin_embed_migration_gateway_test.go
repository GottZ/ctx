package cli

import (
	"strings"
	"testing"
)

// TestEmbedMigrationConfirmSendsTheGatewayConsumersStatement: `confirm
// --confirm-gateway-consumers` sends confirm_gateway_consumers; without the
// flag the body carries no data, so the server refuses while an embedding
// alias on a moved role is in use.
func TestEmbedMigrationConfirmSendsTheGatewayConsumersStatement(t *testing.T) {
	rs := newRecordedServer(t, func(map[string]any) string {
		return `{"success":true,"id":"m","from_model":"a","to_model":"b","visibility_loss":0,"post_watermark_pending":0,"sweep_cleared":0,"memos_copied":0,"flipped_backends":[],"gateway_aliases":[]}`
	})
	for i, c := range []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"--confirm-gateway-consumers"}, true},
	} {
		args := append([]string{"admin", "embed-migration", "confirm"}, c.args...)
		if _, stderr, err := runCLI(t, nil, args...); err != nil {
			t.Fatalf("ctx %v: %v (%s)", args, err, stderr)
		}
		req := rs.requests()[i]
		data, _ := req["data"].(map[string]any)
		if got := data["confirm_gateway_consumers"] == true; got != c.want {
			t.Errorf("ctx %v: confirm_gateway_consumers sent = %v (body %v), want %v", strings.Join(args, " "), got, req, c.want)
		}
	}
}

// TestGatewayAliasesAreListed: the lines name alias, scope, role, state and
// each consumer with its calls.
func TestGatewayAliasesAreListed(t *testing.T) {
	var b strings.Builder
	printGatewayAliases(&b, []gatewayAliasView{
		{Scope: "_global", Alias: "embed", Role: "embed", Enabled: true, Calls30d: 5508, Consumers: []struct {
			Label      string `json:"label"`
			Calls30d   int64  `json:"calls_30d"`
			LastCallAt string `json:"last_call_at"`
		}{{"damien", 5505, "2026-12-16T13:00:00Z"}, {"other-ctx", 3, "2026-12-14T09:00:00Z"}}},
		{Scope: "_global", Alias: "embed-old", Role: "embed", Enabled: false},
	})
	for _, want := range []string{"gateway alias embed (_global, role embed, enabled): damien 5505 (last call in the hour of 2026-12-16T13:00:00Z), other-ctx 3 (last call in the hour of 2026-12-14T09:00:00Z)",
		"gateway alias embed-old (_global, role embed, disabled): no calls in 30 days"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, b.String())
		}
	}
}

// TestEmbedMigrationConfirmSendsTheTenantRowsStatement: `confirm
// --confirm-tenant-embed-rows` sends confirm_tenant_embed_rows (review
// finding M3), beside the gateway statement when both are given.
func TestEmbedMigrationConfirmSendsTheTenantRowsStatement(t *testing.T) {
	rs := newRecordedServer(t, func(map[string]any) string {
		return `{"success":true,"id":"m","flipped_backends":[],"gateway_aliases":[],"tenant_embed_rows":["t-row@acme (embed → \"old\")"]}`
	})
	if _, stderr, err := runCLI(t, nil, "admin", "embed-migration", "confirm", "--confirm-tenant-embed-rows", "--confirm-gateway-consumers"); err != nil {
		t.Fatalf("confirm: %v (%s)", err, stderr)
	}
	data, _ := rs.requests()[0]["data"].(map[string]any)
	if data["confirm_tenant_embed_rows"] != true || data["confirm_gateway_consumers"] != true {
		t.Errorf("confirm data = %v, want both statements", data)
	}
}
