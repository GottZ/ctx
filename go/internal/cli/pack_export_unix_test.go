//go:build unix

package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/packexport"
)

// TestPackExportCommandTakesTheSignal: an interrupt sent to the process while
// an export runs ends the command, which removes what it wrote. Without the
// command's own handling the signal would end the process, this test with it.
func TestPackExportCommandTakesTheSignal(t *testing.T) {
	written := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", packexport.ContentType)
		for _, line := range packExportLines(false)[:2] { // the head and one block, no end
			_ = packexport.Encode(w, line)
		}
		w.(http.Flusher).Flush()
		close(written)
		<-r.Context().Done()
	}))
	defer srv.Close()
	parent := t.TempDir()

	cmd := packExportCmd(func() (*Client, error) { return NewClient(Config{BaseURL: srv.URL, Key: "fixture-key"}), nil })
	cmd.SilenceErrors = true
	var sink bytes.Buffer
	cmd.SetOut(&sink)
	cmd.SetErr(&sink)
	cmd.SetArgs([]string{"--name", "runbooks", "--scope", "main", "--out", filepath.Join(parent, "pack")})
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	// The server has answered, so the command has sent its request, which it
	// does after it registered for the signal.
	<-written
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("an interrupted export ended without an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not end with the signal")
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}
