package handler

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/GottZ/ctx/internal/packexport"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
)

// A key in the shape the credentials detector knows.
const packUnitSecret = "AKIAIOSFODNN7EXAMPLE and aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"

// TestPackExportDetectorReadsEveryText holds the detector to every text of a
// block and of a link that travels, not to the content alone: a secret in the
// title, a tag or the metadata leaves with the pack as one in the content
// would.
func TestPackExportDetectorReadsEveryText(t *testing.T) {
	now := pgtype.Timestamptz{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true}
	meta, _ := json.Marshal(map[string]string{"note": packUnitSecret})
	local, _ := json.Marshal(map[string]any{"sensitivity_audit": map[string]string{"note": packUnitSecret}})
	clean := store.PackExportBlock{
		ID: "0b0e7a52-0000-4000-8000-000000000001", Category: "c", Title: "t", Content: "text",
		Type: "note", Sensitivity: "public", CreatedAt: now, UpdatedAt: now, Metadata: []byte(`{}`),
	}
	with := func(change func(*store.PackExportBlock)) store.PackExportBlock {
		row := clean
		change(&row)
		return row
	}
	blocks := map[string]store.PackExportBlock{
		"content":  with(func(r *store.PackExportBlock) { r.Content = packUnitSecret }),
		"title":    with(func(r *store.PackExportBlock) { r.Title = packUnitSecret }),
		"category": with(func(r *store.PackExportBlock) { r.Category = packUnitSecret }),
		"tag":      with(func(r *store.PackExportBlock) { r.Tags = []string{"a", packUnitSecret} }),
		"metadata": with(func(r *store.PackExportBlock) { r.Metadata = meta }),
	}
	for name, row := range blocks {
		block, refusal := packExportBlock(row, true)
		if block != nil || refusal == nil || refusal.Code != packexport.CodeDetectorHit {
			t.Errorf("secret in the %s: block %v, refusal %+v, want a detector refusal", name, block != nil, refusal)
		}
		if raw, _ := json.Marshal(refusal); strings.Contains(string(raw), "AKIA") {
			t.Errorf("secret in the %s: the refusal repeats the secret: %s", name, raw)
		}
		if block, refusal := packExportBlock(row, false); block == nil || refusal != nil {
			t.Errorf("secret in the %s under a ceiling of credentials: refusal %+v, want the block", name, refusal)
		}
	}
	if block, refusal := packExportBlock(clean, true); block == nil || refusal != nil {
		t.Errorf("a block without a secret: refusal %+v", refusal)
	}
	// A key that stays on the instance is not read: it does not travel.
	if block, refusal := packExportBlock(with(func(r *store.PackExportBlock) { r.Metadata = local }), true); block == nil || refusal != nil {
		t.Errorf("a secret under a key that stays here: refusal %+v, want the block without that key", refusal)
	} else if strings.Contains(string(block.Metadata), "AKIA") {
		t.Errorf("the metadata that travels holds the key that stays: %s", block.Metadata)
	}

	// What JSON escapes in a string does not hide it: the detector reads the
	// strings and keys as they read once decoded, and a key with its value.
	for name, raw := range map[string]string{
		"an escaped assignment": `{"note": "password=\"k9Xq2Lw7Zp4Rt8Vb3Nm6Yc1D\""}`,
		"a key and its value":   `{"password": "k9Xq2Lw7Zp4Rt8Vb3Nm6Yc1D"}`,
		"a nested string":       `{"a": [{"b": "` + packUnitSecret + `"}]}`,
		"a key":                 `{"` + packUnitSecret + `": 1}`,
	} {
		if !json.Valid([]byte(raw)) {
			t.Fatalf("%s: the case is no JSON: %s", name, raw)
		}
		if packJSONSecret([]byte(raw)) == "" {
			t.Errorf("%s: no finding in %s", name, raw)
		}
	}
	for _, raw := range []string{`{}`, ``, `{"source": "docs", "part": 3, "list": ["a", null, true]}`} {
		if got := packJSONSecret([]byte(raw)); got != "" {
			t.Errorf("metadata without a secret %s: %q", raw, got)
		}
	}

	rationale := packUnitSecret
	links := map[string]*packfmt.Link{
		"rationale": {Rationale: &rationale},
		"metadata":  {Metadata: meta},
	}
	for name, link := range links {
		if packLinkSecret(link, true) == "" {
			t.Errorf("secret in a link's %s: no finding", name)
		}
		if got := packLinkSecret(link, false); got != "" {
			t.Errorf("secret in a link's %s under a ceiling of credentials: %q", name, got)
		}
	}
	if got := packLinkSecret(&packfmt.Link{}, true); got != "" {
		t.Errorf("a link without text: %q", got)
	}
}

// TestPackIdentities: a pack's id is its name under its tenant, so two
// tenants of one instance that export a pack of one name export two packs;
// the source is the instance's, whoever exports.
func TestPackIdentities(t *testing.T) {
	const instance = "0b0e7a52-0000-4000-8000-0000000000aa"
	idA, srcA, err := packIdentities(instance, "tenant-a", "runbooks")
	if err != nil {
		t.Fatal(err)
	}
	idB, srcB, _ := packIdentities(instance, "tenant-b", "runbooks")
	idNone, _, _ := packIdentities(instance, "", "runbooks")
	idOther, _, _ := packIdentities(instance, "tenant-a", "notes")
	if idA == idB || idA == idNone || idB == idNone {
		t.Errorf("one name under two tenants and under none: %s %s %s", idA, idB, idNone)
	}
	if idA == idOther || srcA != srcB || srcA == idA || srcA == instance || idA == instance {
		t.Errorf("ids %s %s, sources %s %s", idA, idOther, srcA, srcB)
	}
	// The label has a separator: tenant "a" with name "b/c" is not tenant
	// "a/b" with name "c". A pack name holds no slash (packfmt.ValidName).
	if again, _, _ := packIdentities(instance, "tenant-a", "runbooks"); again != idA {
		t.Errorf("the same pack twice: %s and %s", idA, again)
	}
	if _, _, err := packIdentities("no uuid", "t", "n"); err == nil {
		t.Error("an instance id that is no UUID was taken")
	}
}

// TestPackExportPlaces: the places of an instance are shared out, so that one
// tenant's exports leave some to the others, and every place taken comes back
// once, however often its release runs.
func TestPackExportPlaces(t *testing.T) {
	for total, share := range map[int]int{1: 1, 2: 1, 3: 2, 12: 6} {
		if got := newPackExportPlaces(total).share; got != share {
			t.Errorf("of %d places a tenant holds %d, want %d", total, got, share)
		}
	}
	p := newPackExportPlaces(4)
	var held []func()
	for range 2 {
		release, _ := p.take("a")
		if release == nil {
			t.Fatal("a tenant did not get its share")
		}
		held = append(held, release)
	}
	if release, ofTenant := p.take("a"); release != nil || !ofTenant {
		t.Fatalf("a third export of a tenant with a share of two: taken %v, of the tenant %v", release != nil, ofTenant)
	}
	// The scopes no tenant owns are a tenant of their own.
	for _, tenant := range []string{"b", ""} {
		release, _ := p.take(tenant)
		if release == nil {
			t.Fatalf("tenant %q got no place beside another tenant's share", tenant)
		}
		held = append(held, release)
	}
	if release, ofTenant := p.take("c"); release != nil || ofTenant {
		t.Fatalf("with every place taken: taken %v, of the tenant %v", release != nil, ofTenant)
	}
	for _, release := range held {
		release()
		release()
	}
	if p.taken != 0 || len(p.by) != 0 {
		t.Fatalf("after every release: %d taken, by tenant %v", p.taken, p.by)
	}
	if release, _ := p.take("a"); release == nil {
		t.Error("no place after every release")
	}
}

// TestPackExportPace: the deadline of the answer moves on while the export
// waits for the store, and stands still while a write waits for its client.
func TestPackExportPace(t *testing.T) {
	sets := make(chan time.Time, 1024)
	p := &packExportPace{window: time.Hour, set: func(at time.Time) { sets <- at }}
	stop := p.keep(time.Millisecond)
	next := func(what string) time.Time {
		t.Helper()
		select {
		case at := <-sets:
			return at
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the deadline was not moved", what)
			return time.Time{}
		}
	}
	// No write runs: the deadline moves on, each time a window ahead.
	first := next("waiting for the store")
	if ahead := time.Until(first); ahead < 59*time.Minute || ahead > time.Hour {
		t.Errorf("moved %v ahead, want the window of an hour", ahead)
	}
	if !next("waiting for the store").After(first) {
		t.Error("the deadline did not move forward")
	}

	// A write that waits: one deadline at its start, and none while it waits.
	entered, leave := make(chan struct{}), make(chan struct{})
	wrote := make(chan error, 1)
	go func() {
		wrote <- p.write(func() error {
			close(entered)
			<-leave
			return nil
		})
	}()
	<-entered
	for len(sets) > 0 {
		<-sets
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(sets); n != 0 {
		t.Errorf("the deadline was moved %d times while a write waited for its client", n)
	}
	close(leave)
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	next("after the write")

	// Stopped, it moves nothing more.
	stop()
	for len(sets) > 0 {
		<-sets
	}
	time.Sleep(20 * time.Millisecond)
	if n := len(sets); n != 0 {
		t.Errorf("the deadline was moved %d times after the stop", n)
	}
}

// TestPackExportPaceAfterAWrite: a write that got through leaves a whole
// window behind it, so the wait for the store that follows does not run into
// the deadline the write started with; a write that failed leaves the answer
// its deadline.
func TestPackExportPaceAfterAWrite(t *testing.T) {
	var sets []time.Time
	p := &packExportPace{window: time.Hour, set: func(at time.Time) { sets = append(sets, at) }}
	during := 0
	if err := p.write(func() error { during = len(sets); time.Sleep(time.Millisecond); return nil }); err != nil {
		t.Fatal(err)
	}
	if during != 1 || len(sets) != 2 || !sets[1].After(sets[0]) {
		t.Fatalf("%d deadlines before the write, %d after it (%v): want one before and a later one after", during, len(sets), sets)
	}
	sets = nil
	failed := errors.New("the client is gone")
	if err := p.write(func() error { return failed }); !errors.Is(err, failed) || len(sets) != 1 {
		t.Fatalf("a failed write: err %v, %d deadlines, want its error and the one deadline it started with", err, len(sets))
	}
}
