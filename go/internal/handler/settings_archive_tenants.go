package handler

import (
	"slices"
	"strings"

	"github.com/GottZ/ctx/internal/auth"
)

// ownTenantOnly is the value of a settings key as the caller ar may read it.
// archive.tenants lists every tenant whose calls the archive records, and a
// tenant-admin reads the settings too: it sees its own tenant's id when the
// list has it, and nothing otherwise — whether its own calls are recorded,
// and nothing about another tenant (#698 point 18). A server-admin reads the
// list, and every other key stays as it is.
func ownTenantOnly(ar *auth.AuthResult, key string, value any) any {
	list, ok := value.(string)
	if key != "archive.tenants" || !ok || ar.IsServerAdmin() {
		return value
	}
	if ar == nil || ar.TenantID == "" {
		return ""
	}
	own := func(id string) bool { return strings.EqualFold(strings.TrimSpace(id), ar.TenantID) }
	if !slices.ContainsFunc(strings.Split(list, ","), own) {
		return ""
	}
	return ar.TenantID
}
