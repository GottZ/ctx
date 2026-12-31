package store

import (
	"encoding/json"
	"os/exec"
	"testing"
)

// TestRetireCommandInAShell: the command names the place as the catalog does, whatever
// the directory is called.
func TestRetireCommandInAShell(t *testing.T) {
	for _, place := range []string{"/archive", "/archive/operator's", "/a b/ä", `/a"b\c`, "/$HOME/`id`/$(id)", "/a&b<c>", "/tab\there\u007f"} {
		out, err := exec.Command("sh", "-c", `ctx() { printf %s "$4"; }; `+RetireCommand(place)).CombinedOutput()
		var got struct{ Place string }
		if err != nil || json.Unmarshal(out, &got) != nil || got.Place != place {
			t.Errorf("%q: the shell hands over %s (%v)", place, out, err)
		}
	}
}
