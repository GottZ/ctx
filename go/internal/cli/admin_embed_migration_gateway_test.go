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
			Label    string `json:"label"`
			Calls30d int64  `json:"calls_30d"`
		}{{"damien", 5505}, {"other-ctx", 3}}},
		{Scope: "_global", Alias: "embed-old", Role: "embed", Enabled: false},
	})
	for _, want := range []string{"gateway alias embed (_global, role embed, enabled): damien 5505, other-ctx 3",
		"gateway alias embed-old (_global, role embed, disabled): no calls in 30 days"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, b.String())
		}
	}
}
