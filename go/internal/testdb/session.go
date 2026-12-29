//go:build integration

package testdb

import (
	"crypto/rand"
	"encoding/hex"
	"os"
)

// sessionEnv names the Testcontainers session of a process.
const sessionEnv = "TESTCONTAINERS_SESSION_ID"

// Before any test starts, and so before Testcontainers reads the variable.
var _ = ownSession()

// ownSession gives this test binary a Testcontainers session of its own, and
// with the session a reaper (Ryuk) of its own: the containers of the session
// are removed once this process is gone, and nothing else decides about them.
// A session the environment names stays.
//
// Testcontainers derives the session from the parent process, so all test
// binaries of one `go test` shared one, and one reaper. A reaper waits 10 s
// after its last client is gone, lists the containers of its session, removes
// them and ends. A package that started its container just then lost it to the
// reaper of the package before: the handshake with the reaper ended in EOF,
// which Testcontainers only logs, and the start waited 60 s for the log of a
// container that was gone (four red CI jobs from 2026-12-22 to 2026-12-24).
// A container created after the list was made stayed, with no reaper left to
// remove it.
func ownSession() string {
	if named := os.Getenv(sessionEnv); named != "" {
		return named
	}
	id := make([]byte, 32) // the 64 hex digits of a session Testcontainers derives
	_, _ = rand.Read(id)   // never fails (crypto/rand)
	own := hex.EncodeToString(id)
	if err := os.Setenv(sessionEnv, own); err != nil {
		panic("testdb: " + err.Error())
	}
	return own
}
