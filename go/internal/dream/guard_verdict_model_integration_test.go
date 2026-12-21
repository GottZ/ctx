//go:build integration

package dream

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

// Issue #674, point 3: the verdict stamps the model of the call, the one its
// llmlog row records (the row's model for the dream role, or the model an
// OpenRouter fallback answered with), and the archive condition "both orders
// from the same row and model" compares it. Base: the stamp read
// Backend.Model, which a row whose model comes from model_map leaves empty
// (live: 75 of 75 stamps empty), so two answers of different models counted
// as one model's.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdict_Model -count=1 -v

// TestGuardVerdict_ModelIsTheOneTheRowSends: the test router's row names its
// model in model_map only ("default": "m"); the verdict on the block and its
// write-log row carry "m".
func TestGuardVerdict_ModelIsTheOneTheRowSends(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)
	gvSeam(t, gvLetter("A"), gvLetter("A"))
	gvRun(t, pool)
	if n := gvRead(t, pool, gvNew); !n.archived {
		t.Fatalf("premise: N archived after two 'same' answers: %+v", n)
	}
	var onBlock, onLog string
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(metadata->'guard_verdict'->>'model', '') FROM context_blocks WHERE id = $1::uuid`, gvNew).Scan(&onBlock); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(metadata->>'model', '') FROM context_write_log WHERE block_id = $1::uuid AND decision = 'verdict_same'`, gvNew).Scan(&onLog); err != nil {
		t.Fatal(err)
	}
	if onBlock != "m" || onLog != "m" {
		t.Errorf("model on the block %q, on the write log %q; want %q, the model the row sends for the dream role", onBlock, onLog, "m")
	}
}

// TestGuardVerdict_ModelOfTwoAnswersMustAgree: both orders say "same", but an
// OpenRouter fallback answered them with two different models (the wire fills
// ChatResponse.ServedModel for that provider class); two models' answers are
// no confirmation of each other, so the block is kept.
func TestGuardVerdict_ModelOfTwoAnswersMustAgree(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)
	served := func(model string) *llm.ChatResponse {
		r := gvLetter("A")
		r.ServedModel = model
		return r
	}
	calls, _ := gvSeam(t, served("vendor/model-a"), served("vendor/model-b"))
	gvRun(t, pool)
	if len(*calls) != 2 {
		t.Fatalf("calls = %d, want 2 (both orders asked)", len(*calls))
	}
	if n := gvRead(t, pool, gvNew); n.archived || n.verdict != guard.VerdictUnsure {
		t.Errorf("N after 'same' from two models: %+v; want kept, unsure", n)
	}
}
