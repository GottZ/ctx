package cold

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// markerName is the file that says whose a directory is.
const markerName = "ctxarc-store.json"

const (
	markerFormat  = "ctxarc-store"
	markerVersion = 1
	markerAbout   = "files of the call archive of one ctx database; ctx writes and removes files here only while this marker names that database"
)

// marker binds a directory to a database: the cluster by the id its data
// directory got when it was made, the database by its oid in there. That
// catches a disk that is not mounted (the directory below is empty) and a
// database restored from a dump that was handed the same directory. It does not
// catch a physical copy of the data directory, which carries both numbers along.
type marker struct {
	Format    string    `json:"format"`
	Version   int       `json:"version"`
	About     string    `json:"about"`
	ID        string    `json:"id"`
	Cluster   string    `json:"database_cluster"`
	Database  int64     `json:"database_oid"`
	Name      string    `json:"database_name"` // for the reader; not compared
	CreatedAt time.Time `json:"created_at"`
}

// place is an opened directory that belongs to this database.
type place struct {
	disk
	id  string // context_call_archive_stores.id
	dir string
}

// openPlace opens dir, or refuses it. The first use of a directory writes its
// marker and enters it in the catalog; the run lock is held, so two instances do
// not do that at once. Once the catalog knows a place, only a directory with
// the marker of that place is taken.
func openPlace(ctx context.Context, o Options) (*place, func(), error) {
	var d directory
	if err := o.life.call("open", o.Dir, func() (err error) { d, err = openDirectory(o.Dir); return err }); err != nil {
		return nil, nil, err
	}
	p, err := &place{disk: d, dir: o.Dir}, error(nil)
	if o.test.disk != nil {
		p.disk = o.test.disk(d)
	}
	if o.life != nil {
		p.disk = watchedDisk{p.disk, o.life}
	}
	if p.id, err = settleMarker(ctx, o, d, p.disk); err != nil {
		_ = d.root.Close()
		return nil, nil, err
	}
	return p, func() { _ = d.root.Close() }, nil
}

// writeMarker writes m under a name of its own first: a marker that is cut would
// refuse the directory for good. One that a run left half written goes.
func writeMarker(out disk, m marker) (err error) {
	const tmp = markerName + ".tmp"
	if err := out.Remove(tmp); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = out.Remove(tmp)
		}
	}()
	if err := write(out, tmp, m.encode); err != nil {
		return err
	}
	return errors.Join(out.Publish(tmp, markerName), out.Sync())
}

// thisDatabase is the marker of a directory that belongs to this database, without an
// id, and the ids of the places that the catalog knows and has not retired; at is where
// the first of them is.
func thisDatabase(ctx context.Context, pool *pgxpool.Pool) (want marker, known []string, at *string, err error) {
	want = marker{Format: markerFormat, Version: markerVersion, About: markerAbout, CreatedAt: time.Now().UTC()}
	if err := pgxdb.Read(ctx, pool, pgxdb.At("call archive: place"), func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT (SELECT system_identifier::text FROM pg_control_system()), oid::bigint, datname
		  FROM pg_database WHERE datname = current_database()`).Scan(&want.Cluster, &want.Database, &want.Name); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT coalesce(array_agg(id::text ORDER BY created_at, id), '{}'), (array_agg(place ORDER BY created_at, id))[1]
		  FROM context_call_archive_stores WHERE retired_at IS NULL`).Scan(&known, &at)
	}); err != nil {
		return want, nil, nil, fmt.Errorf("call archive: place: %w", err)
	}
	return want, known, at, nil
}

// readMarker reads the marker b of dir.
func readMarker(b []byte, dir string) (m marker, err error) {
	if err := json.Unmarshal(b, &m); err != nil || m.Format != markerFormat || m.Version != markerVersion || uuid.Validate(m.ID) != nil {
		return m, refuse("%s in %s is no marker this release reads. Nothing was written", markerName, dir)
	}
	return m, nil
}

// enterPlace enters the directory dir with the marker id in the catalog, unless it is
// there.
func enterPlace(ctx context.Context, pool *pgxpool.Pool, id, dir string) error {
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive_stores (id, place) VALUES ($1::uuid, $2) ON CONFLICT DO NOTHING`, id, dir); err != nil {
		return fmt.Errorf("call archive: enter the place: %w", err)
	}
	var retired bool
	if err := pool.QueryRow(ctx, `SELECT retired_at IS NOT NULL FROM context_call_archive_stores WHERE id = $1::uuid`, id).Scan(&retired); err != nil {
		return fmt.Errorf("call archive: enter the place: %w", err)
	}
	if retired {
		return refuse("the catalog has retired %s: give this instance a new, empty directory, or unset CTX_ARCHIVE_COLD_DIR", dir)
	}
	return nil
}

func settleMarker(ctx context.Context, o Options, d directory, out disk) (string, error) {
	pool, dir := o.Pool, o.Dir
	want, known, at, err := thisDatabase(ctx, pool)
	if err != nil {
		return "", err
	}
	var b []byte
	_, err = o.life.during("read", markerName, func() (n int, err error) { b, err = d.root.ReadFile(markerName); return len(b), err })
	switch {
	case errors.Is(err, fs.ErrNotExist) && len(known) > 0:
		return "", refuse("%s has no %s, and the catalog already knows a place for the archive's files (%s). Is the disk mounted? Nothing was written", dir, markerName, *at)
	case errors.Is(err, fs.ErrNotExist):
		want.ID = uuid.Must(uuid.NewV7()).String()
		if err := writeMarker(out, want); err != nil {
			return "", refuse("%s cannot be written: %v", dir, err)
		}
	case err != nil:
		return "", refuse("%s cannot be read: %v", markerName, err)
	default:
		m, err := readMarker(b, dir)
		if err != nil {
			return "", err
		}
		if m.Cluster != want.Cluster || m.Database != want.Database {
			return "", refuse("%s belongs to another database (%q, cluster %s, oid %d; this one is %q, cluster %s, oid %d). Nothing was written", dir, m.Name, m.Cluster, m.Database, want.Name, want.Cluster, want.Database)
		}
		if slices.Contains(known, m.ID) {
			return m.ID, nil
		}
		if len(known) > 0 {
			return "", refuse("%s is not the place the catalog knows for the archive's files (%s). Nothing was written", dir, *at)
		}
		want.ID = m.ID // written by a run that stopped before the next statement
	}
	return want.ID, enterPlace(ctx, pool, want.ID, dir)
}
