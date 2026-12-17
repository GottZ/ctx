package settings

// SetReloadAfterLoadHookForTest installs reloadAfterLoadHook for one test and
// removes it at the end (issue #651, point 13).
func SetReloadAfterLoadHookForTest(f func()) (restore func()) {
	reloadAfterLoadHook = f
	return func() { reloadAfterLoadHook = nil }
}
