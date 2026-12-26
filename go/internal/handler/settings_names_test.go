package handler

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
)

// settingsWithoutNames are the keys with a value of text that names neither
// a tenant nor a scope.
var settingsWithoutNames = []string{
	"archive.cold_dir", // a directory of the container
	"archive.headers", "archive.pipelines", "cluster.centroid_work_mem", "contract.mode", "digest.mode",
	"dispatch.external_order", "dispatch.external_retry_after_steps", "distill.block_type", "distill.category",
	"distill.checkpoint_category", "distill.ctx_source_label", "distill.dryrun_dir", "dream.backoff_mode",
	"dream.decide_mode", "dream.json_mode", "dream.language", "federation.busy_failover", "gateway.body_logging",
	"gateway.exportable_roles", "graph_overview.engine", "guard.verdict",
	"mcp.instructions", // sent to every MCP client as it is
	"mcp.read_log_types", "query.prompt_version", "query.translate", "recall_check.k_list", "recall_check.strata_bounds",
	"rerank.confident_model", // a model name, no tenant and no scope
	"search.work_mem_max", "server.db", "server.db_host", "server.db_password", "server.db_sslmode", "server.db_user", "server.instance_kind",
	"server.listen_addr",
}

// TestEveryTextSettingIsKnownToNameTenantsOrNot: a key whose value is text, a
// list or a map can name tenants or scopes, and the operator's value then
// names those of every tenant to each tenant-admin. A new one belongs into
// settingNames, or into the list above when it names neither.
func TestEveryTextSettingIsKnownToNameTenantsOrNot(t *testing.T) {
	unread := []string{"int", "float", "bool", "seconds", "hours", "timezone", "sensitivity"}
	seen := map[string]bool{}
	for _, info := range config.Keys() {
		_, names := settingNames[info.Key]
		without := slices.Contains(settingsWithoutNames, info.Key)
		seen[info.Key] = true
		switch {
		case slices.Contains(unread, info.Type):
			if names || without {
				t.Errorf("%s (%s) carries no text and is listed", info.Key, info.Type)
			}
		case names == without:
			t.Errorf("%s (%s): in settingNames %v, in settingsWithoutNames %v; want exactly one", info.Key, info.Type, names, without)
		}
	}
	for _, key := range settingsWithoutNames {
		if !seen[key] {
			t.Errorf("%s is no key of the registry", key)
		}
	}
	for key := range settingNames {
		if !seen[key] {
			t.Errorf("settingNames: %s is no key of the registry", key)
		}
	}
}

// TestSettingReaderByLayer: a value from the environment is the operator's
// like a row at _global; the compiled default is in every answer anyway
// (default) and stays; scopes that cannot be read are an error, no value.
func TestSettingReaderByLayer(t *testing.T) {
	admin := &auth.AuthResult{IsValid: true, HomeScope: "a:main", ReadScopes: []string{"a:main"}, TenantID: "t", TenantRole: auth.RoleAdmin}
	info, _ := config.KeyByName("scheduler.read_scopes")
	reader := func(ar *auth.AuthResult, owned []string, err error) *settingReader {
		return &settingReader{ar: ar, owned: func() ([]string, error) { return owned, err },
			foreign: func() (bool, error) { return false, errors.New("not asked") }}
	}
	t.Setenv("CTX_READ_SCOPES", "")
	c, _ := config.FromEnv()
	view := func() settings.TenantView { return settings.TenantView{Config: c} }
	if v, err := reader(admin, nil, errors.New("not asked")).value(view(), info, nil); err != nil || !reflect.DeepEqual(v, []string{"private", "shared", "work"}) {
		t.Errorf("the default: %v, %v", v, err)
	}
	t.Setenv("CTX_READ_SCOPES", "a:main,b:main,a:more")
	c, _ = config.FromEnv()
	for _, k := range []struct {
		name string
		r    *settingReader
		want any
	}{
		{"a tenant-admin", reader(admin, []string{"a:main", "a:more"}, nil), []string{"a:main", "a:more"}},
		{"a server-admin", reader(&auth.AuthResult{IsValid: true, IsAdmin: true}, nil, errors.New("not asked")), []string{"a:main", "b:main", "a:more"}},
		{"nobody", reader(nil, nil, nil), []string{}},
	} {
		if v, err := k.r.value(view(), info, nil); err != nil || !reflect.DeepEqual(v, k.want) {
			t.Errorf("%s reads %v (%v), want %v", k.name, v, err, k.want)
		}
	}
	if v, err := reader(admin, nil, errors.New("down")).value(view(), info, nil); err == nil || v != nil {
		t.Errorf("scopes that cannot be read: %v, %v; want an error and no value", v, err)
	}
}

// TestSettingReaderFloorBesideAnOlderGeneration: the generation an answer is
// built from can be from before the tenant's row was written (another instance,
// or this one before its reload). A scope the caller does not know is in the
// answer with the level of the row, whether the operator's floor in that
// generation has it or not.
func TestSettingReaderFloorBesideAnOlderGeneration(t *testing.T) {
	r := &settingReader{ar: &auth.AuthResult{IsValid: true, ReadScopes: []string{"a:main"}, TenantID: "t", TenantRole: auth.RoleAdmin},
		owned: func() ([]string, error) { return []string{"a:main", "a:side"}, nil }}
	own := config.ScopeFloor{"a:main": backends.SensPersonal, "b:main": backends.SensPublic}
	want := config.ScopeFloor{"a:main": backends.SensInternal, "a:side": backends.SensPersonal, "b:main": backends.SensPublic}
	for name, older := range map[string]config.ScopeFloor{
		"it floors the scope": {"a:main": backends.SensInternal, "a:side": backends.SensPersonal, "b:main": backends.SensCredentials, "b:more": backends.SensInternal},
		"it does not":         {"a:main": backends.SensInternal, "a:side": backends.SensPersonal},
	} {
		if got, err := r.floor(older, own); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v (%v), want %v", name, got, err, want)
		}
	}
}
