package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestEmbedMigrationAbortShowsWhatItCleared (issue #653): the terminal view of
// an abort names the vectors it cleared and its warnings, and nothing else on
// an abort without them.
func TestEmbedMigrationAbortShowsWhatItCleared(t *testing.T) {
	out := captureStdout(t, func() {
		_ = renderAbort([]byte(`{"success":true,"id":"m1","status":"aborted","unchecked_cleared":3,"unchecked_cleared_models":{"b-model":1,"a-model":2},"unchecked_left":4,"warnings":["look \u001b[31magain"]}`))
	})
	for _, want := range []string{"abort: ok\n", "unchecked_cleared: 3 ", "  a-model: 2\n  b-model: 1\n", "unchecked_left: 4\n", "warning: look "} {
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

// TestEmbedMigrationAbortWaitsForItsAnswer (review of #807): the clearing after
// the abort of a store's first migration may take minutes and runs to its end
// on the server; its answer has the counts. The call has no client budget, as
// that of a purge.
func TestEmbedMigrationAbortWaitsForItsAnswer(t *testing.T) {
	const answerAfter = 400 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(answerAfter):
			_, _ = w.Write([]byte(`{"success":true,"id":"m1","status":"aborted","unchecked_cleared":3}`))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	short := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "k"}, answerAfter/4, maxResponseSize)
	run := func(action string) (err error) {
		captureStdout(t, func() {
			cmd := embedMigrationReasonCmd(func() (*Client, error) { return short, nil }, action, "")
			cmd.SetArgs([]string{"--reason", "r"})
			cmd.SetErr(io.Discard)
			err = cmd.Execute()
		})
		return err
	}
	if err := run("rollback"); err == nil {
		t.Fatal("fixture: the rollback was answered within a budget shorter than the server's answer time")
	}
	if err := run("abort"); err != nil {
		t.Errorf("abort: %v — the call gave up before the server answered", err)
	}
	captureStdout(t, func() {
		cmd := manageCmd(func() (*Client, error) { return short, nil })
		cmd.SetArgs([]string{"embed-migration-abort", "m1", `{"reason":"r"}`})
		cmd.SetErr(io.Discard)
		if err := cmd.Execute(); err != nil {
			t.Errorf("manage embed-migration-abort: %v — the call gave up before the server answered", err)
		}
	})
}
