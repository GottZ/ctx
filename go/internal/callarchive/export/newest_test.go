package export

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive/rows"
)

// SetPassBytes is for the tests over a database.
func SetPassBytes(n int) (back func()) {
	was := passBytes
	passBytes = n
	return func() { passBytes = was }
}

// TestNewestKeepsNoContent: of a content that is longer than what is printed of
// it only that is kept, or the bound would not hold.
func TestNewestKeepsNoContent(t *testing.T) {
	body := make([]byte, 1<<20)
	n := &newest{bytes: 1 << 20}
	n.add(show(&Row{Row: rows.Row{Request: body}}, ShowOptions{Content: true, ContentMax: 10}))
	if head := n.kept[0].contents[0].head; len(head) != 11 || cap(head) > 64 || n.held != 11 {
		t.Errorf("%d bytes with room for %d, counted as %d", len(head), cap(head), n.held)
	}
}

// TestNewest: whatever order and size the rows come in, those that are kept are
// all the rows behind the newest one that is not, and within the bounds.
func TestNewest(t *testing.T) {
	rng := rand.New(rand.NewPCG(698, 916)) //nolint:gosec // G404: test data
	for round := range 2000 {
		n := &newest{rows: rng.IntN(4) * 3, bytes: 1 + rng.IntN(300)}
		given := map[place]int{}
		for range 1 + rng.IntN(30) {
			p := place{time.Unix(int64(rng.IntN(8)), 0), fmt.Sprintf("%02d", rng.IntN(100))}
			if _, twice := given[p]; twice {
				continue
			}
			given[p] = rng.IntN(120)
			if n.takes(p) {
				n.add(&shown{Row: Row{Row: rows.Row{CreatedAt: p.at, ID: p.id, Meta: make(json.RawMessage, given[p])}}})
			}
		}
		kept, bytes := map[place]bool{}, 0
		for _, s := range n.kept {
			kept[s.place()] = true
			bytes += s.size()
		}
		for p := range given {
			if kept[p] != n.edge.before(p) {
				t.Fatalf("round %d: %v is kept: %v, and the newest that is not is %v", round, p, kept[p], n.edge)
			}
		}
		if len(kept) == 0 || n.more() != (len(kept) < len(given)) || n.rows > 0 && len(kept) > n.rows || len(kept) > 1 && bytes > n.bytes {
			t.Fatalf("round %d: %d of %d rows with %d bytes (more: %v), bounds %d and %d", round, len(kept), len(given), bytes, n.more(), n.rows, n.bytes)
		}
	}
}
