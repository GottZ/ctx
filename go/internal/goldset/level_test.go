package goldset

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

// Issue #750: Ask itself sends nothing above the backend's trust, whatever its
// caller checked before, and a block nobody gave a level counts as credentials.
func TestAskHoldsTheBackendsTrust(t *testing.T) {
	sent := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent++
		_, _ = w.Write([]byte(goldsetAnswer))
	}))
	t.Cleanup(srv.Close)
	levels := Levels{"low": backends.SensInternal, "high": backends.SensPersonal}
	for _, c := range []struct {
		trust backends.Trust
		shows []string
		sent  bool
	}{
		{backends.TrustNonPersonal, []string{"low"}, true},
		{backends.TrustNonPersonal, []string{"low", "high"}, false},
		{backends.TrustNoCredentials, []string{"low", "high"}, true},
		{backends.TrustNoCredentials, []string{"low", "gone"}, false},
		{backends.TrustNoCredentials, nil, false},
		{backends.TrustFull, []string{"gone"}, true},
		{"", []string{"low"}, false},
	} {
		sent = 0
		client := &ChatClient{URL: srv.URL + chatPath, Model: "m", Trust: c.trust}
		_, err := client.Ask(context.Background(), levels.Of(c.shows...), "s", goldsetPrompt, 8, 0)
		if c.sent != (sent == 1) || c.sent != (err == nil) || !c.sent && !errors.Is(err, ErrAboveTrust) {
			t.Errorf("trust %q, blocks %v: err %v, %d calls; want sent %v", c.trust, c.shows, err, sent, c.sent)
		}
	}
}
