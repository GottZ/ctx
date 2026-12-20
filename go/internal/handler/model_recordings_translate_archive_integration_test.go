//go:build integration

package handler

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestRecordingConsumerReadsTheSwitch (#680 layer 4): the translation of a
// recording names the recording's consumer for the call archive with the
// recording switch as it stands — on for a consumer whose requests are
// recorded, off for one whose are not and for one that does not exist —,
// and reads nothing while the archive does not record.
func TestRecordingConsumerReadsTheSwitch(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	consumer := func(label string, records bool) string {
		c, _, _, err := store.CreateConsumerWithKey(ctx, pool, store.ModelConsumerSpec{TenantID: store.DefaultTenantID, Label: label,
			RecordBodies: records}, nil, store.AuditStamp{})
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	on, off := consumer("translate-on", true), consumer("translate-off", false)
	h := &ManageHandler{pool: pool}
	t.Cleanup(func() { callarchive.SetEnabled(nil) })

	callarchive.SetEnabled(func() bool { return true })
	if k := h.recordingConsumer(ctx, on); k.ID != on || !k.Records {
		t.Errorf("a recording consumer: %+v, want its id and the switch on", k)
	}
	if k := h.recordingConsumer(ctx, off); k.ID != off || k.Records {
		t.Errorf("a consumer that does not record: %+v, want the switch off", k)
	}
	if k := h.recordingConsumer(ctx, "01900000-0000-7000-8000-00000000dead"); k.Records {
		t.Errorf("a consumer that does not exist: %+v, want the switch off", k)
	}

	callarchive.SetEnabled(nil)
	pool.Close() // a read would fail now; off, nothing is read
	if k := h.recordingConsumer(ctx, on); k.ID != on || k.Records {
		t.Errorf("the archive off: %+v, want the id and the switch off, no read", k)
	}
}
