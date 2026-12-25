package handler

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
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
// carry such a name asks it as well (tenantRows, history, issues,
// heldByGlobalFloor), and the reason of a refused write is about the written
// value alone (writeRefused).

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
	// foreign reads whether another tenant owns the scope the answer shows, the
	// caller's home scope or the one ?scope= names (only as the home scope: a
	// server-admin alone mints such a key, and a named scope is of the caller's
	// tenant), once and only for a value, a row or a history that can
	// be of the row at it: the row there is the other tenant's.
	foreign func() (bool, error)
}

func (h *SettingsHandler) reader(r *http.Request, lv settingsLevel) *settingReader {
	ar, scope := AuthResultFromContext(r.Context()), ""
	if ar != nil {
		_, scope = lv.key(ar)
	}
	return &settingReader{
		ar: ar,
		owned: sync.OnceValues(func() ([]string, error) {
			return store.TenantScopes(r.Context(), h.pool, ar.TenantID)
		}),
		foreign: sync.OnceValues(func() (bool, error) {
			owner, _, owned, err := store.TenantOfScope(r.Context(), h.pool, scope)
			return owned && owner != ar.TenantID, err
		}),
	}
}

// shown is what an answer at lv shows of the key info: what is in effect on it
// in place of c's own value, with the tenant's rows that was read from
// (inEffect), and the value as the caller may read it (settingReader.value). An
// error means that one of them could not be read: no value may be shown.
func (h *SettingsHandler) shown(r *http.Request, s *settingReader, c *config.Config, info config.KeyInfo, lv settingsLevel,
	overrides map[string]json.RawMessage) (settings.TenantView, any, error) {
	v, err := h.inEffect(r, c, info.Key, lv)
	if err != nil {
		return settings.TenantView{}, nil, err
	}
	value, err := s.value(v, info, overrides)
	return v, value, err
}

// value is the effective value of a key in v as the caller may read it
// (renderEffective): a server-admin all of it, a tenant-admin without the
// names of other tenants and of scopes it does not know (knows). What its own
// row says it reads as written, and a compiled default is no secret. An error
// means that the scopes could not be read.
func (s *settingReader) value(view settings.TenantView, info config.KeyInfo, overrides map[string]json.RawMessage) (any, error) {
	v := renderEffective(view.Config, info, overrides)
	naming, source := settingNames[info.Key], view.Config.Source(info.Key)
	if naming == 0 || s.ar.IsServerAdmin() || apiSource(source) == "default" {
		return v, nil
	}
	ownRow := source == config.SourceTenant
	if ownRow {
		foreign, err := s.foreign()
		if err != nil {
			return nil, err
		}
		ownRow = !foreign
	}
	switch v := v.(type) {
	case config.ScopeFloor:
		// Merged per scope (config.MergeMax), so the levels of the tenant's
		// rows are taken from the rows, the strictest per scope: each of them
		// binds the tenant's keys, whichever of its scopes it lies at
		// (settings.KeyFloor).
		var own config.ScopeFloor
		if ownRow {
			own = strictestOf(view.Rows)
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

// strictestOf is the strictest level per scope that rows, rows on the scope
// floor, name.
func strictestOf(rows []settings.TenantRow) config.ScopeFloor {
	out := config.ScopeFloor{}
	for _, row := range rows {
		floor, _ := row.Value.(config.ScopeFloor)
		for scope, level := range floor {
			out[scope] = backends.MaxSensitivity(out.Apply(backends.SensPublic, scope), level)
		}
	}
	return out
}

// floor is the effective floor f without the scopes the caller does not know.
// One that own names, a row of its tenant, is there with the level of own: that
// the operator holds a higher one there would tell that the scope exists. Whether f
// has it is not asked: f can be the generation from before the row was written,
// and then only the operator's floor has it there.
func (s *settingReader) floor(f, own config.ScopeFloor) (config.ScopeFloor, error) {
	out := config.ScopeFloor{}
	maps.Copy(out, own)
	for scope, level := range f {
		ok, err := s.knows(scope)
		if err != nil {
			return nil, err
		}
		if ok {
			out[scope] = level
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
// They are the history of the row at the scope shown, so the scopes a value
// names are what its tenant wrote there; at a home scope of another tenant the
// values are left out.
func (s *settingReader) history(key string, audit []store.SettingAudit) ([]store.SettingAudit, error) {
	audit = maskServerAdmins(s.ar, audit)
	naming := settingNames[key]
	if naming == 0 || len(audit) == 0 || s.ar.IsServerAdmin() {
		return audit, nil
	}
	foreign, err := s.foreign()
	if err != nil {
		return nil, err
	}
	for i := range audit {
		for _, v := range []*json.RawMessage{&audit[i].OldValue, &audit[i].NewValue} {
			switch {
			case len(*v) == 0:
			case naming == namesTenants:
				list, _ := settings.ScalarValue(*v) // no scalar names nobody
				*v, _ = json.Marshal(s.ownTenant(list))
			case foreign:
				*v = nil
			}
		}
	}
	return audit, nil
}

// issues are the findings of a build that the warnings of a PUT may quote. One
// on a key of settingNames quotes the row it is about. For a tenant-admin that
// row is not the written one (which took effect, writeRefused) but the
// operator's or one that was there before, and this write changed neither.
func (s *settingReader) issues(found []config.Issue) []config.Issue {
	if s.ar.IsServerAdmin() {
		return found
	}
	return slices.DeleteFunc(slices.Clone(found), func(is config.Issue) bool { return settingNames[is.Field] != 0 })
}
