package backends

import "testing"

// TestSentChatModel: extra_body.model is on the wire where extra_body is
// merged into the body, the openai wire, and only for ctx's own chat calls.
// An embedding does not read extra_body, a pinned name keeps the model_map's.
func TestSentChatModel(t *testing.T) {
	row := func(p Protocol, extra map[string]any) *Backend {
		return &Backend{Protocol: p, ExtraBody: extra, Enabled: true, Trust: TrustFull,
			Roles: []string{RoleSynthesis, RoleEmbed}, ModelMap: map[string]ModelSpec{"default": {Model: "mapped"}}}
	}
	for _, tc := range []struct {
		name   string
		b      *Backend
		mapped string
		want   string
	}{
		{"extra_body.model", row(ProtocolOpenAI, map[string]any{"model": "sent"}), "mapped", "sent"},
		{"no extra_body", row(ProtocolOpenAI, nil), "mapped", "mapped"},
		{"another type", row(ProtocolOpenAI, map[string]any{"model": 7}), "mapped", "mapped"},
		{"empty", row(ProtocolOpenAI, map[string]any{"model": ""}), "mapped", "mapped"},
		{"ollama sends no extra_body", row(ProtocolOllama, map[string]any{"model": "sent"}), "mapped", "mapped"},
		{"no model to send", row(ProtocolOpenAI, map[string]any{"model": "sent"}), "", ""},
	} {
		if got := tc.b.SentChatModel(tc.mapped); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	p := NewPool(nil, nil)
	p.SeedSnapshotForTest([]Backend{*row(ProtocolOpenAI, map[string]any{"model": "sent"})})
	if got := p.PrimaryModel(RoleSynthesis); got != "sent" {
		t.Errorf("PrimaryModel(synthesis) = %q, want sent", got)
	}
	if got := p.PrimaryModel(RoleEmbed); got != "mapped" {
		t.Errorf("PrimaryModel(embed) = %q, want mapped", got)
	}
	if got := row(ProtocolOpenAI, map[string]any{"model": "sent"}).SentModel(RoleSynthesis); got != "mapped" {
		t.Errorf("the pinned name = %q, want mapped", got)
	}
}
