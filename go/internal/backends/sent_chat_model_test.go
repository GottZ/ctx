package backends

import "testing"

// TestSentChatModel: which carrier's model reaches the server, per wire: a
// pipeline's chat merges the entry's params and then the row's extra_body on
// the openai wire and neither on ollama's; the web chat's stream merges the
// extra_body on both, and no params; the anthropic wire takes none. An
// embedding reads neither, a pinned name keeps the model_map's.
func TestSentChatModel(t *testing.T) {
	row := func(p Protocol, params, extra map[string]any) *Backend {
		return &Backend{Protocol: p, ExtraBody: extra, Enabled: true, Trust: TrustFull,
			Roles: []string{RoleSynthesis, RoleEmbed}, ModelMap: map[string]ModelSpec{"default": {Model: "mapped", Params: params}}}
	}
	sent, param := map[string]any{"model": "sent"}, map[string]any{"model": "param"}
	for _, tc := range []struct {
		name         string
		b            *Backend
		chat, stream string
	}{
		{"extra_body.model", row(ProtocolOpenAI, nil, sent), "sent", "sent"},
		{"params.model", row(ProtocolOpenAI, param, nil), "param", "mapped"},
		{"extra_body over params", row(ProtocolOpenAI, param, sent), "sent", "sent"},
		{"none", row(ProtocolOpenAI, nil, nil), "mapped", "mapped"},
		{"another type", row(ProtocolOpenAI, nil, map[string]any{"model": 7}), "mapped", "mapped"},
		{"empty", row(ProtocolOpenAI, nil, map[string]any{"model": ""}), "mapped", "mapped"},
		{"ollama", row(ProtocolOllama, param, sent), "mapped", "sent"},
		{"anthropic", row(ProtocolAnthropic, param, sent), "mapped", "mapped"},
	} {
		spec := tc.b.ModelFor(RoleChat)
		if got := tc.b.SentChatModel(spec); got != tc.chat {
			t.Errorf("%s: a pipeline asks for %q, want %q", tc.name, got, tc.chat)
		}
		if got := tc.b.SentStreamModel(spec); got != tc.stream {
			t.Errorf("%s: the web chat asks for %q, want %q", tc.name, got, tc.stream)
		}
		if tc.b.SentChatModel(ModelSpec{}) != "" || tc.b.SentStreamModel(ModelSpec{}) != "" {
			t.Errorf("%s: an entry without a model got one", tc.name)
		}
	}
	p := NewPool(nil, nil)
	p.SeedSnapshotForTest([]Backend{*row(ProtocolOpenAI, nil, sent)})
	if got := p.PrimaryModel(RoleSynthesis); got != "sent" {
		t.Errorf("PrimaryModel(synthesis) = %q, want sent", got)
	}
	if got := p.PrimaryModel(RoleEmbed); got != "mapped" {
		t.Errorf("PrimaryModel(embed) = %q, want mapped", got)
	}
	if got := row(ProtocolOpenAI, nil, sent).SentModel(RoleSynthesis); got != "mapped" {
		t.Errorf("the pinned name = %q, want mapped", got)
	}
}
