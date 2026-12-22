package cli

import (
	"strings"
	"testing"
)

// TestEmbedMigrationAbortShowsWhatItCleared (issue #653): the terminal view of
// an abort names the vectors it cleared and its warnings, and nothing else on
// an abort without them.
func TestEmbedMigrationAbortShowsWhatItCleared(t *testing.T) {
	out := captureStdout(t, func() {
		_ = renderAbort([]byte(`{"success":true,"id":"m1","status":"aborted","unchecked_cleared":3,"warnings":["look \u001b[31magain"]}`))
	})
	for _, want := range []string{"abort: ok\n", "unchecked_cleared: 3 ", "warning: look "} {
		if !strings.Contains(out, want) {
			t.Errorf("abort output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("abort output carries an escape sequence of the answer:\n%q", out)
	}
	if out := captureStdout(t, func() { _ = renderAbort([]byte(`{"success":true,"id":"m1","status":"aborted"}`)) }); out != "abort: ok\n" {
		t.Errorf("abort without a cleared vector printed %q, want the one line", out)
	}
}
