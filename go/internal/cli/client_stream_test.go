package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestStreamBudgetIsTheWaitForTheStatus: the client's budget bounds how long
// Stream waits for the answer's status and not how long the body runs, and a
// context that ends ends the body.
func TestStreamBudgetIsTheWaitForTheStatus(t *testing.T) {
	const budget = 300 * time.Millisecond
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/silent":
			select {
			case <-release:
			case <-r.Context().Done():
			}
		case "/slow":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "first\n")
			w.(http.Flusher).Flush()
			select {
			case <-time.After(3 * budget):
				_, _ = io.WriteString(w, "last\n")
			case <-r.Context().Done():
			}
		case "/endless":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	defer close(release)
	client := NewClientWithTimeout(Config{BaseURL: srv.URL, Key: "k"}, budget, 1<<20)

	start := time.Now()
	if body, err := client.Stream(context.Background(), "/silent", map[string]any{}); err == nil {
		_ = body.Close()
		t.Fatal("a server that never answers: no error")
	} else if !strings.Contains(err.Error(), "no answer within") {
		t.Errorf("a server that never answers: %v", err)
	}
	if waited := time.Since(start); waited > 10*budget {
		t.Errorf("waited %s for a status with a budget of %s", waited, budget)
	}

	body, err := client.Stream(context.Background(), "/slow", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || string(raw) != "first\nlast\n" {
		t.Errorf("a body that runs past the budget: %q %v", raw, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	body, err = client.Stream(ctx, "/endless", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(budget/3, cancel)
	if _, err := io.ReadAll(body); err == nil {
		t.Error("a body whose context ended read to its end")
	}
	_ = body.Close()
}
