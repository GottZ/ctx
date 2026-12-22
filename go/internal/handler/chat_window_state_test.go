package handler

// The window of the synthesis chain on /health (issue #708 point 8,
// chat_window_state.go).

import (
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
)

// TestFoldChatWindowStatus: "undeclared" makes ok and degraded degraded and
// never lowers unhealthy; "ok" changes nothing.
func TestFoldChatWindowStatus(t *testing.T) {
	for _, c := range []struct{ status, window, want string }{
		{"ok", chatWindowUndeclared, "degraded"},
		{"degraded", chatWindowUndeclared, "degraded"},
		{"unhealthy", chatWindowUndeclared, "unhealthy"},
		{"ok", chatWindowOK, "ok"},
		{"degraded", chatWindowOK, "degraded"},
	} {
		if got := foldChatWindowStatus(c.status, c.window); got != c.want {
			t.Errorf("fold(%s, %s) = %s, want %s", c.status, c.window, got, c.want)
		}
	}
}

// TestChatWindowHealthValue: one member of the operator's synthesis chain
// without a window, where nothing resolves one, is "undeclared"; a row that is
// no member of it is not looked at. The state follows the chain, so it is what
// a question meets.
func TestChatWindowHealthValue(t *testing.T) {
	row := func(id string, set func(*backends.Backend)) backends.Backend {
		b := chatRow(id, "http://gpu:8000", backends.ProtocolOpenAI, "m")
		if set != nil {
			set(&b)
		}
		return b
	}
	declared := row("declared", func(b *backends.Backend) { b.NumCtx = 32768 })
	without := row("without", nil)
	openrouter := row("openrouter", func(b *backends.Backend) { b.ProviderClass = backends.ProviderOpenRouter })
	auto, noAuto, floored := config.PoolConfig{OpenRouterWindowTTL: 3600}, config.PoolConfig{}, config.PoolConfig{ExternalNumCtxFallback: 8192}
	for _, tc := range []struct {
		name     string
		rows     []backends.Backend
		disabled map[string]string
		pool     config.PoolConfig
		want     string
	}{
		{"declared", []backends.Backend{declared}, nil, auto, chatWindowOK},
		{"without", []backends.Backend{without}, nil, auto, chatWindowUndeclared},
		{"a fallback row without one", []backends.Backend{declared, without}, nil, auto, chatWindowUndeclared},
		{"the operator's floor plans it", []backends.Backend{without}, nil, floored, chatWindowOK},
		{"openrouter per request", []backends.Backend{openrouter}, nil, auto, chatWindowOK},
		{"openrouter with the discovery off", []backends.Backend{openrouter}, nil, noAuto, chatWindowUndeclared},
		{"disabled", []backends.Backend{declared, row("off", func(b *backends.Backend) { b.Enabled = false })}, nil, auto, chatWindowOK},
		{"held by an active profile", []backends.Backend{declared, without}, map[string]string{"without": "eject"}, auto, chatWindowOK},
		{"a tenant's own row", []backends.Backend{declared, row("private", func(b *backends.Backend) { b.Scope = "tenant-a" })}, nil, auto, chatWindowOK},
		{"public trust alone", []backends.Backend{declared, row("public", func(b *backends.Backend) { b.Trust = backends.TrustPublic })}, nil, auto, chatWindowUndeclared},
		{"no synthesis role", []backends.Backend{row("embed", func(b *backends.Backend) { b.Roles = []string{backends.RoleEmbed} })}, nil, auto, chatWindowOK},
		{"empty pool", nil, nil, auto, chatWindowOK},
	} {
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotDisabledByForTest(tc.rows, tc.disabled)
		if got := chatWindowHealthValue(&config.Config{Pool: tc.pool}, p); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	if chatWindowHealthValue(nil, standInPool(without)) != chatWindowOK || chatWindowHealthValue(&config.Config{}, nil) != chatWindowOK {
		t.Error("no configuration or no pool names a window")
	}
}
