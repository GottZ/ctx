// Package instances says which ctxd processes are connected to the database,
// and what of them a swap of a re-embed migration or a naming of the serving
// model has to know (issue #651, points 5 and 7).
//
// The record of a process is the name of its database sessions
// (application_name): written when a session connects, gone when it ends, so
// it needs no table and no heartbeat. A ctxd holds at least two pooled
// sessions and the listener's for its whole life (store.NewPool, MinConns;
// events.NewPgxlistenListener). The name carries what does not change while
// the process runs: an id, the highest migration it ships, and the
// environment variables that set a cosine of the embedding model's space
// (config.CosineEnvOverrides), and whether it has a directory for the call
// archive's files (archive.cold_dir, issue #698).
//
// A ctxd of a release before this name is told by its listener: the last
// statement of that session is pgxlisten's `listen "ctx_…"`, for as long as it
// waits for notifications. PostgreSQL shows a session's statement to its own
// role and to pg_read_all_stats only, and none with track_activities off: an
// older ctxd under another role is not seen, nor one whose listener is just
// reconnecting.
package instances

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// envAppName is libpq's variable for the name of a process's sessions; pgx
// reads it for every connection whose DSN names none, the pool's and the
// listener's alike (config.DSN names none).
const envAppName = "PGAPPNAME"

// maxName is what PostgreSQL keeps of an application_name (NAMEDATALEN - 1).
const maxName = 63

// self is the id in this process's name, "" before NameSessions; selfDir says
// that it has a directory for the call archive's files.
var (
	self    string
	selfDir bool
)

// NameSessions names the database sessions this process opens from now on.
// ctxd calls it once, before its first connection; a child process inherits
// the name with the environment and counts as the same instance. schema is
// the highest migration this binary ships, cosineEnv its
// config.CosineEnvOverrides, archiveDir whether it has archive.cold_dir.
func NameSessions(schema int, cosineEnv []string, archiveDir bool) {
	self, selfDir = newID(archiveDir), archiveDir
	_ = os.Setenv(envAppName, sessionName(self, schema, cosineEnv, os.Getenv(envAppName))) // fails for no name of this form
}

// idLen is the length of the id in a name.
const idLen = 8

// The first letter of an id: the process has a directory for the call archive's
// files, or has none. The id of a release before it is all of rand.Text, which
// has no small letter, so it says neither, whatever its operator named its
// sessions: behind the variables such a release has the operator's text alone.
const (
	hasDir = "d"
	noDir  = "n"
)

// newID makes up the id of a process that has a directory for the call archive's
// files, or has none.
func newID(archiveDir bool) string {
	word := noDir
	if archiveDir {
		word = hasDir
	}
	return word + rand.Text()[:idLen-len(word)]
}

// sessionName is "ctxd <id> v<schema> env=<variables>": those of cosineEnv
// without their CTX_ prefix, nothing after the "=" when there are none. Then
// comes what the operator named the sessions, as far as it fits: behind the
// "env=" that is always there, no text of the operator's reads as one. A list
// of variables that is cut short still says that there are some.
func sessionName(id string, schema int, cosineEnv []string, operator string) string {
	short := make([]string, len(cosineEnv))
	for i, v := range cosineEnv {
		short[i] = strings.TrimPrefix(v, "CTX_")
	}
	name := fmt.Sprintf("ctxd %s v%d env=%s", id, schema, strings.Join(short, ","))
	if operator != "" {
		name += " " + operator
	}
	if len(name) > maxName {
		name = strings.ToValidUTF8(name[:maxName], "")
	}
	return name
}

// Others is what the other ctxd processes connected to this database have
// that a swap or a naming must know, one line per process for the operator.
type Others struct {
	// CosineEnv are the processes with an environment value of a cosine-scale
	// key, bound to no model.
	CosineEnv []string
	// Older are the processes of a release that does not name its sessions.
	Older []string
	// BeforeReference are the named processes of a release before
	// referenceSchema.
	BeforeReference []string
	// ArchiveDir are the processes with a directory for the call archive's files,
	// ArchiveDirUnsaid the named ones of a release that does not say whether it
	// has one; those in Older do not say it either.
	ArchiveDir, ArchiveDirUnsaid []string
}

// referenceSchema is the migration from which a ctxd holds the vectors its
// re-embed arm stores to the migration's space reference
// (embedmigration/reference.go, issue #650).
const referenceSchema = 211

// othersSQL reads the sessions of this database that a ctxd named, or that
// wait for its notifications without such a name. The name shows to every
// role; the address, the start and the statement of a session under another
// role are NULL or left out without pg_read_all_stats.
const othersSQL = `SELECT pid, application_name, host(client_addr), backend_start, COALESCE(query LIKE 'listen "ctx\_%', false)
	  FROM pg_stat_activity
	 WHERE datname = current_database() AND pid <> pg_backend_pid()
	   AND (application_name LIKE 'ctxd %' OR query LIKE 'listen "ctx\_%')
	 ORDER BY backend_start, pid`

// ReadOthers reads the other ctxd processes from the server's sessions, as
// they are when the caller's transaction first asks for them.
func ReadOthers(ctx context.Context, q pgxdb.Querier) (Others, error) {
	var o Others
	rows, err := q.Query(ctx, othersSQL)
	if err != nil {
		return o, fmt.Errorf("instances: read the sessions: %w", err)
	}
	own := self
	if own == "" { // a child process of a ctxd has its name from the environment alone
		own, _, _, _, _ = parse(os.Getenv(envAppName))
	}
	var seen []string
	var pid int
	var name string
	var addr *string
	var since *time.Time
	var listens bool
	if _, err := pgx.ForEachRow(rows, []any{&pid, &name, &addr, &since, &listens}, func() error {
		at := fmt.Sprintf("(pid %d", pid)
		if addr != nil {
			at += " at " + *addr
		}
		if since != nil {
			at += ", connected since " + since.UTC().Format(time.RFC3339)
		}
		id, schema, env, dir, ok := parse(name)
		switch {
		case !ok && !listens: // some other client that calls itself "ctxd …"
		case !ok:
			if name != "" {
				at += fmt.Sprintf(", application_name %q", name)
			}
			o.Older = append(o.Older, "a ctxd of an older release "+at+")")
		case id == own || slices.Contains(seen, id):
		default:
			seen = append(seen, id)
			if len(env) > 0 {
				o.CosineEnv = append(o.CosineEnv, fmt.Sprintf("%s in the environment of ctxd %s %s)", strings.Join(env, ", "), id, at))
			}
			if schema < referenceSchema {
				o.BeforeReference = append(o.BeforeReference, fmt.Sprintf("ctxd %s of schema %d %s)", id, schema, at))
			}
			switch dir {
			case noDir:
			case hasDir:
				o.ArchiveDir = append(o.ArchiveDir, fmt.Sprintf("ctxd %s %s)", id, at))
			default:
				o.ArchiveDirUnsaid = append(o.ArchiveDirUnsaid, fmt.Sprintf("ctxd %s of a release that does not say whether it has one %s)", id, at))
			}
		}
		return nil
	}); err != nil {
		return o, fmt.Errorf("instances: read the sessions: %w", err)
	}
	return o, nil
}

// ArchiveDirs reads which ctxd processes have a directory for the call archive's files,
// this one included, or may have one without saying so.
func ArchiveDirs(ctx context.Context, q pgxdb.Querier) ([]string, error) {
	o, err := ReadOthers(ctx, q)
	if err != nil {
		return nil, err
	}
	have := []string{}
	if selfDir {
		have = append(have, "the ctxd that answers")
	}
	return append(have, slices.Concat(o.ArchiveDir, o.ArchiveDirUnsaid, o.Older)...), nil
}

// parse reads a name sessionName made: its id, the highest migration it ships,
// its environment variables and its word about the directory of the call archive's
// files ("": it has none of the two). ok is false for any other name.
func parse(name string) (id string, schema int, env []string, dir string, ok bool) {
	f := strings.Split(name, " ")
	if len(f) < 4 || f[0] != "ctxd" || len(f[1]) != idLen || !strings.HasPrefix(f[2], "v") {
		return "", 0, nil, "", false
	}
	schema, err := strconv.Atoi(f[2][1:])
	if err != nil {
		return "", 0, nil, "", false
	}
	if word := f[1][:1]; word == hasDir || word == noDir {
		dir = word
	}
	list, ok := strings.CutPrefix(f[3], "env=")
	if ok && list != "" {
		for _, v := range strings.Split(list, ",") {
			env = append(env, "CTX_"+v)
		}
	}
	return f[1], schema, env, dir, ok
}
