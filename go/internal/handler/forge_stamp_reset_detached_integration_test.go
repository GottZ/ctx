//go:build integration

// A stamp reset of every mapping of a project goes to its end once it has begun,
// whatever its client does (issue #839): only its last page holds the legs.
//
//	go test -tags=integration ./internal/handler/ -run TestForgeStampResetOfAllOutlivesItsClient -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GottZ/ctx/internal/forge"
	"github.com/GottZ/ctx/internal/store"
)

// goneClient has the client of a stamp reset go once the reset has begun.
type goneClient struct {
	ForgeResolver
	gone context.CancelFunc
}

func (g goneClient) ResetStamps(ctx context.Context, p store.ProjectRow, blockID string, stamp store.AuditStamp) (forge.ResetResult, error) {
	g.gone()
	return g.ForgeResolver.ResetStamps(ctx, p, blockID, stamp)
}

func TestForgeStampResetOfAllOutlivesItsClient(t *testing.T) {
	e := newFCMEnv(t)
	proj := e.project(t, "rgc")
	id := e.flag(t, proj, 1)
	inner := e.h.forgeResolver
	defer e.h.SetForgeResolver(inner)
	for _, tc := range []struct {
		name string
		data map[string]any
		ends bool
	}{
		{"one mapping, bound to its client", map[string]any{"project_id": proj.ID, "block_id": id}, false},
		{"all", map[string]any{"project_id": proj.ID, "all": true}, true},
	} {
		ctx, gone := context.WithCancel(context.WithValue(context.Background(), authResultKey, e.adminA))
		e.h.SetForgeResolver(goneClient{inner, gone})
		raw, err := json.Marshal(map[string]any{"action": "forge-stamp-reset", "data": tc.data})
		if err != nil {
			t.Fatal(err)
		}
		e.h.HandleManage(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw)).WithContext(ctx))
		gone()
		var reset bool
		if err := e.pool.QueryRow(context.Background(), `SELECT forge_updated_at IS NULL FROM context_project_sync_map WHERE block_id = $1::uuid`, id).Scan(&reset); err != nil {
			t.Fatal(err)
		}
		if reset != tc.ends {
			t.Errorf("%s, its client gone: reset %v, want %v", tc.name, reset, tc.ends)
		}
	}
}
