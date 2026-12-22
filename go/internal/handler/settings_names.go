package handler

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// What a settings value says about other tenants (#698 point 18).
//
// A tenant-admin reads the effective value of every key, the operator's
// included. Most of them say how ctx runs. The ones in settingNames name
// tenants or scopes, and the operator's value names those of every tenant: a
// tenant-admin gets of it what concerns its own tenant. All answers of
// /api/settings render a value through settingReader.value; what else can
// carry such a name asks it as well (history, heldByGlobalFloor), and the
// reason of a refused write is about the written value alone (writeRefused).

// settingNaming says what the value of a settings key names.
type settingNaming int

const (
	namesTenants settingNaming = iota + 1 // tenant ids, comma-separated
	namesScopes                           // one scope, a list of them, or a map by scope
)

// settingNames are the keys whose value names tenants or scopes
// (TestEveryTextSettingIsKnownToNameTenantsOrNot asks for each new key).
var settingNames = map[string]settingNaming{
	"archive.tenants":       namesTenants,
	"distill.scope":         namesScopes,
	"scheduler.home_scope":  namesScopes,
	"scheduler.read_scopes": namesScopes,
	settings.ScopeFloorKey:  namesScopes,
}

// settingReader renders settings values for one caller.
type settingReader struct {
	ar *auth.AuthResult
	// owned reads the scopes ar's tenant owns, once and only when a value
	// names a scope the key itself does not read.
	owned func() ([]string, error)
}

func (h *SettingsHandler) reader(r *http.Request) *settingReader {
	ar := AuthResultFromContext(r.Context())
	return &settingReader{ar: ar, owned: sync.OnceValues(func() ([]string, error) {
		return store.TenantScopes(r.Context(), h.pool, ar.TenantID)
	})}
}

// shown is what an answer at lv shows of the key info: c with the write budget
// in effect (withBudget), the rows that was read from, and the value as the
// caller may read it (settingReader.value). An error means that one of them
// could not be read: no value may be shown.
func (h *SettingsHandler) shown(r *http.Request, s *settingReader, c *config.Config, info config.KeyInfo, lv settingsLevel,
	overrides map[string]json.RawMessage) (*config.Config, []settings.WriteBudgetRow, any, error) {
	c, rows, err := h.withBudget(r, c, info.Key, lv)
	if err != nil {
		return nil, nil, nil, err
	}
	v, err := s.value(c, info, overrides)
	return c, rows, v, err
}

// value is the effective value of a key in c as the caller may read it
// (renderEffective): a server-admin all of it, a tenant-admin without the
// names of other tenants and of scopes it does not know (knows). What its own
// row says it reads as written, and a compiled default is no secret. An error
// means that the scopes could not be read.
func (s *settingReader) value(c *config.Config, info config.KeyInfo, overrides map[string]json.RawMessage) (any, error) {
	v := renderEffective(c, info, overrides)
	naming, ownRow := settingNames[info.Key], c.Source(info.Key) == config.SourceTenant
	if naming == 0 || s.ar.IsServerAdmin() || apiSource(c.Source(info.Key)) == "default" {
		return v, nil
	}
	switch v := v.(type) {
	case config.ScopeFloor:
		// Merged per scope (config.MergeMax), so the own row's levels are
		// taken from the row.
		var own config.ScopeFloor
		if text, err := settings.ScalarValue(overrides[info.Key]); ownRow && err == nil {
			_ = json.Unmarshal([]byte(text), &own) // it took effect, so it is a map of levels
		}
		return s.floor(v, own)
	case []string:
		if ownRow {
			return v, nil
		}
		known := []string{}
		for _, scope := range v {
			switch ok, err := s.knows(scope); {
			case err != nil:
				return nil, err
			case ok:
				known = append(known, scope)
			}
		}
		return known, nil
	case string:
		if naming == namesTenants {
			return s.ownTenant(v), nil
		}
		if ownRow {
			return v, nil
		}
		if ok, err := s.knows(v); err != nil || !ok {
			return "", err
		}
	}
	return v, nil
}

// floor is the effective floor f without the scopes the caller does not know.
// One that its own row names keeps the level of that row: that the operator
// holds a higher one there would tell that the scope exists.
func (s *settingReader) floor(f, own config.ScopeFloor) (any, error) {
	out := config.ScopeFloor{}
	for scope, level := range f {
		ok, err := s.knows(scope)
		if err != nil {
			return nil, err
		}
		if ok {
			out[scope] = level
		} else if mine, named := own[scope]; named {
			out[scope] = mine
		}
	}
	return out, nil
}

// knows reports whether the caller may read the name of scope: a scope its
// key reads (a granted one too), or one of its tenant.
func (s *settingReader) knows(scope string) (bool, error) {
	if s.ar == nil {
		return false, nil
	}
	if s.ar.IsServerAdmin() || slices.Contains(s.ar.ReadScopes, scope) {
		return true, nil
	}
	owned, err := s.owned()
	return slices.Contains(owned, scope), err
}

// ownTenant is the list of tenant ids as the caller may read it: its own
// tenant's id when the list has it, and nothing otherwise.
func (s *settingReader) ownTenant(list string) string {
	if s.ar == nil || s.ar.TenantID == "" {
		return ""
	}
	own := func(id string) bool { return strings.EqualFold(strings.TrimSpace(id), s.ar.TenantID) }
	if !slices.ContainsFunc(strings.Split(list, ","), own) {
		return ""
	}
	return s.ar.TenantID
}

// history is the audit rows of key as the caller may read them: the actors
// masked (maskServerAdmins), and the values without the ids of other tenants.
// The rows are those of the row at the caller's own level, so the scopes a
// value names are what was written there.
func (s *settingReader) history(key string, audit []store.SettingAudit) []store.SettingAudit {
	audit = maskServerAdmins(s.ar, audit)
	if settingNames[key] != namesTenants || s.ar.IsServerAdmin() {
		return audit
	}
	for i := range audit {
		for _, v := range []*json.RawMessage{&audit[i].OldValue, &audit[i].NewValue} {
			if len(*v) > 0 {
				list, _ := settings.ScalarValue(*v) // no scalar names nobody
				*v, _ = json.Marshal(s.ownTenant(list))
			}
		}
	}
	return audit
}
