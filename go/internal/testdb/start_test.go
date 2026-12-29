//go:build integration

package testdb

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
)

// childEnv picks what TestInAChild does in a test binary the tests below
// start.
const childEnv = "CTX_TESTDB_CHILD"

// TestInAChild is no test of its own: it is the body of the child processes
// of the two tests below, and does nothing without childEnv.
func TestInAChild(t *testing.T) {
	switch os.Getenv(childEnv) {
	case "session":
		fmt.Printf("session=%s\n", testcontainers.SessionID())
	case "no database":
		shared.once.Do(func() { shared.err = errors.New("the container was removed") })
		for _, name := range []string{"first", "second", "third"} {
			t.Run(name, func(t *testing.T) {
				SetupTestDB(t)
				t.Error("went on without a database")
			})
		}
	}
}

// inAChild runs TestInAChild in a process of its own, as `go test` starts the
// test binary of a package: without a session in the environment, unless env
// names one.
func inAChild(t *testing.T, what string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestInAChild$", "-test.v")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, sessionEnv+"=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(cmd.Env, childEnv+"="+what), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestEveryTestBinaryHasItsOwnReaper: two test binaries of one parent, as the
// packages of one `go test` are, do not share a Testcontainers session, so the
// reaper of the one never removes a container of the other. The id has the
// form Testcontainers gives one (64 hex digits). A session the environment
// names is kept.
func TestEveryTestBinaryHasItsOwnReaper(t *testing.T) {
	line := regexp.MustCompile(`(?m)^session=([0-9a-f]{64})$`)
	seen := map[string]bool{testcontainers.SessionID(): true}
	for range 2 {
		out, err := inAChild(t, "session")
		m := line.FindStringSubmatch(out)
		if err != nil || m == nil {
			t.Fatalf("child: %v, no session of 64 hex digits in:\n%s", err, out)
		}
		if seen[m[1]] {
			t.Errorf("session %s is shared by two test binaries: the reaper of the one that ends first removes the other's container", m[1])
		}
		seen[m[1]] = true
	}
	const named = "named-outside"
	if out, err := inAChild(t, "session", sessionEnv+"="+named); err != nil || !strings.Contains(out, "session="+named+"\n") {
		t.Errorf("child with %s=%s: %v, want that session in:\n%s", sessionEnv, named, err, out)
	}
}

// TestADatabaseThatDoesNotComeUpIsOneFailure: the binary is red, with one
// failed test that names the reason; the others that need the database are
// skipped, and none of them goes on without it.
func TestADatabaseThatDoesNotComeUpIsOneFailure(t *testing.T) {
	out, err := inAChild(t, "no database")
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Errorf("child ended with %v, want a failed test binary", err)
	}
	for what, want := range map[string]int{
		"    --- FAIL: TestInAChild/first ":  1,
		"    --- SKIP: TestInAChild/second ": 1,
		"    --- SKIP: TestInAChild/third ":  1,
		"the container was removed":          1,
		"went on without a database":         0,
	} {
		if got := strings.Count(out, what); got != want {
			t.Errorf("%q occurs %d times, want %d", what, got, want)
		}
	}
	if t.Failed() {
		t.Logf("output of the child:\n%s", out)
	}
}
