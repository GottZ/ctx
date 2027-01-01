package cold

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
)

// Copies of the erasure orders. The orders are in the database alone, and a database that
// is restored from a dump has none that was given since. The files of the archive outlive
// it, with the rows that those orders took. So the directory of the files has the orders
// as well, one file a deletion (docs/ctxarc-format.md): CopyOrders writes what is not
// there. No deletion waits for it. It is asked for when one has ended, and by each run of
// the archive's janitor, which also comes to the deletions of an instance without a
// directory, and to one that stopped part-way.
//
// What is to be written follows from the catalog and the directory alone, and nothing in
// the database says what has been: the file that a deletion is to have is made anew in
// memory, and the one that is there has to be that, byte for byte. So a copy that was
// lost, cut or changed is written again.
//
// The orders of a deletion only grow: one more is given, or one is complete. Both numbers
// are in the name of its file. So a file is never one of two states, a run that has lost
// its lock and goes on for a moment puts no older state over a newer one, and a file of a
// later state than the catalog has, as after a restore, is seen as that. It stays, as
// every file does of a deletion that the catalog does not know: it can be all that says
// what was deleted.
//
// The place of the files can change: one that never had a file gives way (openPlace), is
// retired (store.RetireArchiveStore), or goes for the one that is adopted (Adopt). No order is
// lost with it. The directory that is the place then has none of them, or not all, so the next
// run writes all that the catalog has, as it wrote them into the one before; and there no run
// writes or removes anything any more. A run that copies changes no place itself, and makes
// one only when the catalog has none, as a run that packs does.
//
// The run lock is all that a run holds while it writes, however long that takes: no lock of a
// table and no open transaction. Who finds the run lock taken is answered so at once, and a
// deletion, a ctxd that enters its directory at its start and the janitor's drops of days
// without a file never ask for it.
//
// A file gets its name when it is whole, on the disk and read back from there, and the one
// of the state before goes after that. So whoever reads the directory finds the orders of a
// deletion whole, of this state or of the one before, wherever a run was stopped.
//
// The name itself lasts only when the names of the directory have been synced since. A run
// that was stopped before that, or whose sync failed, leaves a file that reads whole under a
// name that a power cut takes back. So a run that finds a copy syncs the names before it
// counts it or removes the state before: once, for all that it found when it began.

const (
	orderSuffix  = ".ctxord"
	orderFormat  = "ctxord"
	orderVersion = 1
	orderAbout   = "erasure orders of the call archive: rows that were deleted, and that no copy of the archive may bring back"
)

// orderName is a finished file: the deletion, its orders, and how many of them are complete.
var orderName = regexp.MustCompile(`^([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})\.o([0-9]+)\.c([0-9]+)\.ctxord$`)

// orderHeader is the first line of a file, orderSeal the last. Between them stands a line
// for each order (store.ArchiveOrderCopy). The same orders are the same bytes: what is
// written differently needs another version, and a way from the files that are there.
type orderHeader struct {
	Format     string `json:"format"`
	Version    int    `json:"version"`
	About      string `json:"about"`
	DeletionID string `json:"deletion_id"`
	Orders     int    `json:"orders"`
	Complete   int    `json:"complete"`
}

type orderSeal struct {
	SHA256 string `json:"sha256"` // of all bytes before its line
}

// deletionOrders are the orders of one deletion.
type deletionOrders struct {
	id     string
	orders []store.ArchiveOrderCopy
}

// incomplete are the ids of the orders that are not complete.
func (d deletionOrders) incomplete() (ids []string) {
	for _, o := range d.orders {
		if o.CompletedAt == nil {
			ids = append(ids, o.ID)
		}
	}
	return ids
}

func (d deletionOrders) name() string {
	return fmt.Sprintf("%s.o%d.c%d%s", d.id, len(d.orders), len(d.orders)-len(d.incomplete()), orderSuffix)
}

// write writes the file.
func (d deletionOrders) write(w io.Writer) error {
	sum := sha256.New()
	buf := bufio.NewWriter(io.MultiWriter(w, sum))
	enc := json.NewEncoder(buf)
	if err := enc.Encode(orderHeader{orderFormat, orderVersion, orderAbout, d.id, len(d.orders), len(d.orders) - len(d.incomplete())}); err != nil {
		return err
	}
	for i := range d.orders {
		if err := enc.Encode(&d.orders[i]); err != nil {
			return err
		}
	}
	if err := buf.Flush(); err != nil {
		return err
	}
	_, err := w.Write(sealLine(sum.Sum(nil)))
	return err
}

// sum is what the file is to be.
func (d deletionOrders) sum() (fileSum, error) {
	h, n := sha256.New(), countBytes(0)
	err := d.write(io.MultiWriter(h, &n))
	return fileSum{bytes: int64(n), sha256: h.Sum(nil)}, err
}

type countBytes int64

func (n *countBytes) Write(p []byte) (int, error) {
	*n += countBytes(len(p))
	return len(p), nil
}

// sealLine is the last line of a file whose other bytes have this sum.
func sealLine(sum []byte) []byte {
	line, _ := json.Marshal(orderSeal{hex.EncodeToString(sum)}) // a struct of one string
	return append(line, '\n')
}

// sealed: the file name is whole, whatever it says.
func sealed(d disk, name string) (bool, error) {
	st, err := d.Stat(name)
	if err != nil {
		return false, err
	}
	f, err := d.Open(name)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	last := len(sealLine(sum.Sum(nil))) // as long for every sum
	if st.Size() < int64(last) {
		return false, nil
	}
	if _, err := io.CopyN(sum, f, st.Size()-int64(last)); err != nil {
		return false, err
	}
	rest, err := io.ReadAll(io.LimitReader(f, int64(last)+1))
	return err == nil && bytes.Equal(rest, sealLine(sum.Sum(nil))), err
}

// CopiedOrders is what CopyOrders found and did.
type CopiedOrders struct {
	// Orders are the catalog's that the directory has now, as they were when they were
	// read; Incomplete those of them that were not complete then.
	Orders     int64    `json:"orders"`
	Incomplete []string `json:"incomplete,omitempty"`
	// Written is how many files this run wrote.
	Written int `json:"written,omitempty"`
	// Error is why orders are missing in Orders, or something is left over: that of the
	// first deletion, and how many others there are.
	Error string `json:"error,omitempty"`
}

// CopyOrders writes the erasure orders of the catalog that o.Dir does not have into it. A
// deletion whose file cannot be written holds up no other. An error is that not every one
// was looked at.
func CopyOrders(ctx context.Context, o Options) (*CopiedOrders, error) {
	ctx, unlock, err := lockRun(ctx, o.Pool)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ids, err := store.ArchiveDeletions(ctx, o.Pool)
	if err != nil || len(ids) == 0 { // a directory that nothing goes to is not opened
		return &CopiedOrders{}, err
	}
	p, closePlace, err := openPlace(ctx, o)
	if err != nil {
		return nil, err
	}
	defer closePlace()
	names, err := p.Names()
	if err != nil {
		return nil, refuse("%s cannot be read: %v", o.Dir, err)
	}
	c := &copying{disk: p, pool: o.Pool, there: map[string][]string{}, synced: sync.OnceValue(p.Sync), done: &CopiedOrders{}}
	for _, name := range names {
		if part := orderName.FindStringSubmatch(name); part != nil {
			c.there[part[1]] = append(c.there[part[1]], name)
		} else if strings.HasSuffix(name, orderSuffix+tmpSuffix) { // of a run that was stopped
			c.problem(p.Remove(name))
		}
	}
	for _, id := range ids {
		in, err := c.deletion(ctx, id)
		if ctx.Err() != nil {
			return nil, withCause(ctx, fmt.Errorf("call archive: copy the erasure orders: %w", ctx.Err()))
		}
		c.problem(err)
		if in != nil {
			c.done.Orders += int64(len(in.orders))
			c.done.Incomplete = append(c.done.Incomplete, in.incomplete()...)
		}
	}
	if c.others > 0 {
		c.done.Error += fmt.Sprintf(" (and %d more)", c.others)
	}
	return c.done, nil
}

const tmpSuffix = ".tmp"

// copying is one run of CopyOrders.
type copying struct {
	disk
	pool   *pgxpool.Pool
	there  map[string][]string // the finished files, by deletion
	synced func() error        // syncs their names, once for all of them
	done   *CopiedOrders
	others int // errors after the first one
}

func (c *copying) problem(err error) {
	switch {
	case err == nil:
	case c.done.Error == "":
		c.done.Error = err.Error()
	default:
		c.others++
	}
}

// deletion sees to the file of one deletion. in are the orders that the directory has when
// it returns; nil: it does not have them.
func (c *copying) deletion(ctx context.Context, id string) (in *deletionOrders, err error) {
	of := &deletionOrders{id: id}
	if of.orders, err = store.ArchiveOrdersOfDeletion(ctx, c.pool, id); err != nil {
		return nil, err
	}
	want, err := of.sum()
	if err != nil {
		return nil, fmt.Errorf("the erasure orders of the deletion %s: %w", id, err)
	}
	name := of.name()
	switch why := want.of(ctx, c, name); {
	case why == nil:
		synced := c.synced
		if !slices.Contains(c.there[id], name) { // it came since, from a run that has lost its lock
			synced = c.Sync
		}
		if err := synced(); err != nil {
			return nil, fmt.Errorf("the names in the directory cannot be synced, so %s can be gone after a power cut, and its orders do not count as copied: %w", name, err)
		}
		return of, c.clear(id, name)
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(why, errNotIt):
		if whole, err := sealed(c, name); err != nil {
			return nil, fmt.Errorf("%s cannot be read: %w", name, err)
		} else if whole {
			return nil, fmt.Errorf("%s is whole and does not say what the catalog says of that deletion. Is the database restored from a dump, or a copy of another one? The file stays as it is, and what the catalog has is not copied while it has that name", name)
		}
		slog.Warn("call archive: a copy of erasure orders is damaged, and is written anew from the catalog", "file", name, "reason", why)
	case !errors.Is(why, fs.ErrNotExist):
		return nil, fmt.Errorf("%s cannot be read: %w", name, why)
	}
	if err := c.put(ctx, of, name, want); err != nil {
		return nil, fmt.Errorf("the erasure orders of the deletion %s are not copied: %w", id, err)
	}
	c.done.Written++
	return of, c.clear(id, name)
}

// put writes the file under a name of its own, reads it back, and gives it its name.
func (c *copying) put(ctx context.Context, of *deletionOrders, name string, want fileSum) (err error) {
	tmp := of.id + "." + newID() + orderSuffix + tmpSuffix
	defer func() {
		if err != nil {
			_ = c.Remove(tmp)
		}
	}()
	if err := write(c, tmp, of.write); err != nil {
		return err
	}
	if err := want.of(ctx, c, tmp); err != nil {
		return fmt.Errorf("read back from the disk: %w", err)
	}
	return errors.Join(c.Replace(tmp, name), c.Sync())
}

// clear removes the files of the states before that of name.
func (c *copying) clear(id, name string) (err error) {
	given, complete := orderState(name)
	for _, old := range c.there[id] {
		if n, m := orderState(old); old != name && n <= given && m <= complete {
			err = errors.Join(err, c.Remove(old))
		}
	}
	if err != nil {
		err = fmt.Errorf("a file of an earlier state of the deletion %s is left beside %s: %w", id, name, err)
	}
	return err
}

func orderState(name string) (given, complete int) {
	part := orderName.FindStringSubmatch(name)
	if part == nil {
		return 0, 0
	}
	given, _ = strconv.Atoi(part[2])
	complete, _ = strconv.Atoi(part[3])
	return given, complete
}
