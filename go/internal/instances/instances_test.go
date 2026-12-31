package instances

import (
	"crypto/rand"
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
		{"a plain instance", nil, false, "", "ctxd nBCD2345 v209 env="},
		{"one that sets cosines", both, true, "", "ctxd dBCD2345 v209 env=SEMANTIC_FLOOR,RECALL_CHECK_EPSILON"},
		{"the operator's name stays", nil, false, "ctx of the lab", "ctxd nBCD2345 v209 env= ctx of the lab"},
		{"and never reads as a variable", nil, false, "env=prod", "ctxd nBCD2345 v209 env= env=prod"},
		{"nor as a directory", nil, false, "dir", "ctxd nBCD2345 v209 env= dir"},
		{"as far as it fits", both[:1], true, strings.Repeat("ä", 20), "ctxd dBCD2345 v209 env=SEMANTIC_FLOOR " + strings.Repeat("ä", 12)},
	} {
		id := map[bool]string{true: hasDir, false: noDir}[c.dir] + "BCD2345"
		got := sessionName(id, 209, c.env, c.operator)
		if got != c.want || len(got) > maxName {
			t.Errorf("%s: %q (%d bytes), want %q", c.what, got, len(got), c.want)
		}
		if read, schema, env, dir, ok := parse(got); !ok || read != id || schema != 209 || !slices.Equal(env, c.env) || dir != id[:1] {
			t.Errorf("%s: read back %q %d %v %q %v, want %s 209 %v", c.what, read, schema, env, dir, ok, id, c.env)
		}
	}
	// A list that is cut short still says that something is set.
	long := sessionName("dBCD2345", 209, append(both, "CTX_ANOTHER_ONE", "CTX_AND_ONE_MORE"), "")
	if _, _, env, dir, ok := parse(long); len(long) != maxName || !ok || len(env) < 2 || dir != hasDir {
		t.Errorf("a list that does not fit: %q reads back %v", long, env)
	}
	for _, name := range []string{"", "psql", "ctxd", "ctxd ABCD2345", "ctxd short v209 env=", "ctxd ABCD2345 209 env=", "ctxd ABCD2345 vX env=", "ctxd ABCD2345 v209", "ctxd ABCD2345 v209 lab", "ctx-goldset"} {
		if id, _, _, _, ok := parse(name); ok {
			t.Errorf("%q reads as the instance %q", name, id)
		}
	}
	// A release before the word about the directory says nothing about one, whatever its
	// operator named its sessions. Its id was all of rand.Text.
	for _, operator := range []string{"", "ctx of the lab", "-", "- lab", "dir", "dir of the lab", "d", "n", "-😀"} {
		for _, env := range [][]string{nil, both} {
			name := sessionName(rand.Text()[:idLen], 218, env, operator)
			if _, _, _, dir, ok := parse(name); !ok || dir != "" {
				t.Errorf("%q says %q of a directory", name, dir)
			}
		}
	}
	for archiveDir, want := range map[bool]string{true: hasDir, false: noDir} {
		if _, _, _, dir, ok := parse(sessionName(newID(archiveDir), 218, both, "-")); !ok || dir != want {
			t.Errorf("a directory: %v, read as %q", archiveDir, dir)
		}
	}
}
