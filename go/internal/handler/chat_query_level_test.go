package handler

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
)

// TestChatQueryGoesOutAtTheConversationsLevel (issue #750): the embedding of
// ctx_query's question reaches only a backend that takes the level of the
// conversation the model wrote it from, and never one below the tenant's
// default for a question. The query handler is the real one (chatToolQuery), and
// the runner is the one NewChatHandler wires, with the store the default is in;
// the pool holds an embed backend of each trust, the least trusted first, so
// the one that gets the question is the lowest it was allowed to go to. The
// tenant's default stands above the key's _global value, down to which a
// request may lower its question (questionLevel): ctx_query may not.
func TestChatQueryGoesOutAtTheConversationsLevel(t *testing.T) {
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	trusts := []backends.Trust{backends.TrustPublic, backends.TrustNonPersonal, backends.TrustNoCredentials, backends.TrustFull}
	hits := make([]*atomic.Int32, len(trusts))
	rows := make([]backends.Backend, len(trusts))
	for i, trust := range trusts {
		srv, n := fakeEmbedServer(t)
		hits[i] = n
		rows[i] = backends.Backend{
			ID: string(trust), Name: string(trust), Host: srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: trust, Enabled: true, Priority: len(trusts) - i, Roles: []string{backends.RoleEmbed},
		}
	}
	st := &countingStore{}
	st.cfg.Store(qlConfig(t, "public", "internal"))

	for _, tc := range []struct {
		name  string
		level backends.Sensitivity
		want  backends.Trust
	}{
		{"a conversation that read credentials", backends.SensCredentials, backends.TrustFull},
		{"a personal conversation", backends.SensPersonal, backends.TrustNoCredentials},
		{"a conversation at the default", backends.SensInternal, backends.TrustNonPersonal},
		{"a conversation below the default", backends.SensPublic, backends.TrustNonPersonal},
		{"a level nobody declared", "", backends.TrustFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bpool := backends.NewPool(nil, nil)
			bpool.SeedSnapshotForTest(rows)
			h := NewQueryHandler(brokenPool(t), st, bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
			qr := NewChatHandler(nil, st, bpool, nil, http.HandlerFunc(h.HandleQuery), nil, nil).queryRunner
			caller := &auth.AuthResult{ApiKeyID: "019e0011-aaaa-7000-9000-000000000001", HomeScope: "work", ReadScopes: []string{"work"}, IsValid: true}
			for _, n := range hits {
				n.Store(0)
			}
			// The broken pool ends the request behind the embed wire.
			_, _ = qr.RunQuery(context.WithValue(context.Background(), authResultKey, caller), "work", []string{"work"}, tc.level, "the question of "+tc.name, 5)
			for i, trust := range trusts {
				if got, want := hits[i].Load() > 0, trust == tc.want; got != want {
					t.Errorf("the %s backend got the question: %v, want %v", trust, got, want)
				}
			}
		})
	}
}
