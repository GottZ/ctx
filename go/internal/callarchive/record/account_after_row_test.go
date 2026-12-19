package record

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// TestAccountIsZeroAfterTheRow holds the memory account to zero once a
// row's attempt is done and the writer has handled it: for a whole copy of
// several chunks and for a copy that stopped at the full account. The other
// tests read the account only while the row waits in the queue; a second
// give of a stopped copy's chunks (stopCopy without lowering row.booked)
// passed all of them and left the account at -64 KiB, which lifts its
// limit. There is no pool here: the writer gives the account back before
// the insert, and the insert's panic on the missing pool is recovered and
// counted as a failed row.
func TestAccountIsZeroAfterTheRow(t *testing.T) {
	body := []byte(`{"stream":true}`)
	for _, c := range []struct {
		name    string
		account int64
		writes  int
	}{
		{"whole copy of several chunks", 1 << 30, 64},
		{"copy stopped at the account", int64(len(body)) + 64<<10, 64},
	} {
		t.Run(c.name, func(t *testing.T) {
			pol := testPolicy()
			r := New(Options{Policy: func() Policy { return pol }, AccountBytes: c.account, MaxQueue: 4, Slots: 1})
			a := beginAttempt(t, r, body)
			p := bytes.Repeat([]byte("y"), 4096)
			for range c.writes {
				_, _ = a.Write(p)
			}
			a.Done(int64(c.writes*len(p)), true)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := r.Settle(ctx); err != nil {
				t.Fatal(err)
			}
			if used := r.account.used.Load(); used != 0 {
				t.Errorf("the account holds %d B after the row was handled, want 0", used)
			}
		})
	}
}
