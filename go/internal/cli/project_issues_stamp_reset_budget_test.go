package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestStampResetOfAllWaitsForItsAnswer (issue #839): the reset of every mapping of
// a large project takes minutes and runs to its end on the server; its answer has
// the count. The call has no client budget, as that of a purge; the reset of one
// mapping keeps the common one.
func TestStampResetOfAllWaitsForItsAnswer(t *testing.T) {
	const answerAfter = 400 * time.Millisecond
	const project = "11111111-1111-1111-1111-111111111111"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(answerAfter):
			_, _ = w.Write([]byte(`{"success":true,"project_id":"` + project + `","reset":3,"legs":["issues"]}`))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	short := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "k"}, answerAfter/4, maxResponseSize)
	get := func() (*Client, error) { return short, nil }
	captureStdout(t, func() {
		if err := runIssuesStampReset(get, project, "22222222-2222-2222-2222-222222222222"); err == nil {
			t.Error("fixture: the reset of one mapping was answered within a budget shorter than the server's answer time")
		}
		if err := runIssuesStampReset(get, project, ""); err != nil {
			t.Errorf("stamp-reset --all: %v, the call gave up before the server answered", err)
		}
		cmd := manageCmd(get)
		cmd.SetArgs([]string{"forge-stamp-reset", "", `{"project_id":"` + project + `","all":true}`})
		cmd.SetErr(io.Discard)
		if err := cmd.Execute(); err != nil {
			t.Errorf("manage forge-stamp-reset: %v, the call gave up before the server answered", err)
		}
	})
}
