package blocktype

// HoldTenantPublishForTest holds the first publish of scope's tenant set
// (publishHook) until release is closed, after it signalled enter. For the
// integration tests outside the package, which reach the database through
// testdb (an import cycle from inside). The returned func removes the hook.
func HoldTenantPublishForTest(scope string, enter, release chan struct{}) (reset func()) {
	holdPublish(scope, enter, release)
	return func() { publishHook = nil }
}
