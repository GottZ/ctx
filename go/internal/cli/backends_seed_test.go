package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// buildSeedRows is the whole payload contract of `ctx backends seed` in one
// pure function — the posture the design pins (full-trust + confirm, neutral
// names, role split, priority 100, _global) is asserted here; the wire
// behaviour (idempotency, guards, abort classes) is the integration gate in
// internal/handler/backends_seed_cli_integration_test.go.

func mustRows(t *testing.T, spec seedSpec) map[string]seedRow {
	t.Helper()
	rows, err := buildSeedRows(spec)
	if err != nil {
		t.Fatalf("buildSeedRows: %v", err)
	}
	out := map[string]seedRow{}
	for _, r := range rows {
		out[r.name] = r
	}
	return out
}

func TestSeedRowsCarryFullTrustPosture(t *testing.T) {
	rows := mustRows(t, seedSpec{
		Chat:  seedBackend{Host: "http://gpu:11434", Model: "qwen3"},
		Embed: seedBackend{Host: "http://gpu:11434", Model: "qwen3-embed"},
	})
	if len(rows) != 2 {
		t.Fatalf("want 2 rows, got %d", len(rows))
	}
	for _, name := range []string{seedChatName, seedEmbedName} {
		r, ok := rows[name]
		if !ok {
			t.Fatalf("missing target row %q (E8 neutral names)", name)
		}
		if got := r.payload["trust"]; got != "full-trust" {
			t.Errorf("%s: trust = %v, want full-trust — a public row is trust-filtered out of its own credentials chain", name, got)
		}
		if got := r.payload["confirm_trust_elevation"]; got != true {
			t.Errorf("%s: confirm_trust_elevation = %v, want true — the create is rejected with 400 without it", name, got)
		}
		if got := r.payload["scope"]; got != "_global" {
			t.Errorf("%s: scope = %v, want _global", name, got)
		}
		if got := r.payload["priority"]; got != seedPriority {
			t.Errorf("%s: priority = %v, want %d", name, got, seedPriority)
		}
		if got := r.payload["protocol"]; got != "ollama" {
			t.Errorf("%s: protocol = %v, want the ollama default", name, got)
		}
		if _, ok := r.payload["api_key_ref"]; ok {
			t.Errorf("%s: api_key_ref must be absent without an api_key", name)
		}
		if r.secretName != "" || r.secretValue != "" {
			t.Errorf("%s: no secret must be planned without an api_key", name)
		}
	}
}

func TestSeedRowsSplitRolesAndModelMap(t *testing.T) {
	think := false
	rows := mustRows(t, seedSpec{
		Chat:  seedBackend{Host: "http://gpu:11434", Model: "qwen3", Think: &think, NumCtx: 262144},
		Embed: seedBackend{Host: "http://gpu:11435", Model: "qwen3-embed", Protocol: "openai"},
	})
	chat := rows[seedChatName]
	wantRoles := []string{"synthesis", "translate", "chat", "digest", "dream"}
	if got := chat.payload["roles"]; !reflect.DeepEqual(got, wantRoles) {
		t.Errorf("chat roles = %v, want %v", got, wantRoles)
	}
	wantMap := map[string]any{"default": map[string]any{
		"model":  "qwen3",
		"params": map[string]any{"think": false},
	}}
	if got := chat.payload["model_map"]; !reflect.DeepEqual(got, wantMap) {
		t.Errorf("chat model_map = %v, want %v", got, wantMap)
	}
	if got := chat.payload["num_ctx"]; got != 262144 {
		t.Errorf("chat num_ctx = %v, want 262144", got)
	}

	embed := rows[seedEmbedName]
	wantEmbedRoles := []string{"embed", "dream-embed"}
	if got := embed.payload["roles"]; !reflect.DeepEqual(got, wantEmbedRoles) {
		t.Errorf("embed roles = %v, want %v", got, wantEmbedRoles)
	}
	if got := embed.payload["protocol"]; got != "openai" {
		t.Errorf("embed protocol = %v, want openai", got)
	}
	if _, ok := embed.payload["num_ctx"]; ok {
		t.Error("embed num_ctx must be absent when unset (0 means 'server default', not 'zero context')")
	}
	// The payload must survive the wire unchanged — it travels as manage data.
	if _, err := json.Marshal(embed.payload); err != nil {
		t.Fatalf("payload not marshalable: %v", err)
	}
}

func TestSeedRowsPlanSecretForAPIKey(t *testing.T) {
	rows := mustRows(t, seedSpec{
		Chat:  seedBackend{Host: "https://api.example.com", Protocol: "openai", Model: "big", APIKey: "sk-live"},
		Embed: seedBackend{Host: "http://gpu:11434", Model: "qwen3-embed", APIKeyRef: "existing-ref"},
	})
	chat := rows[seedChatName]
	if chat.secretName != seedChatName+"-key" || chat.secretValue != "sk-live" {
		t.Errorf("chat secret = %q/%q, want %q/sk-live", chat.secretName, chat.secretValue, seedChatName+"-key")
	}
	if got := chat.payload["api_key_ref"]; got != seedChatName+"-key" {
		t.Errorf("chat api_key_ref = %v, want %s-key", got, seedChatName)
	}
	if strings.Contains(string(mustJSON(t, chat.payload)), "sk-live") {
		t.Error("plaintext api_key leaked into the backend-create payload — it must only travel to /api/secrets")
	}
	embed := rows[seedEmbedName]
	if embed.secretName != "existing-ref" || embed.secretValue != "" {
		t.Errorf("embed secret = %q/%q, want existing-ref with no value to write", embed.secretName, embed.secretValue)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestSeedRowsRejectBadSpecs(t *testing.T) {
	think := true
	ok := seedBackend{Host: "http://gpu:11434", Model: "m"}
	cases := []struct {
		name string
		spec seedSpec
		want string
	}{
		{"chat host missing", seedSpec{Chat: seedBackend{Model: "m"}, Embed: ok}, "chat: host is required"},
		{"embed model missing", seedSpec{Chat: ok, Embed: seedBackend{Host: "http://x"}}, "embed: model is required"},
		{"bad protocol", seedSpec{Chat: seedBackend{Host: "http://x", Model: "m", Protocol: "grpc"}, Embed: ok}, "protocol"},
		{"anthropic on embed", seedSpec{Chat: ok, Embed: seedBackend{Host: "https://api.anthropic.com", Model: "m", Protocol: "anthropic", APIKey: "k", NumCtx: 1}}, "no embeddings"},
		{"anthropic keyless", seedSpec{Chat: seedBackend{Host: "https://api.anthropic.com", Model: "m", Protocol: "anthropic", NumCtx: 100000}, Embed: ok}, "api_key"},
		{"anthropic no num_ctx", seedSpec{Chat: seedBackend{Host: "https://api.anthropic.com", Model: "m", Protocol: "anthropic", APIKey: "k"}, Embed: ok}, "num_ctx"},
		{"bad trust", seedSpec{Chat: seedBackend{Host: "http://x", Model: "m", Trust: "sort-of"}, Embed: ok}, "trust"},
		{"key and ref", seedSpec{Chat: seedBackend{Host: "http://x", Model: "m", APIKey: "a", APIKeyRef: "b"}, Embed: ok}, "mutually exclusive"},
		{"negative num_ctx", seedSpec{Chat: seedBackend{Host: "http://x", Model: "m", NumCtx: -1}, Embed: ok}, "num_ctx"},
		{"think on embed", seedSpec{Chat: ok, Embed: seedBackend{Host: "http://x", Model: "m", Think: &think}}, "think"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildSeedRows(tc.spec)
			if err == nil {
				t.Fatalf("want an error mentioning %q, got nil — a bad spec must never reach the pool", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestSeedRowsHonorNameOverride(t *testing.T) {
	rows := mustRows(t, seedSpec{
		Chat:  seedBackend{Name: "spark-chat", Host: "http://spark:30000", Model: "qwen3", Protocol: "openai"},
		Embed: seedBackend{Name: "spark-embed", Host: "http://spark:30001", Model: "qwen3-embed", Protocol: "openai"},
	})
	if _, ok := rows["spark-chat"]; !ok {
		t.Error("name override ignored — an export round-trip could not reproduce its own row names")
	}
	if _, ok := rows[seedChatName]; ok {
		t.Error("default name used despite an explicit name")
	}
}

func TestLoadSeedSpecShorthand(t *testing.T) {
	spec, err := loadSeedSpec(nil, "", seedShorthand{host: "http://gpu:11434", model: "qwen3", embedModel: "qwen3-embed"})
	if err != nil {
		t.Fatalf("shorthand: %v", err)
	}
	if spec.Chat.Host != "http://gpu:11434" || spec.Embed.Host != "http://gpu:11434" {
		t.Errorf("--host must feed both legs, got %q/%q", spec.Chat.Host, spec.Embed.Host)
	}
	if spec.Chat.Model != "qwen3" || spec.Embed.Model != "qwen3-embed" {
		t.Errorf("models = %q/%q", spec.Chat.Model, spec.Embed.Model)
	}
	if _, err := loadSeedSpec(nil, "", seedShorthand{host: "http://gpu:11434", model: "qwen3"}); err == nil {
		t.Error("an incomplete shorthand must be refused, not half-applied")
	}
	if _, err := loadSeedSpec(nil, "", seedShorthand{}); err == nil {
		t.Error("an empty invocation must name the three input ways")
	}
}

func TestLoadSeedSpecFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seed.json")
	body := `{"chat":{"host":"http://gpu:11434","model":"qwen3"},"embed":{"host":"http://gpu:11434","model":"e"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	spec, err := loadSeedSpec(nil, path, seedShorthand{})
	if err != nil {
		t.Fatalf("file: %v", err)
	}
	if spec.Chat.Model != "qwen3" {
		t.Errorf("chat model = %q", spec.Chat.Model)
	}
	if _, err := loadSeedSpec(nil, path, seedShorthand{host: "http://other"}); err == nil {
		t.Error("--file plus shorthand must be refused — the effective spec would be unreadable from the command line")
	}
	bad := filepath.Join(dir, "typo.json")
	if err := os.WriteFile(bad, []byte(`{"chat":{"hosts":"http://x","model":"m"},"embed":{}}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := loadSeedSpec(nil, bad, seedShorthand{}); err == nil {
		t.Error("an unknown field must fail the parse — a typo would silently seed an incomplete row")
	}
}

func TestSeedSealboxUnavailableNamesTheFix(t *testing.T) {
	err := seedSealboxUnavailable([]byte(`{"success":false,"error":"secrets unavailable: sealbox: CTX_SECRETS_KEY is empty"}`))
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"CTX_SECRETS_KEY", "openssl rand -hex 32", "docs/operations.md#backends", "Nothing was written"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("abort message must mention %q; got: %v", want, err)
		}
	}
}

func TestWithOrphanSecretNoteNamesLeftovers(t *testing.T) {
	base := errorString("api_key_ref missing")
	if got := withOrphanSecretNote(base, nil); !errors.Is(got, base) || got.Error() != base.Error() {
		t.Errorf("nothing sealed must leave the error untouched, got %v", got)
	}
	got := withOrphanSecretNote(base, []string{"chat-primary-key"})
	if !strings.Contains(got.Error(), "chat-primary-key") || !strings.Contains(got.Error(), "ctx secrets rm") {
		t.Errorf("the abort must name the leftover secret and how to remove it, got: %v", got)
	}
}

// A present target row is only a legitimate no-op when it actually SERVES the
// leg it occupies. Existence alone was the gap: a re-run over a disabled,
// profile-held or role-stripped row reported a clean skip and exit 0 while the
// role stayed dead.
func TestSeedRowBlockerJudgesPresentRows(t *testing.T) {
	rows := mustRows(t, seedSpec{
		Chat:  seedBackend{Host: "http://gpu:11434", Model: "qwen3"},
		Embed: seedBackend{Host: "http://gpu:11434", Model: "qwen3-embed"},
	})
	chat := rows[seedChatName]

	healthy := backendRow{ID: "id-c", Name: seedChatName, Scope: "_global", Enabled: true,
		EffectiveState: "active", Roles: chat.roles}
	if b, bad := seedRowBlocker(chat, healthy); bad {
		t.Errorf("a serving row must stay a plain skip, got blocker %v", b)
	}
	// A cooldown row still serves — it is only demoted inside the chain.
	cooling := healthy
	cooling.EffectiveState = "cooldown"
	if b, bad := seedRowBlocker(chat, cooling); bad {
		t.Errorf("cooldown must not count as unserved, got %v", b)
	}
	// A found row carrying only PART of the leg's roles is a topology choice,
	// not a broken seed — as long as the lead role is there (the partial-seed
	// probe in the integration gate depends on this staying a no-op).
	partial := healthy
	partial.Roles = []string{"synthesis", "chat"}
	if b, bad := seedRowBlocker(chat, partial); bad {
		t.Errorf("extra roles are pool management, not a seed failure, got %v", b)
	}

	cases := []struct {
		name       string
		have       backendRow
		wantReason string
		wantRepair string
	}{
		{"disabled", backendRow{ID: "id-c", Name: seedChatName, Enabled: false,
			EffectiveState: "disabled", Roles: chat.roles},
			"disabled", `ctx backends update id-c '{"enabled":true}'`},
		{"profile-disabled", backendRow{ID: "id-c", Name: seedChatName, Enabled: true,
			EffectiveState: "profile-disabled", DisabledByProfiles: []string{"eject"}, Roles: chat.roles},
			"eject", "ctx eject off"},
		{"role stripped", backendRow{ID: "id-c", Name: seedChatName, Enabled: true,
			EffectiveState: "active", Roles: []string{"chat"}},
			"synthesis", `ctx backends update id-c '{"roles":["synthesis"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, bad := seedRowBlocker(chat, tc.have)
			if !bad {
				t.Fatalf("%s must not pass as served", tc.name)
			}
			if b.role != "synthesis" {
				t.Errorf("blocker role = %q, want the leg's lead role synthesis", b.role)
			}
			if !strings.Contains(b.reason, tc.wantReason) {
				t.Errorf("reason %q must name %q", b.reason, tc.wantReason)
			}
			if !strings.Contains(b.repair, tc.wantRepair) {
				t.Errorf("repair %q must name %q", b.repair, tc.wantRepair)
			}
			if !strings.Contains(b.String(), seedChatName) {
				t.Errorf("the printed line must name the row: %s", b)
			}
		})
	}
}

func TestSeedRowLeadRoleIsTheLegsReason(t *testing.T) {
	rows := mustRows(t, seedSpec{
		Chat:  seedBackend{Host: "http://gpu:11434", Model: "qwen3"},
		Embed: seedBackend{Host: "http://gpu:11434", Model: "qwen3-embed"},
	})
	if got := rows[seedChatName].leadRole(); got != "synthesis" {
		t.Errorf("chat leg lead role = %q, want synthesis", got)
	}
	if got := rows[seedEmbedName].leadRole(); got != "embed" {
		t.Errorf("embed leg lead role = %q, want embed", got)
	}
	if got := (seedRow{}).leadRole(); got != "" {
		t.Errorf("a roleless row has no lead role, got %q", got)
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

// TestSeedRowsAnthropicChatLeg: the anthropic protocol seeds a keyed,
// windowed chat row next to a local embed row — the mixed-protocol pair a
// hosted-Claude install needs (the Messages API serves no embeddings).
func TestSeedRowsAnthropicChatLeg(t *testing.T) {
	rows := mustRows(t, seedSpec{
		Chat:  seedBackend{Host: "https://api.anthropic.com", Protocol: "anthropic", Model: "claude-opus-5-5", APIKey: "sk-ant", NumCtx: 100000},
		Embed: seedBackend{Host: "http://gpu:11434", Model: "qwen3-embed"},
	})
	chat := rows[seedChatName]
	if chat.payload["protocol"] != "anthropic" || chat.payload["num_ctx"] != 100000 {
		t.Errorf("chat payload = %v, want protocol anthropic with num_ctx 100000", chat.payload)
	}
	if chat.payload["api_key_ref"] != seedChatName+"-key" || chat.secretValue != "sk-ant" {
		t.Errorf("chat key must seal into %s-key: payload=%v secret=%q", seedChatName, chat.payload, chat.secretValue)
	}
	if rows[seedEmbedName].payload["protocol"] != "ollama" {
		t.Errorf("embed payload = %v, want the ollama default", rows[seedEmbedName].payload)
	}
}

// captureStderr runs fn with os.Stderr redirected and returns what it wrote.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	done := make(chan string)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, e := r.Read(buf)
			b.Write(buf[:n])
			if e != nil {
				break
			}
		}
		done <- b.String()
	}()
	fn()
	_ = w.Close()
	os.Stderr = orig
	return <-done
}

// TestSeedShowsTheServersWarnings (issue #495): backend-create answers
// warnings next to its success — for the seed's chat row on a loopback host
// the server warns that a dream role on a local backend has no dream timeout.
// `ctx backends create` prints the whole answer; the seed dropped the field,
// so a fresh installation's operator never saw it. The seed now names each
// warning on stderr next to the row it belongs to, and the result document
// carries them by row name.
func TestSeedShowsTheServersWarnings(t *testing.T) {
	const warning = "dream role on a local backend without a dream timeout override: CPU-class inference tears the DreamTimeout code default and corrupts back-off statistics"
	m := newInitMock(t, serverAdmin, nil)
	m.createWarnings = map[string][]string{seedChatName: {warning}}
	spec := seedSpec{
		Chat:  seedBackend{Host: "http://127.0.0.1:11434", Model: "qwen3"},
		Embed: seedBackend{Host: "http://127.0.0.1:11434", Model: "qwen3-embedding"},
	}
	var runErr error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			runErr = runBackendsSeed(func() (*Client, error) { return m.client(), nil }, spec, false, nil)
		})
	})
	if runErr != nil {
		t.Fatalf("runBackendsSeed: %v", runErr)
	}
	if !strings.Contains(stderr, seedChatName+": warning: "+warning) {
		t.Errorf("stderr does not name the chat row's warning:\n%s", stderr)
	}
	if strings.Contains(stderr, seedEmbedName+": warning") {
		t.Errorf("stderr names a warning for the embed row, which got none:\n%s", stderr)
	}
	// Decoded as the pipe consumer reads it: the wire document, not the Go type.
	var res struct {
		Success  bool                `json:"success"`
		Warnings map[string][]string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &res); err != nil || !res.Success {
		t.Fatalf("result document (stdout is a pipe, so JSON): %v\n%s", err, stdout)
	}
	if got := res.Warnings[seedChatName]; len(got) != 1 || got[0] != warning {
		t.Errorf("result warnings = %v, want the chat row's one warning", res.Warnings)
	}
	if _, ok := res.Warnings[seedEmbedName]; ok {
		t.Errorf("result warnings name the embed row: %v", res.Warnings)
	}
}
