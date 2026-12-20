package record

import (
	"strings"
	"testing"
)

// TestStillRecordTakesTheGatesBeforeItReads (#751 point 2): the writer's
// round trip takes the archive gate of every tenant of the row before it
// reads ownership and the opt-out. A clear waits only for the inserts that
// hold a gate when it looks; an insert that read the opt-out before taking
// its gate could read "not opted out", miss the clear, and commit its row
// after it.
func TestStillRecordTakesTheGatesBeforeItReads(t *testing.T) {
	tenants := []string{"019f0000-0000-7000-8000-0000000000a1", "019f0000-0000-7000-8000-0000000000a2"}
	b := stillRecordBatch([]string{"s1", "s2"}, tenants)
	if len(b.QueuedQueries) != len(tenants)+2 {
		t.Fatalf("%d statements, want a gate per tenant and the two reads", len(b.QueuedQueries))
	}
	for i, q := range b.QueuedQueries {
		gate := strings.Contains(q.SQL, "ctx:archive-tenant") && strings.Contains(q.SQL, "pg_advisory_xact_lock_shared")
		switch {
		case i < len(tenants) && (!gate || q.Arguments[0] != tenants[i]):
			t.Errorf("statement %d is not the gate of tenant %d: %s %v", i, i, q.SQL, q.Arguments)
		case i == len(tenants) && q.SQL != stillOwnedSQL:
			t.Errorf("statement %d is not the ownership read: %s", i, q.SQL)
		case i == len(tenants)+1 && q.SQL != optedOutSQL:
			t.Errorf("statement %d is not the opt-out read: %s", i, q.SQL)
		}
	}
}
