//go:build integration

package backends

import "net/http"

// SetCapabilityTransportForTest puts rt under both clients of the capability
// probe (the guarded and the open one) until the returned func restores
// them: an integration test points the probe of a row whose base_url names
// a public host at a local server and sees what the row would send there.
// Built only with the integration tag, so the handler's integration tests
// reach it and no production binary carries it. Not for tests that run in
// parallel: the clients are shared by the package.
func SetCapabilityTransportForTest(rt http.RoundTripper) (restore func()) {
	guarded, open := capClients.For(true), capClients.For(false)
	oldGuarded, oldOpen := guarded.Transport, open.Transport
	guarded.Transport, open.Transport = rt, rt
	return func() { guarded.Transport, open.Transport = oldGuarded, oldOpen }
}
