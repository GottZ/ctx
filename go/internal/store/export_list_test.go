package store

// Test hooks of issue #237: the cost gates and the differential test EXPLAIN
// and run the statements production composes. Production never calls them.

// SearchStatementForTest is the statement searchBlocks sends for p given a
// reading of the two indexes of migration 195 (idx_blocks_scope_updated,
// idx_blocks_scope_category_updated).
func SearchStatementForTest(p SearchBlocksParams, scopeIndex, categoryIndex bool) (string, []any) {
	return searchStatementFor(p, listIndexes{scope: scopeIndex, category: categoryIndex})
}

// RecentStatementForTest is the statement RecentBlocks sends given a reading
// of the two indexes (limit already clamped).
func RecentStatementForTest(readScopes []string, category string, limit int, types, typesExclude, grantedBlockIDs []string, scopeIndex, categoryIndex bool) (string, []any) {
	return recentStatementFor(readScopes, category, limit, types, typesExclude, grantedBlockIDs, listIndexes{scope: scopeIndex, category: categoryIndex})
}

// ResetListIndexReadingsForTest forgets every reading of listIndexReady, so
// the next listing reads the catalog again.
func ResetListIndexReadingsForTest() {
	listIndexReadings.Lock()
	clear(listIndexReadings.m)
	listIndexReadings.Unlock()
}

// SearchStatementForIndexesTest is SearchStatementForTest with a reading of
// the indexes of migration 206 (idx_blocks_scope_sensitivity_updated and
// idx_blocks_scope_category_sensitivity_updated) as well, and whether
// searchBlocks sends the statement for a custom plan.
func SearchStatementForIndexesTest(p SearchBlocksParams, scopeIndex, categoryIndex, sensitivityIndex, sensitivityCategoryIndex bool) (sql string, args []any, customPlan bool) {
	ix := listIndexes{scope: scopeIndex, category: categoryIndex, sensitivity: sensitivityIndex, sensitivityCategory: sensitivityCategoryIndex}
	sql, args = searchStatementFor(p, ix)
	return sql, args, p.Sensitivity != nil && ceilingWalk(p, ix) == ceilingNoWalk
}

// ScopeSensitivityIndexDefForTest is the definition the readiness probe
// compares idx_blocks_scope_sensitivity_updated with, as it stands inside
// the probe's SQL literal.
func ScopeSensitivityIndexDefForTest() string { return scopeSensitivityIndexDef }

// ScopeCategorySensitivityIndexDefForTest is the same for
// idx_blocks_scope_category_sensitivity_updated.
func ScopeCategorySensitivityIndexDefForTest() string { return scopeCategorySensitivityIndexDef }

// CeilingBindsForTest is the two binds of a ceiling over readScopes: the
// admitted levels and the admitted read scopes.
func CeilingBindsForTest(c SearchSensitivityCeiling, readScopes []string) (levels, scopes []string) {
	return c.ceilingBinds(readScopes)
}
