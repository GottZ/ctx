package config

// Issue #492: the installation's default of dream.enabled (migration 192,
// handed over by cmd/ctxd through SetDreamInstallDefault) applies only where
// the environment left CTX_DREAM_ENABLED unset, in every generation the
// process builds — the env layer, a reload's Build and a tenant overlay's —
// and an explicit value decides in both directions. Issue #342: the same for
// search.leave_out_never_ranked (migration 218, SetSearchInstallDefault), over
// which settings rows are laid as over any hot key.

import "testing"

// setDreamInstallDefault sets the process-wide default for one test and puts
// the built-in state back afterwards.
func setDreamInstallDefault(t *testing.T, on bool) {
	t.Helper()
	prev := dreamInstallDefault.Load()
	SetDreamInstallDefault(on)
	t.Cleanup(func() { SetDreamInstallDefault(prev) })
}

func TestDreamInstallDefaultOnlyWhereTheEnvironmentIsSilent(t *testing.T) {
	const key = "dream.enabled"
	for _, c := range []struct {
		name       string
		install    bool
		env        string // "" = unset
		wantOn     bool
		wantSource string
	}{
		{"upgraded_unset", false, "", false, "default"},
		{"upgraded_env_true", false, "true", true, "env"},
		{"upgraded_env_false", false, "false", false, "env"},
		{"installed_unset", true, "", true, SourceInstall},
		{"installed_env_false", true, "false", false, "env"},
		{"installed_env_true", true, "true", true, "env"},
		// Booleans match "true" exactly; any other set value is an explicit
		// false (parserFor typBool), so it beats the installation's default.
		{"installed_env_not_true", true, "yes", false, "env"},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetBuildEnv(t)
			setDreamInstallDefault(t, c.install)
			t.Setenv("CTX_DREAM_ENABLED", c.env)

			env, _ := FromEnv()
			if env.Dream.Enabled != c.wantOn || env.Source(key) != c.wantSource {
				t.Errorf("FromEnv: dream.enabled = %v (source %q), want %v (source %q)",
					env.Dream.Enabled, env.Source(key), c.wantOn, c.wantSource)
			}
			// A reload builds its candidate through Build (settings.Reload,
			// the tenant overlay, the settings PUT): same answer, also when a
			// row on another key is overlaid.
			for _, overrides := range [][]Override{nil, {{Key: "rerank.blend_weight", Value: "0.4"}}} {
				built, issues := Build(overrides, nil)
				if HasErrors(issues) {
					t.Fatalf("Build(%v): %v", overrides, issues)
				}
				if built.Dream.Enabled != c.wantOn || built.Source(key) != c.wantSource {
					t.Errorf("Build(%v): dream.enabled = %v (source %q), want %v (source %q)",
						overrides, built.Dream.Enabled, built.Source(key), c.wantOn, c.wantSource)
				}
			}
		})
	}
}

// TestDreamInstallDefaultIsNoSettingsRow pins that the installation's default
// does not open dream.enabled to context_settings: the key stays
// restart-class, a row on it is ignored with the usual WARN, and the
// effective value keeps coming from the environment or the installation.
func TestDreamInstallDefaultIsNoSettingsRow(t *testing.T) {
	resetBuildEnv(t)
	setDreamInstallDefault(t, true)

	built, issues := Build([]Override{{Key: "dream.enabled", Value: "false"}}, nil)
	warnFor(t, issues, "dream.enabled", "not runtime-overridable")
	if !built.Dream.Enabled || built.Source("dream.enabled") != SourceInstall {
		t.Errorf("a settings row switched the installation's default: dream.enabled = %v (source %q)",
			built.Dream.Enabled, built.Source("dream.enabled"))
	}
}

// TestDefaultsCarryNoInstallDefault pins that Defaults stays the registry
// defaults alone ("what an installation on which nobody set anything runs
// on" before #492 — its callers compare against the built-in values).
func TestDefaultsCarryNoInstallDefault(t *testing.T) {
	setDreamInstallDefault(t, true)
	if d := Defaults(); d.Dream.Enabled || d.Source("dream.enabled") != "default" {
		t.Errorf("Defaults(): dream.enabled = %v (source %q), want false (source \"default\")",
			d.Dream.Enabled, d.Source("dream.enabled"))
	}
}

// setSearchInstallDefault is setDreamInstallDefault for
// search.leave_out_never_ranked.
func setSearchInstallDefault(t *testing.T, on bool) {
	t.Helper()
	prev := searchInstallDefault.Load()
	SetSearchInstallDefault(on)
	t.Cleanup(func() { SetSearchInstallDefault(prev) })
}

// TestSearchInstallDefault: the installation's default holds where nobody set
// search.leave_out_never_ranked, and a value set by the environment, by a
// settings row or by a tenant's own row keeps deciding, in both directions and
// with its own source, on a new installation and on an upgraded one.
func TestSearchInstallDefault(t *testing.T) {
	const key = "search.leave_out_never_ranked"
	row := func(value, source string) []Override {
		return []Override{{Key: key, Value: value, Source: source}}
	}
	for _, c := range []struct {
		name       string
		install    bool
		env        string // "" = unset
		rows       []Override
		wantOn     bool
		wantSource string
	}{
		{"new", true, "", nil, true, SourceInstall},
		{"new_row_of_another_key", true, "", []Override{{Key: "rerank.blend_weight", Value: "0.4"}}, true, SourceInstall},
		{"new_env_false", true, "false", nil, false, "env"},
		{"new_env_true", true, "true", nil, true, "env"},
		{"new_row_false", true, "", row("false", ""), false, SourceSettings},
		{"new_row_true", true, "", row("true", ""), true, SourceSettings},
		{"new_tenant_row_false", true, "", row("false", SourceTenant), false, SourceTenant},
		{"upgraded", false, "", nil, false, "default"},
		{"upgraded_env_true", false, "true", nil, true, "env"},
		{"upgraded_env_false", false, "false", nil, false, "env"},
		{"upgraded_row_true", false, "", row("true", ""), true, SourceSettings},
		{"upgraded_row_false", false, "", row("false", ""), false, SourceSettings},
		{"upgraded_tenant_row_true", false, "", row("true", SourceTenant), true, SourceTenant},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetBuildEnv(t)
			setSearchInstallDefault(t, c.install)
			t.Setenv("CTX_SEARCH_LEAVE_OUT_NEVER_RANKED", c.env)

			got, issues := Build(c.rows, nil)
			if HasErrors(issues) {
				t.Fatalf("Build: %v", issues)
			}
			if got.Search.LeaveOutNeverRanked != c.wantOn || got.Source(key) != c.wantSource {
				t.Errorf("%s = %v (source %q), want %v (source %q)", key, got.Search.LeaveOutNeverRanked, got.Source(key), c.wantOn, c.wantSource)
			}
			// The two installation defaults are separate keys of one row.
			if got.Dream.Enabled || got.Source("dream.enabled") != "default" {
				t.Errorf("dream.enabled = %v (source %q) beside it, want false (source \"default\")", got.Dream.Enabled, got.Source("dream.enabled"))
			}
		})
	}
	setSearchInstallDefault(t, true)
	if d := Defaults(); d.Search.LeaveOutNeverRanked || d.Source(key) != "default" {
		t.Errorf("Defaults(): %s = %v (source %q), want the built-in false (source \"default\")", key, d.Search.LeaveOutNeverRanked, d.Source(key))
	}
}
