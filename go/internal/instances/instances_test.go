package instances

import (
	"slices"
	"strings"
	"testing"
)

func TestSessionName(t *testing.T) {
	// The variables of the two cosine-scale keys, the whole list today: it
	// fits (cmd/ctxd holds the real list against the server's limit).
	both := []string{"CTX_SEMANTIC_FLOOR", "CTX_RECALL_CHECK_EPSILON"}
	for _, c := range []struct {
		what     string
		env      []string
		dir      bool
		operator string
		want     string
	}{
		{"a plain instance", nil, false, "", "ctxd ABCD2345 v209 env= -"},
		{"one that sets cosines", both, true, "", "ctxd ABCD2345 v209 env=SEMANTIC_FLOOR,RECALL_CHECK_EPSILON dir"},
		{"the operator's name stays", nil, false, "ctx of the lab", "ctxd ABCD2345 v209 env= - ctx of the lab"},
		{"and never reads as a variable", nil, false, "env=prod", "ctxd ABCD2345 v209 env= - env=prod"},
		{"nor as a directory", nil, false, "dir", "ctxd ABCD2345 v209 env= - dir"},
		{"as far as it fits", both[:1], true, strings.Repeat("ä", 20), "ctxd ABCD2345 v209 env=SEMANTIC_FLOOR dir " + strings.Repeat("ä", 10)},
	} {
		got := sessionName("ABCD2345", 209, c.env, c.dir, c.operator)
		if got != c.want || len(got) > maxName {
			t.Errorf("%s: %q (%d bytes), want %q", c.what, got, len(got), c.want)
		}
		if id, schema, env, dir, ok := parse(got); !ok || id != "ABCD2345" || schema != 209 || !slices.Equal(env, c.env) || dir != map[bool]string{true: hasDir, false: noDir}[c.dir] {
			t.Errorf("%s: read back %q %d %v %q %v, want ABCD2345 209 %v", c.what, id, schema, env, dir, ok, c.env)
		}
	}
	// A list that is cut short still says that something is set, and what comes after it.
	long := sessionName("ABCD2345", 209, append(both, "CTX_ANOTHER_ONE", "CTX_AND_ONE_MORE"), true, "")
	if _, _, env, dir, ok := parse(long); len(long) != maxName || !ok || len(env) < 2 || dir != hasDir {
		t.Errorf("a list that does not fit: %q reads back %v", long, env)
	}
	for _, name := range []string{"", "psql", "ctxd", "ctxd ABCD2345", "ctxd short v209 env=", "ctxd ABCD2345 209 env=", "ctxd ABCD2345 vX env=", "ctxd ABCD2345 v209", "ctxd ABCD2345 v209 lab", "ctx-goldset"} {
		if id, _, _, _, ok := parse(name); ok {
			t.Errorf("%q reads as the instance %q", name, id)
		}
	}
	// A release before the word about the directory says nothing about one.
	for _, name := range []string{"ctxd ABCD2345 v209 env=", "ctxd ABCD2345 v209 env= ctx of the lab"} {
		if _, _, _, dir, ok := parse(name); !ok || dir != "" {
			t.Errorf("%q says %q of a directory", name, dir)
		}
	}
}
