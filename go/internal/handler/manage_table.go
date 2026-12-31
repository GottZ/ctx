// Dispatch table of POST /api/manage — the SINGLE source of routing and admin
// tier for all 110 manage actions (T03-11, design/03 §4.11). It replaces a
// three-level construct: an 18-arm switch in HandleManage, fifteen
// dispatch*Action fan-out methods, and a 211-line parallel tier classifier.
// In that construct every action existed two to four times (routing arm,
// sub-dispatcher arm, sub-sub-dispatcher arm, tier arm), and the two
// structures had to agree by hand — a dispatch arm added without a tier entry
// inherited the fail-open default silently.
//
// The form is taken from blobActions (blob.go), not invented here: a method
// expression signature so a row can name its handler directly, tier and
// routing in the SAME row, one enforcer that reads the row, and handleManage
// with an INJECTED table as the seam the wiring probe dispatches through.
package handler

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/embedmigration"
)

// manageActionFunc is the uniform shape of a /api/manage action handler. It is
// a METHOD EXPRESSION signature (the receiver is the first parameter), like
// blobActionFunc: a row can then name the existing method directly, with no
// place to drift away from the method it claims to call.
//
// Only 49 of the 89 original target handlers already carry this exact shape; the rest
// take a subset (no AuthResult, no manageRequest, neither) or derive a
// parameter. Those rows wrap the method expression in one of the adapters
// below — the adapter takes the method as a VALUE, so the handler name still
// stands in the row and the AST identity gate (manage_table_gate_test.go) can
// read it back out.
type manageActionFunc func(*ManageHandler, http.ResponseWriter, *http.Request, *auth.AuthResult, manageRequest)

// manageAction binds ONE dispatchable manage action to its admin tier and its
// handler.
//
// tier vs. tierFn: for 94 actions the tier is a function of the action name
// alone and lives in the tier column. For dream-mode, gaming-mode and
// eject-mode it is a function of (action, data shape) — only the MUTATING
// shape is gated, reading the current mode stays open to every valid key
// (isDreamModeMutation / isGamingModeMutation). A static column cannot carry
// that: tierServerAdmin would 403 a non-admin's status read, tierOpen would
// let any valid key flip the global egress topology. Those three rows set
// tierFn instead and call the existing predicates — the predicates do not
// move, they are only called from the row.
//
// A row must set exactly one of them. A row that sets NEITHER resolves to
// tierUnset and is refused with a 500 (see enforceManageActionTier) — the
// zero value of adminTier used to be tierOpen, which made a forgotten tier
// admit every valid key silently.
//
// reads marks an action that only reads: nothing it runs on the request's
// context writes, books, calls a model or takes a lock that outlives its own
// read, in any shape of its request.
// Such an action ends once its answer can no longer be written
// (answer_deadline.go). An action that reads in one shape and writes in
// another, or audits its read before it answers, stays without the mark and
// runs to its end.
//
// ownTenant marks an action of a tenant admin whose payload names what it
// works on and whose handler holds that to the key's own tenant, wherever the
// key is homed. Every other action of a tenant admin that is not marked reads
// writes at the caller's home scope (dream-backoff-restamp at its allowed
// scopes as well), so the dispatcher asks administersHome first
// (configuresHome). A row that forgets the mark refuses a key homed in a scope
// of another tenant too much, never too little.
type manageAction struct {
	tier      adminTier
	tierFn    func(manageRequest) adminTier
	reads     bool
	ownTenant bool
	handle    manageActionFunc
}

// configuresHome reports whether the action, run at tier, writes at the
// caller's home scope.
func (a manageAction) configuresHome(tier adminTier) bool {
	return (tier == tierTenantAdmin || tier == tierSelfService) && !a.reads && !a.ownTenant
}

// dropAuth adapts a handler that takes no AuthResult (it reads what it needs
// from the request context, or needs none).
func dropAuth(fn func(*ManageHandler, http.ResponseWriter, *http.Request, manageRequest)) manageActionFunc {
	return func(h *ManageHandler, w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
		fn(h, w, r, req)
	}
}

// dropReq adapts a handler that takes no manageRequest (its action carries no
// payload).
func dropReq(fn func(*ManageHandler, http.ResponseWriter, *http.Request, *auth.AuthResult)) manageActionFunc {
	return func(h *ManageHandler, w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, _ manageRequest) {
		fn(h, w, r, ar)
	}
}

// dropAuthReq adapts a handler that takes neither.
func dropAuthReq(fn func(*ManageHandler, http.ResponseWriter, *http.Request)) manageActionFunc {
	return func(h *ManageHandler, w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, _ manageRequest) {
		fn(h, w, r)
	}
}

// onlyWriter adapts a handler that takes the ResponseWriter alone.
func onlyWriter(fn func(*ManageHandler, http.ResponseWriter)) manageActionFunc {
	return func(h *ManageHandler, w http.ResponseWriter, _ *http.Request, _ *auth.AuthResult, _ manageRequest) {
		fn(h, w)
	}
}

// forgeGated adapts a forge-* handler and keeps the vestibule the removed
// dispatchForgeAction ran before its switch: without a wired sync engine the
// family answers 503 with this exact text, unchanged.
func forgeGated(fn func(*ManageHandler, http.ResponseWriter, *http.Request, manageRequest)) manageActionFunc {
	return func(h *ManageHandler, w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
		if h.forge == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"success": false, "error": "Sync engine not enabled"})
			return
		}
		fn(h, w, r, req)
	}
}

// forgeResolverGated adapts a forge-conflict-*/forge-stamp-reset handler
// (issue #509) and keeps the forge family's vestibule: without a wired
// resolve surface the action answers 503 with forgeGated's text.
func forgeResolverGated(fn manageActionFunc) manageActionFunc {
	return func(h *ManageHandler, w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
		if h.forgeResolver == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"success": false, "error": "Sync engine not enabled"})
			return
		}
		fn(h, w, r, ar, req)
	}
}

// withTransition adapts the one handler that takes DERIVED parameters. The
// removed dispatchEmbedMigrationAction mapped an action name to a status
// transition (embed-migration-pause ⇒ running → paused); the mapping now lives
// in the row that declares the action, its only place. Written as an adapter
// rather than a bespoke closure so this row, like the other 88, names its
// handler in the row itself. (The other nine embed-migration-* actions have
// their own handlers: resume reads the CURRENT status, so it has no fixed
// `from` to derive.)
func withTransition(
	fn func(*ManageHandler, http.ResponseWriter, *http.Request, manageRequest, embedmigration.Status, embedmigration.Status),
	from, to embedmigration.Status,
) manageActionFunc {
	return func(h *ManageHandler, w http.ResponseWriter, r *http.Request, _ *auth.AuthResult, req manageRequest) {
		fn(h, w, r, req, from, to)
	}
}

// dreamModeTier / gamingModeTier are the two shape-dependent tier rules. They
// call the existing predicates; the read/write split and its rationale stay
// where they were documented (isDreamModeMutation, isGamingModeMutation).
func dreamModeTier(req manageRequest) adminTier {
	if isDreamModeMutation(req) {
		return tierServerAdmin
	}
	return tierOpen
}

func gamingModeTier(req manageRequest) adminTier {
	if isGamingModeMutation(req) {
		return tierServerAdmin
	}
	return tierOpen
}

// manageActions is the dispatch table: 130 actions (89 pre-table + the four model alias actions of W02-04 + the eight model consumer actions of W01-5 + the three gateway limits actions of W06-15 + model-alias-preview of W05-04 + purge of #202 + stats-reconcile of #266 + the three forge conflict actions of #509 + embed-backfill-release of #236 + the five model-recording actions of #575 + keyset-provision of Achse 02 C-3 + the three embed model register actions of harrier wave 1 + embed-migration-calibrate of migration 202 + embed-migration-serving of #669 + call-archive-clear of #677 + the two date pass actions of #451 + call-archive-report, call-archive-offload, call-archive-apply, call-archive-offline and call-archive-store-retire of #698), alphabetical, one row each.
//
// The tiers are the pre-table behaviour, action for action — this wave routes
// differently, it does not re-cut permissions.
//
// The policy behind the column (MT T25, 05-A8, design 05 §4.4) is unchanged:
// tierTenantAdmin is granted ONLY to actions whose handlers are ALREADY
// tenant-isolated — the api-key family (T22 scope→tenant, T23 own-tenant list
// filter, T24 404-no-oracle delete), the backend CRUD (T37 scope predicate),
// the disable-profile family, the own reads (tenant-quota-get,
// tenant-usage-get), the own-namespace scope provisioning, the forge family
// (ownsProject), the model-alias family (store scope predicate + handler
// field tiers, W02-04), purge (the store's PurgeQuery reader rule, #202) and
// embed-backfill-release (the store's BackfillRelease reader rule, #236). Every other gated action stays server-admin, because its
// handler carries no tenant filter — admitting a tenant-admin there would be
// fail-OPEN. tenant-*/tenant-grant-*/block-grant-* are operator actions by
// nature; the dream/gaming mutations are server-global by design (scheduler
// goroutine set / physical GPU lock). Read/write asymmetry is deliberate where
// it appears: quota-get and usage-get are tenant-admin, quota-set and
// limit-set are not — an operator ceiling a tenant could raise is no ceiling.
//
// The eight model-consumer-*/model-key-* rows (W01-5, design/01 §4.6) are a
// new surface, not pre-table behaviour: granting a new credential
// (model-consumer-create, model-key-rotate) is tierSelfService, reading,
// narrowing and revoking tierTenantAdmin — their handlers carry the tenant
// binding (the store's consumer join, V-01-g) and the field tiers of
// model-consumer-update.
//
// Eleven rows deserve a note:
// stats, get, list-categories, list-meta, update, delete, guard-list,
// guard-stats, guard-resolve, dream-stats and dream-review had NO explicit
// tier arm before and reached tierOpen through the classifier's fail-open
// default. They are tierOpen here as well — same behaviour, but now a
// deliberate classification instead of a fall-through, which is what makes
// the enumeration gate meaningful.
var manageActions = map[string]manageAction{
	"api-key-create":         {tier: tierTenantAdmin, ownTenant: true, handle: dropAuth((*ManageHandler).handleApiKeyCreate)},
	"api-key-delete":         {tier: tierTenantAdmin, ownTenant: true, handle: dropAuth((*ManageHandler).handleApiKeyDelete)},
	"api-key-list":           {tier: tierTenantAdmin, reads: true, handle: dropAuth((*ManageHandler).handleApiKeyList)},
	"api-key-update":         {tier: tierTenantAdmin, ownTenant: true, handle: dropAuth((*ManageHandler).handleApiKeyUpdate)},
	"backend-create":         {tier: tierTenantAdmin, handle: (*ManageHandler).handleBackendCreate},
	"backend-delete":         {tier: tierTenantAdmin, handle: (*ManageHandler).handleBackendDelete},
	"backend-list":           {tier: tierTenantAdmin, reads: true, handle: (*ManageHandler).handleBackendList},
	"backend-reorder":        {tier: tierTenantAdmin, handle: (*ManageHandler).handleBackendReorder},
	"backend-test":           {tier: tierServerAdmin, handle: (*ManageHandler).handleBackendTest},
	"backend-update":         {tier: tierTenantAdmin, handle: (*ManageHandler).handleBackendUpdate},
	"block-grant-create":     {tier: tierServerAdmin, handle: (*ManageHandler).handleBlockGrantCreate},
	"block-grant-list":       {tier: tierServerAdmin, reads: true, handle: (*ManageHandler).handleBlockGrantList},
	"block-grant-revoke":     {tier: tierServerAdmin, handle: (*ManageHandler).handleBlockGrantRevoke},
	"blocks-audit-start":     {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleBlocksAuditStart)},
	"blocks-audit-status":    {tier: tierServerAdmin, reads: true, handle: dropAuthReq((*ManageHandler).handleBlocksAuditStatus)},
	"blocks-classify-start":  {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleBlocksClassifyStart)},
	"blocks-classify-status": {tier: tierServerAdmin, reads: true, handle: dropAuthReq((*ManageHandler).handleBlocksClassifyStatus)},
	"blocks-dates-start":     {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleBlocksDatesStart)},
	"blocks-dates-status":    {tier: tierServerAdmin, reads: true, handle: dropAuthReq((*ManageHandler).handleBlocksDatesStatus)},
	// call-archive-apply (#698): it rewrites files that hold every tenant's
	// calls — server-admin only.
	"call-archive-apply": {tier: tierServerAdmin, handle: (*ManageHandler).handleCallArchiveApply},
	// call-archive-clear (#677): the archive rows of the own tenant or of one
	// owned scope (a server-admin: any), by the purge's reader rule.
	"call-archive-clear": {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleCallArchiveClear},
	// call-archive-offline (#698): it says of a file of every tenant's calls where it is — server-admin only.
	"call-archive-offline": {tier: tierServerAdmin, handle: (*ManageHandler).handleCallArchiveOffline},
	// call-archive-offload (#698): a file holds a day of every tenant's calls,
	// and drop takes that day out of the table — server-admin only.
	"call-archive-offload": {tier: tierServerAdmin, handle: (*ManageHandler).handleCallArchiveOffload},
	// call-archive-report (#698): the index of a file names everybody whose
	// calls are in it — server-admin only.
	"call-archive-report": {tier: tierServerAdmin, reads: true, handle: (*ManageHandler).handleCallArchiveReport},
	// call-archive-store-retire (#698): from then on days of every tenant's calls leave
	// the table without a file again — server-admin only.
	"call-archive-store-retire": {tier: tierServerAdmin, handle: (*ManageHandler).handleCallArchiveStoreRetire},
	"delete":                    {tier: tierOpen, handle: (*ManageHandler).handleDelete},
	"disable-profile-create":    {tier: tierTenantAdmin, handle: (*ManageHandler).handleDisableProfileCreate},
	"disable-profile-delete":    {tier: tierTenantAdmin, handle: (*ManageHandler).handleDisableProfileDelete},
	"disable-profile-list":      {tier: tierTenantAdmin, reads: true, handle: dropReq((*ManageHandler).handleDisableProfileList)},
	"disable-profile-toggle":    {tier: tierTenantAdmin, handle: (*ManageHandler).handleDisableProfileToggle},
	"disable-profile-update":    {tier: tierTenantAdmin, handle: (*ManageHandler).handleDisableProfileUpdate},
	"dream-backoff-restamp":     {tier: tierTenantAdmin, handle: dropReq((*ManageHandler).handleDreamBackoffRestamp)},
	"dream-link-resolve":        {tier: tierOpen, handle: (*ManageHandler).handleDreamLinkResolve},
	"dream-mode":                {tierFn: dreamModeTier, handle: dropAuth((*ManageHandler).handleDreamMode)},
	"dream-review":              {tier: tierOpen, reads: true, handle: dropReq((*ManageHandler).handleDreamReview)},
	"dream-stats":               {tier: tierOpen, reads: true, handle: dropReq((*ManageHandler).handleDreamStats)},
	// eject-mode is the canonical shim surface, gaming-mode its shape-compatible
	// alias (AM-7) — one handler, two names, one shape-dependent tier rule.
	"eject-mode":                {tierFn: gamingModeTier, handle: dropAuth((*ManageHandler).handleGamingMode)},
	"embed-backfill-release":    {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleEmbedBackfillRelease},
	"embed-migration-abort":     {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationAbort)},
	"embed-migration-calibrate": {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationCalibrate)},
	"embed-migration-cleanup":   {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationCleanup)},
	"embed-migration-confirm":   {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationConfirm)},
	"embed-migration-create":    {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationCreate)},
	"embed-migration-failures":  {tier: tierServerAdmin, reads: true, handle: dropAuth((*ManageHandler).handleEmbedMigrationFailures)},
	"embed-migration-models":    {tier: tierServerAdmin, reads: true, handle: dropAuthReq((*ManageHandler).handleEmbedMigrationModels)},
	"embed-migration-pause": {tier: tierServerAdmin,
		handle: withTransition((*ManageHandler).handleEmbedMigrationTransition,
			embedmigration.StatusRunning, embedmigration.StatusPaused)},
	"embed-migration-purge":        {tier: tierServerAdmin, handle: dropAuthReq((*ManageHandler).handleEmbedMigrationPurge)},
	"embed-migration-query-prefix": {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationQueryPrefix)},
	"embed-migration-register":     {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationRegister)},
	"embed-migration-resume":       {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationResume)},
	"embed-migration-rollback":     {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationRollback)},
	"embed-migration-serving":      {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationServing)},
	"embed-migration-status":       {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleEmbedMigrationStatus)},
	"forge-conflict-list":          {tier: tierTenantAdmin, reads: true, handle: forgeResolverGated((*ManageHandler).handleForgeConflictList)},
	"forge-conflict-resolve":       {tier: tierTenantAdmin, ownTenant: true, handle: forgeResolverGated((*ManageHandler).handleForgeConflictResolve)},
	"forge-stamp-reset":            {tier: tierTenantAdmin, ownTenant: true, handle: forgeResolverGated((*ManageHandler).handleForgeStampReset)},
	"forge-sync-start":             {tier: tierTenantAdmin, ownTenant: true, handle: forgeGated((*ManageHandler).handleForgeSyncStart)},
	"forge-sync-status":            {tier: tierTenantAdmin, reads: true, handle: forgeGated((*ManageHandler).handleForgeSyncStatus)},
	"forge-token-set":              {tier: tierTenantAdmin, ownTenant: true, handle: forgeGated((*ManageHandler).handleForgeTokenSet)},
	"gaming-mode":                  {tierFn: gamingModeTier, handle: dropAuth((*ManageHandler).handleGamingMode)},
	"gateway-limits-delete":        {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleGatewayLimitsDelete},
	"gateway-limits-get":           {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleGatewayLimitsGet},
	"gateway-limits-set":           {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleGatewayLimitsSet},
	"get":                          {tier: tierOpen, reads: true, handle: (*ManageHandler).handleGet},
	"guard-list":                   {tier: tierOpen, reads: true, handle: (*ManageHandler).handleGuardList},
	"guard-resolve":                {tier: tierOpen, handle: (*ManageHandler).handleGuardResolve},
	"guard-stats":                  {tier: tierOpen, reads: true, handle: dropReq((*ManageHandler).handleGuardStats)},
	"issue-comment-create":         {tier: tierOpen, handle: (*ManageHandler).handleIssueCommentCreate},
	"issue-create":                 {tier: tierOpen, handle: (*ManageHandler).handleIssueCreate},
	"issue-get":                    {tier: tierOpen, reads: true, handle: (*ManageHandler).handleIssueGet},
	"issue-link-create":            {tier: tierOpen, handle: (*ManageHandler).handleIssueLinkCreate},
	"issue-link-delete":            {tier: tierOpen, handle: (*ManageHandler).handleIssueLinkDelete},
	"issue-list":                   {tier: tierOpen, reads: true, handle: (*ManageHandler).handleIssueList},
	"issue-update":                 {tier: tierOpen, handle: (*ManageHandler).handleIssueUpdate},
	// keyset-provision (Achse 02 C-3): scope-create and api-key-create for a
	// whole set in one transaction, with both actions' tenant gates.
	"keyset-provision":  {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleKeysetProvision},
	"list-categories":   {tier: tierOpen, reads: true, handle: dropReq((*ManageHandler).handleListCategories)},
	"list-meta":         {tier: tierOpen, reads: true, handle: (*ManageHandler).handleListMeta},
	"mcp-client-create": {tier: tierServerAdmin, handle: (*ManageHandler).handleMCPClientCreate},
	"mcp-client-delete": {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleMCPClientDelete)},
	"mcp-client-list":   {tier: tierServerAdmin, reads: true, handle: dropAuthReq((*ManageHandler).handleMCPClientList)},
	// model-alias-* (W02-04): the /v1 model namespace. tierTenantAdmin with
	// the field tiers in the handler (model_alias_manage.go): _global and
	// foreign scopes are 404-equivalent for a tenant-admin, lowering a
	// sensitivity is server-admin + confirm, the shadowing floor and the
	// tenant ceiling hold for every caller.
	"model-alias-create": {tier: tierTenantAdmin, handle: (*ManageHandler).handleModelAliasCreate},
	"model-alias-delete": {tier: tierTenantAdmin, handle: (*ManageHandler).handleModelAliasDelete},
	"model-alias-list":   {tier: tierTenantAdmin, reads: true, handle: dropReq((*ManageHandler).handleModelAliasList)},
	// model-alias-preview (W05-04): the /v1 chain dry run names backends
	// (design/05 B-8) — server-admin only.
	"model-alias-preview":   {tier: tierServerAdmin, reads: true, handle: (*ManageHandler).handleModelAliasPreview},
	"model-alias-update":    {tier: tierTenantAdmin, handle: (*ManageHandler).handleModelAliasUpdate},
	"model-consumer-create": {tier: tierSelfService, ownTenant: true, handle: (*ManageHandler).handleModelConsumerCreate},
	"model-consumer-delete": {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleModelConsumerDelete},
	"model-consumer-get":    {tier: tierTenantAdmin, reads: true, handle: (*ManageHandler).handleModelConsumerGet},
	"model-consumer-list":   {tier: tierTenantAdmin, reads: true, handle: (*ManageHandler).handleModelConsumerList},
	"model-consumer-update": {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleModelConsumerUpdate},
	"model-key-history":     {tier: tierTenantAdmin, reads: true, handle: (*ManageHandler).handleModelKeyHistory},
	"model-key-revoke":      {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleModelKeyRevoke},
	"model-key-rotate":      {tier: tierSelfService, ownTenant: true, handle: (*ManageHandler).handleModelKeyRotate},
	// model-recording-* (#575): the recordings of the recording consumers
	// (#571) — a recording can carry credentials in clear text, so the view
	// is server-admin only, its content reads audited in the handler.
	"model-recording-consumers": {tier: tierServerAdmin, reads: true, handle: (*ManageHandler).handleModelRecordingConsumers},
	"model-recording-get":       {tier: tierServerAdmin, handle: (*ManageHandler).handleModelRecordingGet},
	"model-recording-list":      {tier: tierServerAdmin, reads: true, handle: (*ManageHandler).handleModelRecordingList},
	"model-recording-read":      {tier: tierServerAdmin, handle: (*ManageHandler).handleModelRecordingRead},
	"model-recording-translate": {tier: tierServerAdmin, handle: (*ManageHandler).handleModelRecordingTranslate},
	"oauth-identity-link":       {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleOAuthIdentityLink)},
	"oauth-identity-list":       {tier: tierServerAdmin, reads: true, handle: dropAuth((*ManageHandler).handleOAuthIdentityList)},
	"oauth-identity-unlink":     {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleOAuthIdentityUnlink)},
	"oauth-provider-create":     {tier: tierServerAdmin, handle: (*ManageHandler).handleOAuthProviderCreate},
	"oauth-provider-delete":     {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleOAuthProviderDelete)},
	"oauth-provider-list":       {tier: tierServerAdmin, reads: true, handle: dropAuthReq((*ManageHandler).handleOAuthProviderList)},
	"overview-rebuild-start":    {tier: tierServerAdmin, handle: onlyWriter((*ManageHandler).handleOverviewRebuildStart)},
	"project-provision":         {tier: tierServerAdmin, handle: (*ManageHandler).handleProjectProvision},
	// purge (#202): the hard delete of block data in ONE scope. tierTenantAdmin
	// because the store's reader rule binds it to the caller's own tenant
	// (store.PurgeQuery: a foreign and an unknown scope are one 404); a key
	// without an admin role never reaches it, not even for its home scope.
	"purge":          {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handlePurge},
	"scope-create":   {tier: tierTenantAdmin, ownTenant: true, handle: (*ManageHandler).handleScopeCreate},
	"scope-list":     {tier: tierTenantAdmin, reads: true, handle: (*ManageHandler).handleScopeList},
	"scope-overview": {tier: tierServerAdmin, reads: true, handle: dropAuthReq((*ManageHandler).handleScopeOverview)},
	"stats":          {tier: tierOpen, reads: true, handle: (*ManageHandler).handleStats},
	// stats-reconcile (#266): the block-counter repair across every tenant's
	// scopes — server-global maintenance, server-admin like overview-rebuild-start.
	"stats-reconcile":     {tier: tierServerAdmin, handle: dropAuth((*ManageHandler).handleStatsReconcile)},
	"tenant-create":       {tier: tierServerAdmin, handle: (*ManageHandler).handleTenantCreate},
	"tenant-delete":       {tier: tierServerAdmin, handle: (*ManageHandler).handleTenantDelete},
	"tenant-get":          {tier: tierServerAdmin, reads: true, handle: (*ManageHandler).handleTenantGet},
	"tenant-grant-create": {tier: tierServerAdmin, handle: (*ManageHandler).handleTenantGrantCreate},
	"tenant-grant-delete": {tier: tierServerAdmin, handle: (*ManageHandler).handleTenantGrantDelete},
	"tenant-grant-list":   {tier: tierServerAdmin, reads: true, handle: (*ManageHandler).handleTenantGrantList},
	"tenant-limit-set":    {tier: tierServerAdmin, handle: (*ManageHandler).handleTenantLimitSet},
	"tenant-list":         {tier: tierServerAdmin, reads: true, handle: (*ManageHandler).handleTenantList},
	"tenant-quota-get":    {tier: tierTenantAdmin, reads: true, handle: (*ManageHandler).handleTenantQuotaGet},
	"tenant-quota-set":    {tier: tierServerAdmin, handle: (*ManageHandler).handleTenantQuotaSet},
	"tenant-update":       {tier: tierServerAdmin, handle: (*ManageHandler).handleTenantUpdate},
	"tenant-usage-get":    {tier: tierTenantAdmin, reads: true, handle: (*ManageHandler).handleTenantUsageGet},
	"type-create":         {tier: tierServerAdmin, handle: (*ManageHandler).handleTypeCreate},
	"type-delete":         {tier: tierServerAdmin, handle: (*ManageHandler).handleTypeDelete},
	"type-get":            {tier: tierOpen, reads: true, handle: (*ManageHandler).handleTypeGet},
	"type-list":           {tier: tierOpen, reads: true, handle: dropReq((*ManageHandler).handleTypeList)},
	"type-update":         {tier: tierServerAdmin, handle: (*ManageHandler).handleTypeUpdate},
	"update":              {tier: tierOpen, handle: (*ManageHandler).handleUpdate},
}

// manageActionTier resolves a row's tier for THIS request: the shape-dependent
// rule if the row carries one, the static column otherwise.
func manageActionTier(a manageAction, req manageRequest) adminTier {
	if a.tierFn != nil {
		return a.tierFn(req)
	}
	return a.tier
}

// actionTier reports the admin tier a manage action requires. Thin wrapper
// over actionTierExplicit that discards the known-action bool.
func actionTier(req manageRequest) adminTier {
	t, _ := actionTierExplicit(req)
	return t
}

// actionTierExplicit reports the tier AND whether the action is a row of the
// dispatch table at all. Before the table these were two structures that had
// to agree by hand, and "explicitly classified" meant "someone remembered to
// add a tier arm" — eleven dispatched actions had not been remembered and
// reached tierOpen through a fail-open default. Now routing and tier are the
// same row: known ⇒ classified, by construction.
//
// An UNKNOWN action still reports (tierOpen, false). That is not an admission:
// it never reaches a handler, because the dispatcher answers a table miss with
// its 400 before any gate matters. The failure the tier column has to catch is
// the other one — a KNOWN action whose row declares no tier — and that is
// tierUnset in enforceManageActionTier.
func actionTierExplicit(req manageRequest) (adminTier, bool) {
	a, known := manageActions[req.Action]
	if !known {
		return tierOpen, false
	}
	return manageActionTier(a, req), true
}

// enforceManageActionTier applies the admin tier of a dispatch row and reports
// whether dispatch may proceed; on a violation it has already written the
// response. Mirror of enforceBlobActionTier, with two additions the blob table
// does not need:
//
//   - tierUnset: a row that declares no tier at all. That is a bug in the
//     table, not a caller error, so it is a 500 with a slog.Error — a 403
//     would be a tier oracle, and tierOpen (the pre-tierUnset zero value)
//     would admit every valid key. Every shipped row carries a tier, pinned
//     by manage_table_gate_test.go, so this branch is unreachable in the
//     delivered tree; it is defence in depth against a future row.
//   - the tier may depend on the request (manageActionTier).
//
// The 403 body is the shared requireAdminAction text for both admin tiers —
// no tier oracle for the caller.
//
// selfService reports whether gateway.enabled AND gateway.tenant_self_service
// are on in the _global snapshot; it is asked only for a tierSelfService row.
// A server-admin passes such a row without it; everyone else needs it on and
// then the tenant-admin hurdle. Off, missing or unreadable is server-admin
// only — the same 403 text, so the switch is no oracle either.
func enforceManageActionTier(w http.ResponseWriter, a manageAction, req manageRequest, ar *auth.AuthResult, reqID string, selfService func() bool) bool {
	switch manageActionTier(a, req) {
	case tierUnset:
		slog.Error("manage: dispatch row carries no admin tier — refusing",
			"action", req.Action, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return false
	case tierServerAdmin:
		return requireAdminAction(w, ar)
	case tierTenantAdmin:
		return requireTenantAdmin(w, ar, ar.TenantID)
	case tierSelfService:
		if ar.IsServerAdmin() {
			return true
		}
		if selfService == nil || !selfService() {
			return requireAdminAction(w, ar)
		}
		return requireTenantAdmin(w, ar, ar.TenantID)
	}
	return true // tierOpen
}

// HandleManage processes POST /api/manage.
func (h *ManageHandler) HandleManage(w http.ResponseWriter, r *http.Request) {
	h.handleManage(w, r, manageActions)
}

// handleManage is HandleManage against an INJECTED action table. The seam
// exists for the wiring probe (manage_table_gate_test.go): with 89 of 89 rows
// keeping their pre-table tier, a dispatcher that reads the tier but never
// calls enforceManageActionTier would be indistinguishable from a correct one
// — the probe dispatches a table carrying gated rows through this very
// function and pins that a non-admin is stopped BEFORE the handler runs. Same
// seam, same reason as handleBlobManage.
func (h *ManageHandler) handleManage(w http.ResponseWriter, r *http.Request, actions map[string]manageAction) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	// Auth from middleware context.
	authResult := AuthResultFromContext(ctx)
	if authResult == nil || !authResult.IsValid {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}

	// Parse body.
	var req manageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		slog.Warn("manage: invalid request body", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Invalid request body",
		})
		return
	}

	// Per-request narrowing (Achse 02 C-1, BP-25): the route rule lives in the
	// Auth middleware, which must not read the body; the action rule is
	// checked here, on the ONE decoded req.Action the dispatch below uses —
	// never on a second reading of the body.
	if authResult.Narrowed != nil && !manageActionAllowedNarrowed(req.Action) {
		writeNarrowingRouteRefused(w)
		return
	}

	action, known := actions[req.Action]
	if !known {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Unknown action",
		})
		return
	}

	// MT T25 (05-A8): two-tier admin gate before dispatch (design 05 §4.4).
	if !enforceManageActionTier(w, action, req, authResult, reqID, h.selfServiceOpen) {
		return
	}
	if action.configuresHome(manageActionTier(action, req)) && !h.ownsHome(w, r) {
		return
	}
	// Issue #519: a NUL character is a value the database cannot store, in any
	// field of any action — refused here, before the action's first query,
	// as the caller's mistake: 400 naming the field, no line (request_nul.go).
	if field := manageNULField(req); field != "" {
		writeManageNULRefusal(w, req.Action, field)
		return
	}
	if action.reads {
		bound, unbind := withAnswerDeadline(ctx)
		defer unbind()
		r = r.WithContext(bound)
	}
	action.handle(h, w, r, authResult, req)
}
