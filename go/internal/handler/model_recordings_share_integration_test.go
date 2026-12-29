//go:build integration

package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/recblocks"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestRecordingReadsShareTheirBound: server-admins who read recordings at
// once wait for each other only when their recordings together hold more than
// the largest one the gateway's caps allow. While one small recording is
// being read, another small one is answered; one as large as the caps allow
// waits, and is read when the first is done (issue #574, point 16). The
// recordings are written by the gateway's own store, the reads run through
// the manage action.
//
//	go test -tags=integration -p 1 -run 'TestRecordingReadsShareTheirBound' ./internal/handler/ -count=1 -v
func TestRecordingReadsShareTheirBound(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := mcHandler(t, pool, false, false)
	admin, _ := kaServerAdmin(ctx, t, pool)
	caps := config.Defaults().Gateway // mcHandler's snapshot leaves them as they are
	st := llmlog.Recordings{Pool: pool}
	record := func(n int) string {
		id := uuid.Must(uuid.NewV7()).String()
		q := llmlog.RecordedRequest{ID: id, ConsumerID: uuid.NewString(), Path: "/v1/embeddings", Op: llmlog.GatewayOpEmbed, Complete: true,
			Body: []byte(`{"input":"` + strings.Repeat("a", n) + `"}`)}
		if err := st.Insert(ctx, q, llmlog.RecordedOutcome{Status: http.StatusOK}); err != nil {
			t.Fatalf("record %d bytes: %v", n, err)
		}
		return id
	}
	held, small, largest := record(1000), record(2000), record(caps.MaxRequestBytes+caps.MaxResponseBytes)

	reading, finish := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() { // a read that takes its time over its recording
		_, _, err := h.withRecording(ctx, held, func(recblocks.Input) bool {
			close(reading)
			<-finish
			return true
		})
		first <- err
	}()
	<-reading
	get := func(id string) <-chan int {
		done := make(chan int, 1)
		go func() {
			status, _, _ := mcCall(t, h, admin, "model-recording-get", map[string]any{"id": id})
			done <- status
		}()
		return done
	}
	select {
	case status := <-get(small):
		if status != http.StatusOK {
			t.Errorf("a small recording beside another: %d, want 200", status)
		}
	case <-time.After(5 * time.Second):
		t.Error("a small recording waits for the read of another small one")
	}
	big := get(largest)
	// It waits: a semaphore with a waiter admits nothing past it.
	for deadline := time.Now().Add(20 * time.Second); recordingContent.TryAcquire(1); time.Sleep(5 * time.Millisecond) {
		recordingContent.Release(1)
		if time.Now().After(deadline) {
			t.Fatal("the largest recording does not wait while another read holds its bodies")
		}
	}
	select {
	case status := <-big:
		t.Errorf("the largest recording was read (%d) while another read holds its bodies", status)
	default:
	}
	close(finish)
	if err := <-first; err != nil {
		t.Errorf("the first read: %v", err)
	}
	select {
	case status := <-big:
		if status != http.StatusOK {
			t.Errorf("the largest recording once it has the bound to itself: %d, want 200", status)
		}
	case <-time.After(20 * time.Second):
		t.Error("the largest recording was not read once the first read was done")
	}
}
