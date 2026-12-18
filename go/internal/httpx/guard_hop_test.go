package httpx

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// #459, tenant view: a tenant row's base_url passes the write-time check and
// resolves to a public address; its server then answers with a redirect to
// an internal address. Two independent layers keep the hop from being sent:
// the origin rule refuses any Location off the row's origin, and the
// ssrfguard dialer of the guarded pool judges the resolved address of every
// dial — first request and each hop alike. Both are driven here through the
// production constructor; only the first hop's dial is routed to a loopback
// listener standing in for the public host.

// publicStandIn is the row's host; the test dialer routes it, and only it,
// to a loopback listener. Every other address goes to the guarded dialer.
const publicStandIn = "tenant-backend.example:80"

func guardedWithStandIn(t *testing.T, standIn string) *http.Client {
	t.Helper()
	c := GuardedPooledClient()
	tr := c.Transport.(*http.Transport).Clone()
	guarded := tr.DialContext
	var plain net.Dialer
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == publicStandIn {
			return plain.DialContext(ctx, network, standIn)
		}
		return guarded(ctx, network, addr)
	}
	c.Transport = tr
	// A hop the layers let through to an unroutable address would otherwise
	// wait for the kernel's connect timeout.
	c.Timeout = 5 * time.Second
	t.Cleanup(tr.CloseIdleConnections)
	return c
}

// errControlReached ends the probe dial in its Control hook.
var errControlReached = errors.New("control hook reached")

// ipv6ControlProbe dials [::1] and reports nil when the dial gets as far as
// the dialer's Control hook, the step where the guard judges the address, and
// the dial's error when it does not. A container without the IPv6 address
// family fails the socket call before that step ("address family not
// supported by protocol"), so the guard is never asked. The probe stops in
// the hook itself: nothing is bound or connected.
func ipv6ControlProbe() error {
	d := net.Dialer{Control: func(string, string, syscall.RawConn) error { return errControlReached }}
	_, err := d.Dial("tcp6", "[::1]:1")
	if errors.Is(err, errControlReached) {
		return nil
	}
	return err
}

func TestGuardedPoolRedirectToInternalAddress(t *testing.T) {
	internal := newRedirectSink(t, false, nil)
	_, port, _ := net.SplitHostPort(internal.addr())
	targets := []string{
		"http://127.0.0.1:" + port + "/v1/chat/completions",
		"http://localhost:" + port + "/v1/chat/completions",
		"http://[::1]:" + port + "/v1/chat/completions",
		// An IPv6 literal URL the dialer sends over IPv4 (the guard sees
		// 127.0.0.1): it keeps an IPv6 literal in this test on a host without
		// the IPv6 address family.
		"http://[::ffff:127.0.0.1]:" + port + "/v1/chat/completions",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/",
	}
	noIPv6 := ipv6ControlProbe()
	for _, loc := range targets {
		row := newRedirectSink(t, false, redirectTo(http.StatusTemporaryRedirect, loc))

		// Layer 1, the production client: the hop leaves the row's origin
		// and is not followed; the caller gets the 307 itself. It never
		// dials the target, so it runs on every host.
		c := guardedWithStandIn(t, row.addr())
		code, err := postWithCredentials(t, c, "http://"+publicStandIn+"/v1/chat/completions")
		if err != nil || code != http.StatusTemporaryRedirect {
			t.Errorf("%s: status %d, err %v; want the 307 itself", loc, code, err)
		}

		if strings.Contains(loc, "[::1]") && noIPv6 != nil {
			// Without the address family the kernel refuses the socket before
			// the guard is asked, so layer 2 has no verdict to show here. The
			// CI step runs without -v and would not print the log line.
			if os.Getenv("CI") != "" {
				t.Errorf("%s: a dial of [::1] does not reach the guard on this host (%v); on CI layer 2 must run for every target", loc, noIPv6)
				continue
			}
			t.Logf("%s: layer 2 left out, a dial of [::1] does not reach the guard on this host: %v", loc, noIPv6)
			if row.hits() != 1 {
				t.Errorf("%s: the row's server saw %d requests, want 1 (layer 1 only)", loc, row.hits())
			}
			continue
		}

		// Layer 2, the same transport without the origin rule (a client
		// whose CheckRedirect lets the hop through): the guard refuses the
		// hop's dial by its resolved address.
		// The direct request first: every dial of the client is judged, not
		// only its first one.
		open := guardedWithStandIn(t, row.addr())
		open.CheckRedirect = nil
		if _, err = postWithCredentials(t, open, loc); err == nil || !strings.Contains(err.Error(), "SSRF guard") {
			t.Errorf("%s: the direct request was not refused by the guard: %v", loc, err)
		}
		_, err = postWithCredentials(t, open, "http://"+publicStandIn+"/v1/chat/completions")
		if err == nil || !strings.Contains(err.Error(), "SSRF guard") {
			t.Errorf("%s: the hop's dial was not refused by the guard: %v", loc, err)
		}
		if row.hits() != 2 {
			t.Errorf("%s: the row's server saw %d requests, want 2 (one per layer)", loc, row.hits())
		}
	}
	if n := internal.hits(); n != 0 {
		t.Fatalf("the internal address was reached: %s", internal.log())
	}
}
