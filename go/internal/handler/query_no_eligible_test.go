package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
)

// Issue #750: in a start that did not read the settings, and beside a settings
// row on pool.default_query_sensitivity that does not take effect, a question
// counts as credentials. Without an embed backend that takes credentials the
// query answered `500 embedding failed`, which says nothing of the cause. It
// answers what the synthesis step answers for an empty chain, and names why
// the level holds where neither the request nor a setting set it. A request
// that names a level below the key's _global value gets the level its question
// is held at, not the one it named, and the reason where that value is unknown.
// Where the _global value itself is credentials, no reason beside a refused row
// of the tenant: the level stays when that row is fixed.
func TestQueryWithoutAnEligibleEmbedBackendSaysWhatIsMissing(t *testing.T) {
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	envCfg, envIssues := config.FromEnv()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	unread, _ := settings.Bootstrap(ended, brokenPool(t), envCfg, envIssues)
	refused, _ := config.Build([]config.Override{{Key: defaultQuerySensKey, Refused: true}}, nil)
	tenantRow := config.Override{Key: defaultQuerySensKey, Raise: true, Refused: true}
	tenantRefused, _ := config.Build([]config.Override{{Key: defaultQuerySensKey, Value: "internal"}, tenantRow}, nil)
	tenantRefusedUnderCredentials, _ := config.Build([]config.Override{{Key: defaultQuerySensKey, Value: "credentials"}, tenantRow}, nil)
	bothRefused, _ := config.Build([]config.Override{{Key: defaultQuerySensKey, Refused: true}, tenantRow}, nil)
	for _, c := range []struct {
		name, body string
		cfg        *config.Config
		required   backends.Sensitivity
		says       string // of the error; "" for none
	}{
		{"settings_unread", `{"query":"alpha bravo"}`, unread, backends.SensCredentials, "the settings were not read at start"},
		{"row_refused", `{"query":"alpha bravo"}`, refused, backends.SensCredentials, "a settings row on pool.default_query_sensitivity does not take effect"},
		{"the_requests_level", `{"query":"alpha bravo","sensitivity":"credentials"}`, unread, backends.SensCredentials, ""},
		{"the_settings_level", `{"query":"alpha bravo"}`, envCfg, backends.SensPersonal, ""},
		{"named_below_the_settings_level", `{"query":"alpha bravo","sensitivity":"public"}`, envCfg, backends.SensPersonal, ""},
		{"named_beside_settings_unread", `{"query":"alpha bravo","sensitivity":"public"}`, unread, backends.SensCredentials, "the settings were not read at start"},
		{"named_beside_row_refused", `{"query":"alpha bravo","sensitivity":"personal"}`, refused, backends.SensCredentials, "a settings row on pool.default_query_sensitivity does not take effect"},
		{"named_beside_the_tenants_row_refused", `{"query":"alpha bravo","sensitivity":"public"}`, tenantRefused, backends.SensInternal, ""},
		{"nothing_named_beside_the_tenants_row_refused", `{"query":"alpha bravo"}`, tenantRefused, backends.SensCredentials, "a settings row on pool.default_query_sensitivity does not take effect"},
		{"named_beside_the_tenants_row_refused_under_credentials", `{"query":"alpha bravo","sensitivity":"public"}`, tenantRefusedUnderCredentials, backends.SensCredentials, ""},
		{"nothing_named_beside_the_tenants_row_refused_under_credentials", `{"query":"alpha bravo"}`, tenantRefusedUnderCredentials, backends.SensCredentials, ""},
		{"named_beside_both_rows_refused", `{"query":"alpha bravo","sensitivity":"public"}`, bothRefused, backends.SensCredentials, "a settings row on pool.default_query_sensitivity does not take effect"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, hits := fakeEmbedServer(t)
			pool := backends.NewPool(nil, nil)
			trust := backends.TrustNoCredentials
			switch c.required {
			case backends.SensPersonal:
				trust = backends.TrustNonPersonal
			case backends.SensInternal:
				trust = backends.TrustPublic
			}
			pool.SeedSnapshotForTest([]backends.Backend{{
				ID: "e", Name: "secret-row-name", Host: srv.URL, Protocol: backends.ProtocolOllama, Model: "m",
				Trust: trust, Enabled: true, Priority: 1, Roles: []string{backends.RoleEmbed},
			}})
			h := NewQueryHandler(brokenPool(t), config.NewStore(c.cfg), pool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
			rec := httptest.NewRecorder()
			h.HandleQuery(rec, authedQueryRequest(c.body))

			var got struct {
				Success  *bool  `json:"success"`
				Code     string `json:"error_code"`
				Role     string `json:"role"`
				Required string `json:"required_sensitivity"`
				Error    string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("body %q: %v", rec.Body.String(), err)
			}
			if rec.Code != http.StatusServiceUnavailable || got.Success == nil || *got.Success || got.Code != "no_eligible_backend" ||
				got.Role != backends.RoleEmbed || got.Required != string(c.required) {
				t.Errorf("status %d, body %s; want 503 no_eligible_backend for embed at %s", rec.Code, rec.Body.String(), c.required)
			}
			if (c.says == "") != (got.Error == "") || !strings.Contains(got.Error, c.says) {
				t.Errorf("error %q, want it to say %q", got.Error, c.says)
			}
			if strings.Contains(rec.Body.String(), "secret-row-name") || hits.Load() != 0 {
				t.Errorf("body %s after %d embed calls; want no row named and no call", rec.Body.String(), hits.Load())
			}
		})
	}
}
