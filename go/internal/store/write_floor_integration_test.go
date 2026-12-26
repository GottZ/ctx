//go:build integration

package store_test

import (
	"context"
	"crypto/md5" //nolint:gosec // the change detector ApplyAuditVerdict takes
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestWriteFloor (issue #750): a write with a floor leaves its block at the
// floor or above, whichever form it takes: a new block, an upsert over one, an
// update by id. It never lowers one, a level the floor decided is no 'default'
// the LLM audit may take back, and the identical-content comparison answers for
// the same write what the write then does.
//
//	go test -tags=integration ./internal/store/ -run TestWriteFloor -count=1 -v
func TestWriteFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	n := 0
	// upsert writes content under title and returns the block's id, level and source.
	upsert := func(t *testing.T, title, content string, sens store.SensitivityWrite) (id, level, source string) {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, "wf", title, content, nil, nil, "private", false, sens, "")
		if err != nil {
			t.Fatalf("upsert %q: %v", title, err)
		}
		return b.ID, b.Sensitivity, b.SensitivitySource
	}
	// at makes a block at level by source.
	at := func(t *testing.T, level, source string) (id, title string) {
		t.Helper()
		n++
		title = fmt.Sprintf("wf %d", n)
		id, _, _ = upsert(t, title, "text", store.SensitivityWrite{Value: "public"})
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET sensitivity = $2, sensitivity_source = $3 WHERE id = $1::uuid`, id, level, source); err != nil {
			t.Fatal(err)
		}
		return id, title
	}

	for _, c := range []struct {
		name          string
		sens          store.SensitivityWrite
		level, source string
	}{
		{"above_the_default", store.SensitivityWrite{Value: "internal", Floor: "personal"}, "personal", "derived"},
		{"at_the_default", store.SensitivityWrite{Value: "internal", Floor: "internal"}, "internal", "derived"},
		{"below_the_default", store.SensitivityWrite{Value: "personal", Floor: "internal"}, "personal", "default"},
		{"public", store.SensitivityWrite{Value: "public", Floor: "public"}, "public", "default"},
		{"above_a_manual_level", store.SensitivityWrite{Value: "internal", Manual: true, Floor: "personal"}, "personal", "derived"},
		{"at_a_manual_level", store.SensitivityWrite{Value: "personal", Manual: true, Floor: "personal"}, "personal", "manual"},
		{"without_a_level", store.SensitivityWrite{Floor: "internal"}, "credentials", "default"},
		{"no_level_of_ours", store.SensitivityWrite{Value: "public", Floor: "secret"}, "credentials", "derived"},
	} {
		t.Run("new_"+c.name, func(t *testing.T) {
			n++
			if _, l, s := upsert(t, fmt.Sprintf("wf %d", n), "text", c.sens); l != c.level || s != c.source {
				t.Errorf("stored at %s by %s, want %s by %s", l, s, c.level, c.source)
			}
		})
	}

	for _, c := range []struct {
		name                        string
		had, hadSource              string
		value, floor, level, source string
	}{
		{"raises", "public", "manual", "internal", "personal", "personal", "derived"},
		{"raises_below_the_default", "public", "manual", "credentials", "internal", "internal", "derived"},
		{"holds_a_default_of_the_same_level", "personal", "default", "internal", "personal", "personal", "derived"},
		{"leaves_the_same_level", "personal", "manual", "internal", "personal", "personal", "manual"},
		{"never_lowers", "credentials", "manual", "internal", "personal", "credentials", "manual"},
		{"never_lowers_a_default", "credentials", "default", "internal", "personal", "credentials", "default"},
		{"none", "public", "default", "internal", "", "public", "default"},
	} {
		sens := store.SensitivityWrite{Value: backends.Sensitivity(c.value), Floor: backends.Sensitivity(c.floor)}
		check := func(t *testing.T, l, s string) {
			t.Helper()
			if l != c.level || s != c.source {
				t.Errorf("from %s by %s: stored at %s by %s, want %s by %s", c.had, c.hadSource, l, s, c.level, c.source)
			}
		}
		t.Run("over_"+c.name, func(t *testing.T) {
			_, title := at(t, c.had, c.hadSource)
			same, err := store.IdenticalContentMatch(ctx, pool, "text", "private", "wf", title, nil, nil, sens, "")
			if err != nil {
				t.Fatal(err)
			}
			if want := c.had == c.level && c.hadSource == c.source; same.SensitivityEqual != want {
				t.Errorf("the comparison says equal=%v, the write says %v", same.SensitivityEqual, want)
			}
			if got := sens.OwnLevel(backends.Sensitivity(c.had)); string(got) != c.had {
				t.Errorf("own level %s, want %s: a default changes nothing on a block that is there", got, c.had)
			}
			_, l, s := upsert(t, title, "new text", sens)
			check(t, l, s)
		})
		t.Run("conflict_"+c.name, func(t *testing.T) { // the block came to be after the upsert looked for it
			_, title := at(t, c.had, c.hadSource)
			b, err := store.UpsertOnConflictForTest(ctx, pool, "wf", title, "new text", nil, nil, "private", false, sens, "")
			if err != nil {
				t.Fatal(err)
			}
			check(t, b.Sensitivity, b.SensitivitySource)
		})
		t.Run("update_"+c.name, func(t *testing.T) {
			id, _ := at(t, c.had, c.hadSource)
			b, _, err := store.UpdateBlock(ctx, pool, id, store.UpdateBlockData{Tags: []string{"new"}, SensitivityFloor: backends.Sensitivity(c.floor)}, []string{"private"})
			if err != nil {
				t.Fatal(err)
			}
			check(t, b.Sensitivity, b.SensitivitySource)
		})
	}

	// A secret in the text, stored over a block at credentials: the detector
	// raises nothing there, and the floor holds what stands by default only.
	for _, c := range []struct{ had, hadSource, source string }{
		{"internal", "default", "pattern"}, {"credentials", "default", "derived"}, {"credentials", "manual", "manual"},
	} {
		t.Run("a_secret_over_"+c.had+"_by_"+c.hadSource, func(t *testing.T) {
			secret := "key AKIA" + "IOSFODNN7EXAMPLX"
			sens := store.SensitivityWrite{Value: "internal", Floor: "credentials"}
			id, title := at(t, c.had, c.hadSource)
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET content = $2 WHERE id = $1::uuid`, id, secret); err != nil {
				t.Fatal(err)
			}
			same, err := store.IdenticalContentMatch(ctx, pool, secret, "private", "wf", title, nil, nil, sens, "")
			if want := c.had == "credentials" && c.hadSource == c.source; err != nil || same.SensitivityEqual != want {
				t.Errorf("the comparison says equal=%v (%v), the write says %v", same.SensitivityEqual, err, want)
			}
			if _, l, s := upsert(t, title, secret, sens); l != "credentials" || s != c.source {
				t.Errorf("stored at %s by %s, want credentials by %s", l, s, c.source)
			}
		})
	}
	t.Run("not_beside_a_sensitivity", func(t *testing.T) {
		id, _ := at(t, "internal", "manual")
		level := "personal"
		if _, _, err := store.UpdateBlock(ctx, pool, id, store.UpdateBlockData{Sensitivity: &level, SensitivityFloor: "credentials"}, []string{"private"}); err == nil {
			t.Error("an update with a sensitivity and a floor was written")
		}
	})
	t.Run("the_audit_does_not_take_it_back", func(t *testing.T) {
		n++
		title := fmt.Sprintf("wf %d", n)
		id, _, _ := upsert(t, title, "text", store.SensitivityWrite{Value: "credentials", Floor: "credentials"})
		sum := func(s string) string {
			h := md5.Sum([]byte(s)) //nolint:gosec // see the import
			return hex.EncodeToString(h[:])
		}
		applied, err := store.ApplyAuditVerdict(ctx, pool, id, backends.SensInternal, sum("text"), sum(title))
		if err != nil || applied {
			t.Errorf("the audit's verdict was applied: %v, %v", applied, err)
		}
	})
}
