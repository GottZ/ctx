package cold

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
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
//
// But a place that never had a file gives way to the directory that ctxd is started with
// (Options.first): it can be the empty directory below a disk that was not mounted at the
// first start, or a path that somebody mistyped. Nothing is looked for in it, so nothing is
// lost with its entry, and should the other one have been right, it is taken again at
// the next start by the marker that it still has. A run that is to write a file does not
// change places: it would write it below a disk that has just gone.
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

// places are those that the catalog knows and has not retired. A directory that a ctxd was
// started with, and that nothing could open yet, is none (store.IntendedStore).
type places struct {
	ids    []string
	at     *string // where the first of them is
	unused bool    // none of them ever had a file (store.UnusedStore)
}

// thisDatabase is the marker of a directory that belongs to this database, without an
// id, and the places that its catalog knows.
func thisDatabase(ctx context.Context, pool *pgxpool.Pool) (want marker, known places, err error) {
	want = marker{Format: markerFormat, Version: markerVersion, About: markerAbout, CreatedAt: time.Now().UTC()}
	if err := pgxdb.Read(ctx, pool, pgxdb.At("call archive: place"), func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT (SELECT system_identifier::text FROM pg_control_system()), oid::bigint, datname
		  FROM pg_database WHERE datname = current_database()`).Scan(&want.Cluster, &want.Database, &want.Name); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT coalesce(array_agg(s.id::text ORDER BY s.created_at, s.id), '{}'), (array_agg(s.place ORDER BY s.created_at, s.id))[1], coalesce(bool_and(`+store.UnusedStore("s")+`), true)
		  FROM context_call_archive_stores s WHERE s.retired_at IS NULL AND NOT `+store.IntendedStore("s")).Scan(&known.ids, &known.at, &known.unused)
	}); err != nil {
		return want, places{}, fmt.Errorf("call archive: place: %w", err)
	}
	return want, known, nil
}

// readMarker reads the marker b of dir.
func readMarker(b []byte, dir string) (m marker, err error) {
	if err := json.Unmarshal(b, &m); err != nil || m.Format != markerFormat || m.Version != markerVersion || uuid.Validate(m.ID) != nil {
		return m, refuse("%s in %s is no marker this release reads. Nothing was written", markerName, dir)
	}
	return m, nil
}

// enterPlace enters the directory dir with the marker id in the catalog, unless it is
// there. With a place, the directories that nothing could open go (store.IntendArchiveStore),
// in the same transaction: at no time does the catalog know of none. So does what gives
// way to it: these places have no file, or the catalog would not let go of them (the key of
// context_call_archive_copies).
func enterPlace(ctx context.Context, pool *pgxpool.Pool, id, dir string, instead []string) error {
	var retired bool
	if err := pgxdb.Write(ctx, pool, pgxdb.At("call archive: enter the place"), func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `WITH e AS (INSERT INTO context_call_archive_stores (id, place) VALUES ($1::uuid, $2) ON CONFLICT DO NOTHING)
		  SELECT EXISTS (SELECT 1 FROM context_call_archive_stores WHERE id = $1::uuid AND retired_at IS NOT NULL)`, id, dir).Scan(&retired); err != nil || retired {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM context_call_archive_stores s WHERE s.id = ANY($1::uuid[]) OR s.retired_at IS NULL AND `+store.IntendedStore("s"), instead)
		return err
	}); err != nil {
		return fmt.Errorf("call archive: enter the place: %w", err)
	}
	if retired {
		return refuse("the catalog has retired %s: give this instance a new, empty directory, or unset CTX_ARCHIVE_COLD_DIR", dir)
	}
	if len(instead) > 0 {
		slog.Warn("call archive: this directory is the place for the archive's files from now on, in the stead of the one that the catalog knew, which never had a file. If that one is on a disk that is not mounted now, mount it and restart ctxd before a day is packed", "archive.cold_dir", dir)
	}
	return nil
}

// notYet is what an operator can do about a place that never had a file.
func (p places) notYet() string {
	if !p.unused {
		return ""
	}
	return ". The catalog never had a file there: if this is the right directory, it takes the place of that one when ctxd is started with it and no other ctxd that has one is running"
}

func settleMarker(ctx context.Context, o Options, d directory, out disk) (string, error) {
	pool, dir := o.Pool, o.Dir
	want, known, err := thisDatabase(ctx, pool)
	if err != nil {
		return "", err
	}
	var instead []string // the places that give way
	if o.first && known.unused {
		instead = known.ids
	}
	var b []byte
	_, err = o.life.during("read", markerName, func() (n int, err error) { b, err = d.root.ReadFile(markerName); return len(b), err })
	switch {
	case errors.Is(err, fs.ErrNotExist) && len(known.ids) > len(instead):
		return "", refuse("%s has no %s, and the catalog already knows a place for the archive's files (%s). Is the disk mounted? Nothing was written%s", dir, markerName, *known.at, known.notYet())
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
		if slices.Contains(known.ids, m.ID) {
			return m.ID, nil
		}
		if len(known.ids) > len(instead) {
			return "", refuse("%s is not the place the catalog knows for the archive's files (%s). Nothing was written%s", dir, *known.at, known.notYet())
		}
		want.ID = m.ID // written by a run that stopped before the next statement, or a place that has given way
	}
	return want.ID, enterPlace(ctx, pool, want.ID, dir, instead)
}
