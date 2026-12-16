package backends

// SetReloadAfterRowsHookForTest sets reloadAfterRowsHook for the external
// integration test (backends_test cannot import testdb from package
// backends: import cycle).
func SetReloadAfterRowsHookForTest(fn func()) { reloadAfterRowsHook = fn }
