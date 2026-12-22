//go:build integration

// Issue #452, the topic label's failed attempt and the tick's ledger. An
// attempt counts against the core the prompt was made of: a rebuild that
// persists another core while the model answers has reset label_attempts for
// the new one, and a failure over the old core must not take one of its three
// tries. And a tick counts a topic as labelled or quiesced only when the write
// landed: the binding to the core turns the write of a replaced core into a
// no-op.
//
// Rig and windows as in topic_label_bind_integration_test.go: the rebuild is
// the production persist, forced into the chat seam (or the Floor callback, for
// the quiesce) or held at its commit across the write.
//
//	go test -tags=integration ./internal/overview/ -run 'TestTopicLabelAttempt|TestTopicLabelLedger' -count=1 -v
package overview

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/topiclabel"
)

func i452Attempts(t *testing.T, pool *pgxpool.Pool, topic string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT label_attempts FROM graph_cluster_topic WHERE topic_id = $1::uuid`, topic).Scan(&n); err != nil {
		t.Fatalf("attempts of %s: %v", topic, err)
	}
	return n
}

// i452Answers are the ways a label call fails: each books one attempt.
var i452Answers = []struct {
	name, answer string
	err          error
}{
	{"the call fails", "", errors.New("scripted call failure")},
	{"the answer has no label", `no label here`, nil},
	{"the scan rejects the label", `{"label":"password: hunter2-Xk93jfQ"}`, nil},
}

func i452Chat(before func(), answer string, err error) topiclabel.ChatFunc {
	return func(context.Context, topiclabel.Deps, backends.Sensitivity, string, string, []string, *llm.Archive, promptguard.Report) (string, string, error) {
		before()
		return answer, "fake-model", err
	}
}

func TestTopicLabelAttemptBelongsToItsCore(t *testing.T) {
	for _, tc := range i452Answers {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			const scope = "i452att1"
			topic, second := i452Generations(t, pool, scope, "internal")
			ctx := context.Background()
			rebuilt := false
			rebuild := func() {
				if !rebuilt {
					rebuilt = true
					w3Run(t, pool, scope, 45*24*time.Hour, second)
				}
			}
			d := i452LabelDeps(pool, i452Chat(rebuild, tc.answer, tc.err), false)

			st := topiclabel.Run(ctx, d, []string{scope})
			if w3TopicOf(t, pool, scope, second.members[0]) != topic {
				t.Fatalf("precondition: the second generation did not carry the topic")
			}
			if st.Selected != 1 || st.Failed != 1 || st.Labeled != 0 {
				t.Fatalf("precondition: tick %+v, want one failed call", st)
			}
			if n := i452Attempts(t, pool, topic); n != 0 {
				t.Errorf("the new core starts with %d attempt(s), want 0: the failure was over the core the rebuild replaced", n)
			}

			// The same failure over the core the topic holds counts.
			topiclabel.Run(ctx, d, []string{scope})
			if n := i452Attempts(t, pool, topic); n != 1 {
				t.Errorf("after a failure over the current core: %d attempt(s), want 1", n)
			}
		})
	}
}

// TestTopicLabelAttemptWaitsForARebuild: the rebuild has rewritten the node
// row but not committed when the failure is booked. The booking waits for it
// and then finds another core.
func TestTopicLabelAttemptWaitsForARebuild(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	const scope = "i452att2"
	topic, second := i452Generations(t, pool, scope, "internal")
	held, hold := testdb.HoldCommitPool(t, dsn, func(sql string) bool {
		return strings.Contains(sql, "DELETE FROM graph_cluster_node")
	})
	rebuildDone := make(chan error, 1)
	go func() {
		_, err := persist(context.Background(), held,
			clusteringOf(second),
			Options{Resolution: 1.0, VisibleTypes: w3Types, ScopeFilter: []string{scope}, TombstoneRetention: 45 * 24 * time.Hour},
			scopesOf(second, scope), tallyScopes(scopesOf(second, scope)), superLevel{})
		rebuildDone <- err
	}()
	pid := hold.Wait(t)
	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		topiclabel.Run(context.Background(), i452LabelDeps(pool, i452Chat(func() {}, "", errors.New("scripted call failure")), false), []string{scope})
	}()
	testdb.WaitBlockedBy(t, pool, pid, tickDone, "the label tick", "")
	hold.Release()
	select {
	case <-tickDone:
	case <-time.After(testdb.CommitHoldBound):
		t.Fatalf("the tick did not finish within %s", testdb.CommitHoldBound)
	}
	if err := <-rebuildDone; err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if n := i452Attempts(t, pool, topic); n != 0 {
		t.Errorf("the new core starts with %d attempt(s), want 0", n)
	}
}

func TestTopicLabelLedgerCountsWhatLanded(t *testing.T) {
	for _, tc := range []struct {
		name, sensitivity string
		fallbackOnly      bool
		landed            func(topiclabel.Stats) int
	}{
		{"label", "internal", false, func(st topiclabel.Stats) int { return st.Labeled }},
		{"quiesce", "credentials", true, func(st topiclabel.Stats) int { return st.Quiesced }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			const scope = "i452led1"
			topic, second := i452Generations(t, pool, scope, tc.sensitivity)
			ctx := context.Background()
			rebuilt := false
			rebuild := func() {
				if !rebuilt {
					rebuilt = true
					w3Run(t, pool, scope, 45*24*time.Hour, second)
				}
			}
			d := i452LabelDeps(pool, i452Chat(func() {}, `{"label":"Harbour logistics"}`, nil), tc.fallbackOnly)
			d.Floor = func(s backends.Sensitivity, _ string) backends.Sensitivity { rebuild(); return s }

			st := topiclabel.Run(ctx, d, []string{scope})
			if a := i452AnchorOf(t, pool, topic); !rebuilt || !a.stale {
				t.Fatalf("precondition: rebuilt=%v anchor %+v, want the write over the replaced core dropped", rebuilt, a)
			}
			if got := tc.landed(st); st.Selected != 1 || got != 0 || st.Failed != 0 {
				t.Errorf("tick over a replaced core: %+v, want one topic selected and none counted as written", st)
			}

			st = topiclabel.Run(ctx, d, []string{scope})
			if got := tc.landed(st); got != 1 {
				t.Errorf("tick over the current core: %+v, want the topic counted once", st)
			}
		})
	}
}
