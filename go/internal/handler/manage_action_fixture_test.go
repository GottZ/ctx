package handler

import (
	"encoding/json"
	"testing"
)

// manageActionFixture is the /api/manage contract, PINNED FROM THE PRE-TABLE
// TREE (T03-11, root 7b30b9e1) before the dispatch switch was replaced by
// manageActions. It is deliberately a hand-written list, NOT derived from the
// production table: a fixture generated from the thing it guards proves
// nothing (design/03 §5.4 Bruchpfad 1 — "aus dem Ist-Stand extrahiert und
// gepinnt, nicht aus der neuen Tabelle abgeleitet").
//
// Three columns, three different failure modes:
//
//   - action: the enumeration. A row that disappears from manageActions is an
//     action that answers 400 instead of its handler (§5.4 Bruchpfad 1).
//   - data + tier: the privilege map. The tier is a function of (action,
//     data shape), not of the action name alone — dream-mode, gaming-mode and
//     eject-mode gate only their MUTATING shape (context_manage.go:611-613 /
//     :635-647 in the pre-table tree), so they carry TWO rows each. The tiers
//     were pinned by running this fixture against the OLD actionTier(req)
//     resolver, which is why the eleven actions that had no explicit arm back
//     then (they fell through to the fail-open default) appear here as
//     tierOpen: their behaviour is unchanged, their classification is now
//     deliberate instead of a fall-through (§5.4 Bruchpfad 2).
//   - handler: the routing. An adapter closure calling the wrong handler
//     compiles cleanly (§5.4 Bruchpfad 5); manage_table_gate_test.go reads the
//     handler names back out of manage_table.go's AST and compares them here.
type manageActionFixtureRow struct {
	action  string
	data    string // raw req.Data for the tier probe; "" = field absent
	tier    adminTier
	handler string // the *ManageHandler method the dispatch chain reaches
}

var manageActionFixture = []manageActionFixtureRow{
	{"api-key-create", "", tierTenantAdmin, "handleApiKeyCreate"},
	{"api-key-delete", "", tierTenantAdmin, "handleApiKeyDelete"},
	{"api-key-list", "", tierTenantAdmin, "handleApiKeyList"},
	{"api-key-update", "", tierTenantAdmin, "handleApiKeyUpdate"},
	{"backend-create", "", tierTenantAdmin, "handleBackendCreate"},
	{"backend-delete", "", tierTenantAdmin, "handleBackendDelete"},
	{"backend-list", "", tierTenantAdmin, "handleBackendList"},
	{"backend-reorder", "", tierTenantAdmin, "handleBackendReorder"},
	{"backend-test", "", tierServerAdmin, "handleBackendTest"},
	{"backend-update", "", tierTenantAdmin, "handleBackendUpdate"},
	{"block-grant-create", "", tierServerAdmin, "handleBlockGrantCreate"},
	{"block-grant-list", "", tierServerAdmin, "handleBlockGrantList"},
	{"block-grant-revoke", "", tierServerAdmin, "handleBlockGrantRevoke"},
	{"blocks-audit-start", "", tierServerAdmin, "handleBlocksAuditStart"},
	{"blocks-audit-status", "", tierServerAdmin, "handleBlocksAuditStatus"},
	{"blocks-classify-start", "", tierServerAdmin, "handleBlocksClassifyStart"},
	{"blocks-classify-status", "", tierServerAdmin, "handleBlocksClassifyStatus"},
	{"blocks-dates-start", "", tierServerAdmin, "handleBlocksDatesStart"},
	{"blocks-dates-status", "", tierServerAdmin, "handleBlocksDatesStatus"},
	// call-archive-apply (#698): it rewrites files that hold every tenant's calls.
	{"call-archive-apply", "", tierServerAdmin, "handleCallArchiveApply"},
	// call-archive-clear (#677): own tenant or owned scope, by the purge's
	// reader rule; a server-admin any.
	{"call-archive-clear", "", tierTenantAdmin, "handleCallArchiveClear"},
	// call-archive-offload and -offline (#698): a file holds every tenant's calls.
	{"call-archive-offline", "", tierServerAdmin, "handleCallArchiveOffline"},
	{"call-archive-offload", "", tierServerAdmin, "handleCallArchiveOffload"},
	// call-archive-report (#698): the files name every tenant in them.
	{"call-archive-report", "", tierServerAdmin, "handleCallArchiveReport"},
	{"call-archive-store-retire", "", tierServerAdmin, "handleCallArchiveStoreRetire"},
	{"delete", "", tierOpen, "handleDelete"},
	{"disable-profile-create", "", tierTenantAdmin, "handleDisableProfileCreate"},
	{"disable-profile-delete", "", tierTenantAdmin, "handleDisableProfileDelete"},
	{"disable-profile-list", "", tierTenantAdmin, "handleDisableProfileList"},
	{"disable-profile-toggle", "", tierTenantAdmin, "handleDisableProfileToggle"},
	{"disable-profile-update", "", tierTenantAdmin, "handleDisableProfileUpdate"},
	{"dream-backoff-restamp", "", tierTenantAdmin, "handleDreamBackoffRestamp"},
	{"dream-link-resolve", "", tierOpen, "handleDreamLinkResolve"},
	// dream-mode: read shape open, mutating shape server-admin
	// (isDreamModeMutation, context_manage.go).
	{"dream-mode", "", tierOpen, "handleDreamMode"},
	{"dream-mode", `{"mode":"off"}`, tierServerAdmin, "handleDreamMode"},
	{"dream-review", "", tierOpen, "handleDreamReview"},
	{"dream-stats", "", tierOpen, "handleDreamStats"},
	// eject-mode / gaming-mode: same read/write split, isGamingModeMutation.
	{"eject-mode", `{}`, tierOpen, "handleGamingMode"},
	{"eject-mode", `{"mode":"on"}`, tierServerAdmin, "handleGamingMode"},
	{"embed-backfill-release", "", tierTenantAdmin, "handleEmbedBackfillRelease"},
	{"embed-migration-abort", "", tierServerAdmin, "handleEmbedMigrationAbort"},
	{"embed-migration-calibrate", "", tierServerAdmin, "handleEmbedMigrationCalibrate"},
	{"embed-migration-cleanup", "", tierServerAdmin, "handleEmbedMigrationCleanup"},
	{"embed-migration-confirm", "", tierServerAdmin, "handleEmbedMigrationConfirm"},
	{"embed-migration-create", "", tierServerAdmin, "handleEmbedMigrationCreate"},
	{"embed-migration-failures", "", tierServerAdmin, "handleEmbedMigrationFailures"},
	{"embed-migration-models", "", tierServerAdmin, "handleEmbedMigrationModels"},
	// embed-migration-pause is the one row whose handler takes derived
	// PARAMETERS (running → paused): the pre-table tree derived them in
	// dispatchEmbedMigrationAction, the table derives them in the row.
	{"embed-migration-pause", "", tierServerAdmin, "handleEmbedMigrationTransition"},
	{"embed-migration-purge", "", tierServerAdmin, "handleEmbedMigrationPurge"},
	{"embed-migration-query-prefix", "", tierServerAdmin, "handleEmbedMigrationQueryPrefix"},
	{"embed-migration-register", "", tierServerAdmin, "handleEmbedMigrationRegister"},
	{"embed-migration-resume", "", tierServerAdmin, "handleEmbedMigrationResume"},
	{"embed-migration-rollback", "", tierServerAdmin, "handleEmbedMigrationRollback"},
	// #669: the serving model of a store without vectors — NEW surface,
	// server-admin like the embed-migration family.
	{"embed-migration-serving", "", tierServerAdmin, "handleEmbedMigrationServing"},
	{"embed-migration-status", "", tierServerAdmin, "handleEmbedMigrationStatus"},
	// #509: the way out of a conflict flag and of a forge stamp that went
	// back — NEW surface, tenant-admin like the sync family.
	{"forge-conflict-list", "", tierTenantAdmin, "handleForgeConflictList"},
	{"forge-conflict-resolve", "", tierTenantAdmin, "handleForgeConflictResolve"},
	{"forge-stamp-reset", "", tierTenantAdmin, "handleForgeStampReset"},
	{"forge-sync-start", "", tierTenantAdmin, "handleForgeSyncStart"},
	{"forge-sync-status", "", tierTenantAdmin, "handleForgeSyncStatus"},
	{"forge-token-set", "", tierTenantAdmin, "handleForgeTokenSet"},
	{"gaming-mode", `{}`, tierOpen, "handleGamingMode"},
	{"gaming-mode", `{"mode":"on"}`, tierServerAdmin, "handleGamingMode"},
	// gateway-limits-* (W06-15, design/06 §4.3): tenant-admin tier with the
	// field tiers in the handler.
	{"gateway-limits-delete", "", tierTenantAdmin, "handleGatewayLimitsDelete"},
	{"gateway-limits-get", "", tierTenantAdmin, "handleGatewayLimitsGet"},
	{"gateway-limits-set", "", tierTenantAdmin, "handleGatewayLimitsSet"},
	{"get", "", tierOpen, "handleGet"},
	{"guard-list", "", tierOpen, "handleGuardList"},
	{"guard-resolve", "", tierOpen, "handleGuardResolve"},
	{"guard-stats", "", tierOpen, "handleGuardStats"},
	{"issue-comment-create", "", tierOpen, "handleIssueCommentCreate"},
	{"issue-create", "", tierOpen, "handleIssueCreate"},
	{"issue-get", "", tierOpen, "handleIssueGet"},
	{"issue-link-create", "", tierOpen, "handleIssueLinkCreate"},
	{"issue-link-delete", "", tierOpen, "handleIssueLinkDelete"},
	{"issue-list", "", tierOpen, "handleIssueList"},
	{"issue-update", "", tierOpen, "handleIssueUpdate"},
	// Achse 02 C-3: a set of scopes and keys in one transaction — NEW surface,
	// tenant-admin with scope-create's and api-key-create's tenant gates.
	{"keyset-provision", "", tierTenantAdmin, "handleKeysetProvision"},
	{"list-categories", "", tierOpen, "handleListCategories"},
	{"list-meta", "", tierOpen, "handleListMeta"},
	{"mcp-client-create", "", tierServerAdmin, "handleMCPClientCreate"},
	{"mcp-client-delete", "", tierServerAdmin, "handleMCPClientDelete"},
	{"mcp-client-list", "", tierServerAdmin, "handleMCPClientList"},
	// model-alias-* (W02-04, design/02 §4.4.2): tenant-admin tier with the
	// field tiers in the handler (_global and foreign scopes 404-equivalent,
	// lowering a sensitivity server-admin + confirm).
	{"model-alias-create", "", tierTenantAdmin, "handleModelAliasCreate"},
	{"model-alias-delete", "", tierTenantAdmin, "handleModelAliasDelete"},
	{"model-alias-list", "", tierTenantAdmin, "handleModelAliasList"},
	{"model-alias-preview", "", tierServerAdmin, "handleModelAliasPreview"},
	{"model-alias-update", "", tierTenantAdmin, "handleModelAliasUpdate"},
	// W01-5: the model consumer administration — NEW surface, not pre-table
	// (design/01 §4.6). Granting a credential is tierSelfService, reading and
	// revoking tierTenantAdmin; the field tiers live in the handlers.
	{"model-consumer-create", "", tierSelfService, "handleModelConsumerCreate"},
	{"model-consumer-delete", "", tierTenantAdmin, "handleModelConsumerDelete"},
	{"model-consumer-get", "", tierTenantAdmin, "handleModelConsumerGet"},
	{"model-consumer-list", "", tierTenantAdmin, "handleModelConsumerList"},
	{"model-consumer-update", "", tierTenantAdmin, "handleModelConsumerUpdate"},
	{"model-key-history", "", tierTenantAdmin, "handleModelKeyHistory"},
	{"model-key-revoke", "", tierTenantAdmin, "handleModelKeyRevoke"},
	{"model-key-rotate", "", tierSelfService, "handleModelKeyRotate"},
	{"model-recording-consumers", "", tierServerAdmin, "handleModelRecordingConsumers"},
	{"model-recording-get", "", tierServerAdmin, "handleModelRecordingGet"},
	{"model-recording-list", "", tierServerAdmin, "handleModelRecordingList"},
	{"model-recording-read", "", tierServerAdmin, "handleModelRecordingRead"},
	{"model-recording-translate", "", tierServerAdmin, "handleModelRecordingTranslate"},
	{"oauth-identity-link", "", tierServerAdmin, "handleOAuthIdentityLink"},
	{"oauth-identity-list", "", tierServerAdmin, "handleOAuthIdentityList"},
	{"oauth-identity-unlink", "", tierServerAdmin, "handleOAuthIdentityUnlink"},
	{"oauth-provider-create", "", tierServerAdmin, "handleOAuthProviderCreate"},
	{"oauth-provider-delete", "", tierServerAdmin, "handleOAuthProviderDelete"},
	{"oauth-provider-list", "", tierServerAdmin, "handleOAuthProviderList"},
	{"overview-rebuild-start", "", tierServerAdmin, "handleOverviewRebuildStart"},
	{"project-provision", "", tierServerAdmin, "handleProjectProvision"},
	// #202: the scope purge — NEW surface, tenant-admin with the store's
	// reader rule binding it to the caller's own tenant.
	{"purge", "", tierTenantAdmin, "handlePurge"},
	{"scope-create", "", tierTenantAdmin, "handleScopeCreate"},
	{"scope-list", "", tierTenantAdmin, "handleScopeList"},
	{"scope-overview", "", tierServerAdmin, "handleScopeOverview"},
	{"stats", "", tierOpen, "handleStats"},
	{"stats-reconcile", "", tierServerAdmin, "handleStatsReconcile"},
	{"tenant-create", "", tierServerAdmin, "handleTenantCreate"},
	{"tenant-delete", "", tierServerAdmin, "handleTenantDelete"},
	{"tenant-get", "", tierServerAdmin, "handleTenantGet"},
	{"tenant-grant-create", "", tierServerAdmin, "handleTenantGrantCreate"},
	{"tenant-grant-delete", "", tierServerAdmin, "handleTenantGrantDelete"},
	{"tenant-grant-list", "", tierServerAdmin, "handleTenantGrantList"},
	{"tenant-limit-set", "", tierServerAdmin, "handleTenantLimitSet"},
	{"tenant-list", "", tierServerAdmin, "handleTenantList"},
	{"tenant-quota-get", "", tierTenantAdmin, "handleTenantQuotaGet"},
	{"tenant-quota-set", "", tierServerAdmin, "handleTenantQuotaSet"},
	{"tenant-update", "", tierServerAdmin, "handleTenantUpdate"},
	{"tenant-usage-get", "", tierTenantAdmin, "handleTenantUsageGet"},
	{"type-create", "", tierServerAdmin, "handleTypeCreate"},
	{"type-delete", "", tierServerAdmin, "handleTypeDelete"},
	{"type-get", "", tierOpen, "handleTypeGet"},
	{"type-list", "", tierOpen, "handleTypeList"},
	{"type-update", "", tierServerAdmin, "handleTypeUpdate"},
	{"update", "", tierOpen, "handleUpdate"},
}

// fixtureActionNames is the deduplicated enumeration (127 names: the 89 of the
// pre-table tree plus the four model alias actions of W02-04, the eight model
// consumer actions of W01-5, the three gateway limits actions of W06-15,
// model-alias-preview of W05-04, purge of #202, stats-reconcile of #266, the
// three forge conflict actions of #509, embed-backfill-release of #236 and
// the five model-recording actions of #575, server-admin only, and
// keyset-provision of Achse 02 C-3, the three embed model register actions of
// harrier wave 1, embed-migration-calibrate of migration 202,
// embed-migration-serving of #669, call-archive-clear of #677, the two date
// pass actions of #451 and call-archive-report, call-archive-offload,
// call-archive-apply and call-archive-offline of #698; three actions carry two
// rows for their two data shapes).
func fixtureActionNames() map[string]struct{} {
	names := make(map[string]struct{}, len(manageActionFixture))
	for _, row := range manageActionFixture {
		names[row.action] = struct{}{}
	}
	return names
}

// TestManageActionFixture_Shape guards the fixture itself: 130 distinct actions
// in 133 rows, alphabetically ordered so a merge conflict is a real conflict.
func TestManageActionFixture_Shape(t *testing.T) {
	if got := len(manageActionFixture); got != 133 {
		t.Fatalf("fixture rows = %d, want 133 (130 actions, three of them twice)", got)
	}
	if got := len(fixtureActionNames()); got != 130 {
		t.Fatalf("fixture actions = %d, want 130", got)
	}
	for i := 1; i < len(manageActionFixture); i++ {
		if manageActionFixture[i-1].action > manageActionFixture[i].action {
			t.Errorf("fixture not sorted at row %d: %q after %q",
				i, manageActionFixture[i].action, manageActionFixture[i-1].action)
		}
	}
}

// TestManageActionFixture_TierEquivalence is the (Action, Data-Shape) → Tier
// equivalence gate (design/03 §5.4 Bruchpfad 2). It ran GREEN against the
// pre-table resolver (root 7b30b9e1, actionTierExplicit's 211-line switch) and
// must stay green against the table lookup — that is the whole point: the
// fixture is the bridge between the two implementations.
func TestManageActionFixture_TierEquivalence(t *testing.T) {
	for _, row := range manageActionFixture {
		req := manageRequest{Action: row.action}
		if row.data != "" {
			req.Data = json.RawMessage(row.data)
		}
		if got := actionTier(req); got != row.tier {
			t.Errorf("actionTier(%q, data=%q) = %d, want %d",
				row.action, row.data, got, row.tier)
		}
	}
}
