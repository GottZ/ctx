//go:build integration

package dream

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

// Round 2 of the review of #635 (B1–B10, A1): each test drives the verdict
// pass on the production path — blocks written and flagged by the real guard
// batch, judged through the dream router (wire replaced at the chatJSON seam
// or by an HTTP server), written by guard.ApplyVerdict — and fails on the
// state the review found.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictR2 -count=1 -v

// gvR2Seam counts the calls and answers call i (1-based) with f.
func gvR2Seam(t *testing.T, f func(call int, usr string) (*llm.ChatResponse, error)) *int {
	t.Helper()
	var mu sync.Mutex
	n := 0
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, _, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		mu.Lock()
		n++
		i := n
		mu.Unlock()
		return f(i, usr)
	})
	return &n
}

func gvR2Batch(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := guard.RunGuardBatch(context.Background(), pool, blocktype.NewRegistry().Snapshot(), 20,
		guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatal(err)
	}
}

func gvR2Keep(t *testing.T, pool *pgxpool.Pool, ids ...string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET metadata = metadata || '{"guard_resolution":"keep"}' WHERE id = ANY($1::uuid[])`, ids); err != nil {
		t.Fatal(err)
	}
}

// TestGuardVerdictR2_B1_PrefixValueGoesToTheModel: N says the limit is 10, C
// that it is 100 — N's text is a prefix of C's. Before, the containment
// shortcut archived N without a model call; now the pair is the model's.
func TestGuardVerdictR2_B1_PrefixValueGoesToTheModel(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	lim := "Nach der Messreihe vom Dienstag setzen wir für alle Mandanten im Importdienst den neuen Grenzwert für gleichzeitige Verbindungen je Knoten verbindlich fest, er beträgt ab sofort 10"
	gvInsert(t, pool, gvOld, "private", "Grenzwert Import alt", lim+"0 und gilt bis auf Weiteres.", gvVec(0), t0)
	gvInsert(t, pool, gvNew, "private", "Grenzwert Import", lim, gvVec(0), t0.Add(time.Hour))
	gvR2Batch(t, pool)
	gvR2Keep(t, pool, gvOld)
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	gvRun(t, pool)
	if n := gvRead(t, pool, gvNew); n.archived || *calls != 1 || n.verdict != guard.VerdictDistinct {
		t.Fatalf("N (limit 10) against C (limit 100): %+v after %d calls — want the model's verdict (distinct), kept", n, *calls)
	}
}

// TestGuardVerdictR2_B1_OnlyAnEqualPairSkipsTheModel: content and title equal
// after folding whitespace is the one pair the shortcut takes; N wholly inside
// C, its title inside C's (the old containment rule's pair), goes to the
// model, which keeps it here.
func TestGuardVerdictR2_B1_OnlyAnEqualPairSkipsTheModel(t *testing.T) {
	body := "Der Guard prüft jeden neuen Block gegen seine nächsten Nachbarn und archiviert nur, was nachweislich nichts hinzufügt; alles andere bleibt sichtbar."
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	t.Run("equal", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvInsert(t, pool, gvOld, "private", "Guard kurz", body, gvVec(0), t0)
		gvInsert(t, pool, gvNew, "private", "Guard  kurz", "  "+body+"\n", gvVec(0), t0.Add(time.Hour))
		gvR2Batch(t, pool)
		gvR2Keep(t, pool, gvOld)
		calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
		gvRun(t, pool)
		if n := gvRead(t, pool, gvNew); !n.archived || *calls != 0 || n.verdict != guard.VerdictSame {
			t.Fatalf("equal pair: N %+v after %d calls — want archived as same without the model", n, *calls)
		}
	})
	t.Run("contained", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvInsert(t, pool, gvOld, "private", "Guard kurz (lang)", "Vorwort. "+body+" Und ein Nachwort mit mehr Inhalt.", gvVec(0), t0)
		gvInsert(t, pool, gvNew, "private", "Guard kurz", body, gvVec(0), t0.Add(time.Hour))
		gvR2Batch(t, pool)
		gvR2Keep(t, pool, gvOld)
		calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
		gvRun(t, pool)
		if n := gvRead(t, pool, gvNew); n.archived || *calls != 1 {
			t.Fatalf("contained pair: N %+v after %d calls — want the model asked and its verdict kept", n, *calls)
		}
	})
}
