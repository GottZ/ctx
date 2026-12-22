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
		operator string
		want     string
	}{
		{"a plain instance", nil, "", "ctxd ABCD2345 v209 env="},
		{"one that sets cosines", both, "", "ctxd ABCD2345 v209 env=SEMANTIC_FLOOR,RECALL_CHECK_EPSILON"},
		{"the operator's name stays", nil, "ctx of the lab", "ctxd ABCD2345 v209 env= ctx of the lab"},
		{"and never reads as a variable", nil, "env=prod", "ctxd ABCD2345 v209 env= env=prod"},
		{"as far as it fits", both[:1], strings.Repeat("ä", 20), "ctxd ABCD2345 v209 env=SEMANTIC_FLOOR " + strings.Repeat("ä", 12)},
	} {
		got := sessionName("ABCD2345", 209, c.env, c.operator)
		if got != c.want || len(got) > maxName {
			t.Errorf("%s: %q (%d bytes), want %q", c.what, got, len(got), c.want)
		}
		if id, schema, env, ok := parse(got); !ok || id != "ABCD2345" || schema != 209 || !slices.Equal(env, c.env) {
			t.Errorf("%s: read back %q %d %v %v, want ABCD2345 209 %v", c.what, id, schema, env, ok, c.env)
		}
	}
	// A list the server cuts short still says that something is set.
	long := sessionName("ABCD2345", 209, append(both, "CTX_ANOTHER_ONE"), "")
	if _, _, env, ok := parse(long); len(long) != maxName || !ok || len(env) != 3 {
		t.Errorf("a list that does not fit: %q reads back %v", long, env)
	}
	for _, name := range []string{"", "psql", "ctxd", "ctxd ABCD2345", "ctxd short v209 env=", "ctxd ABCD2345 209 env=", "ctxd ABCD2345 vX env=", "ctxd ABCD2345 v209", "ctxd ABCD2345 v209 lab", "ctx-goldset"} {
		if id, _, _, ok := parse(name); ok {
			t.Errorf("%q reads as the instance %q", name, id)
		}
	}
}
