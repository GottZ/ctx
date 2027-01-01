package cold

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// AdoptRequest is what Adopt is asked for.
type AdoptRequest struct {
	// Apply: enter in the catalog what is found fit; without it nothing is written,
	// neither there nor in the directory.
	Apply bool
	// Store is the id in the directory's marker. It has to be given to take over a
	// directory whose marker names another database.
	Store string
	// DeletionsRepeated: every deletion of archive rows that was run after the dump
	// was taken has been run again on this database, up to the time it ran at then, or
	// there was none. A dump does not have the orders of those, nothing else has them
	// either, and a file can hold their rows. So without this word no file is taken
	// that would make a row readable which the table does not have. The word does not
	// make a purge reach a block that came after the dump (AdoptedFile.UnknownBlocks).
	DeletionsRepeated bool
}

// Adopted is the account of Adopt.
type Adopted struct {
	Applied bool   `json:"applied"`
	Place   string `json:"place"`
	Store   string `json:"store"`
	// OtherDatabase is the database that the marker named when Adopt came; "": this one.
	OtherDatabase string `json:"other_database,omitempty"`
	// Known are the files that the catalog has already.
	Known int `json:"known"`
	// Files are the others, by name, and the known ones that something is wrong with: those that are taken, or would be, and those that
	// stay out.
	Files []AdoptedFile `json:"files"`
}

// AdoptedFile is one file of the directory, or one that the catalog misses there.
type AdoptedFile struct {
	File       string `json:"file"`
	Day        string `json:"day,omitempty"`
	Generation int    `json:"generation,omitempty"`
	Rows       int    `json:"rows"`
	InTable    int    `json:"in_table"` // of its rows
	// State is what the catalog has the file as from now on, or would: packed (the
	// table has its rows) or cold (they are in the file alone). "": the file stays
	// out, untouched, and Reason says why.
	State string `json:"state,omitempty"`
	// Orders are the erasure orders that take rows of the file. No reader shows such
	// a row, and `manage call-archive-apply` takes it out of the file.
	Orders int `json:"orders"`
	// RowsTaken are the rows of the file that these orders take, and ByOrder says it of
	// each: one with an as_of of today takes also what came after the deletion that it
	// is to repeat.
	RowsTaken int          `json:"rows_taken"`
	ByOrder   []OrderTakes `json:"by_order,omitempty"`
	// UnknownBlocks are the other rows that are in the file alone and show a block this
	// database does not have. It came after the dump. If it was purged as well, no
	// purge that is run again names it, and the row is readable.
	UnknownBlocks int    `json:"rows_of_unknown_blocks"`
	Reason        string `json:"reason,omitempty"`
}

// OrderTakes is what one erasure order takes of a file.
type OrderTakes struct {
	Order  string    `json:"order"`
	Covers string    `json:"covers"`
	AsOf   time.Time `json:"as_of"`
	Rows   int       `json:"rows"`
}

// Adopt takes the files of o.Dir into the catalog that a restored catalog does not
// know: those of days that were packed, or written anew, after the dump was taken. It
// removes no file and changes none but the marker. A file that is left out stays where
// it is, and its reason is told.
//
//  1. the marker is bound to this database, when q names it (claim)
//  2. of the files of a day the one of the highest generation counts. An older one
//     holds rows that were deleted since; it is never taken, also not in the place of
//     one that is damaged, or of which only another name is left (remnant)
//  3. the file is read whole and has to be the one that its name says, and its rows
//     are held against the table. The table has all of them: the day is packed. It has
//     none, which a chunk without rows does not change: the day is cold. Anything
//     between the two would lose rows or show them twice, and the file stays out
//  4. the orders that were given since the file was read are held against its rows and
//     name it from the same transaction on, so no reader shows a deleted row
//
// A packed day whose rows the table lost, as after a dump without the archive's rows,
// becomes cold by the same rules.
func Adopt(ctx context.Context, o Options, q AdoptRequest) (*Adopted, error) {
	ctx, unlock, err := lockRun(ctx, o.Pool)
	if err != nil {
		return nil, err
	}
	defer unlock()
	d, err := openDirectory(o.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.root.Close() }()
	res := &Adopted{Applied: q.Apply, Place: o.Dir, Files: []AdoptedFile{}}
	a := &adoption{q: q, res: res, place: &place{disk: d, dir: o.Dir}, options: o}
	if o.test.disk != nil {
		a.place.disk = o.test.disk(d)
	}
	if err := a.claim(ctx, d); err != nil {
		return nil, err
	}
	if err := a.look(ctx, d); err != nil {
		return nil, err
	}
	for _, day := range slices.SortedFunc(maps.Keys(a.days), time.Time.Compare) {
		if err := a.day(ctx, day); err != nil {
			return nil, withCause(ctx, err)
		}
	}
	slices.SortStableFunc(res.Files, func(a, b AdoptedFile) int { return cmp.Compare(a.File, b.File) })
	return res, nil
}

// adoption is one Adopt.
type adoption struct {
	q       AdoptRequest
	res     *Adopted
	options Options
	place   *place
	names   map[string]bool             // every name in the directory
	days    map[time.Time][]*foundFile  // the files that the catalog does not know
	remains map[time.Time][]remnant     // of files that are not there
	catalog map[time.Time]*catalogEntry // the first part of each day
}

// foundFile is a file of the directory by its name.
type foundFile struct {
	name       string
	generation int
	attempt    string
	idx        *arcfile.Index // nil: it is not whole, or not what its name says
}

// remnant is a name that a file of a day has left while the file is not there: its
// index, a link, a directory, a copy with another ending, a file that was not finished.
// It says that there was such a generation, or was to be.
type remnant struct {
	name       string
	generation int
	attempt    string
}

// catalogEntry is what the catalog has of a day.
type catalogEntry struct {
	ID, State  string
	Start      time.Time
	Generation int
	Attempt    string
	File, Copy string // its current copy in this place
}

func (e *catalogEntry) published() bool { return e != nil && e.State != "packing" }

// claim is step 1. A directory without a marker is nobody's, and one of another
// database is taken only by the id in its marker, which the operator reads in the
// report of a run without Apply: that the database is a copy of the other one, and that
// the other one does not use the directory any more, nothing in either of them says.
func (a *adoption) claim(ctx context.Context, d directory) error {
	want, known, err := thisDatabase(ctx, a.options.Pool)
	if err != nil {
		return err
	}
	b, err := d.root.ReadFile(markerName)
	if err != nil {
		return refuse("%s says whose files these are, and cannot be read: %v. Is the disk mounted? Nothing was written", markerName, err)
	}
	m, err := readMarker(b, a.place.dir)
	if err != nil {
		return err
	}
	var instead []string
	if !slices.Contains(known.ids, m.ID) {
		if instead = known.ids; !known.unused {
			return refuse("%s is not the place the catalog knows for the archive's files (%s). Nothing was written", a.place.dir, known.at[0])
		}
	}
	if a.q.Store != "" && a.q.Store != m.ID {
		return refuse("the marker of %s has the id %s, not %s. Nothing was written", a.place.dir, m.ID, a.q.Store)
	}
	var retired bool
	if err := a.options.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive_stores WHERE id = $1::uuid AND retired_at IS NOT NULL)`, m.ID).Scan(&retired); err != nil {
		return fmt.Errorf("call archive: place: %w", err)
	}
	if retired {
		return refuse("the catalog has retired %s. Nothing was written", a.place.dir)
	}
	a.place.id, a.res.Store = m.ID, m.ID
	other := m.Cluster != want.Cluster || m.Database != want.Database
	if other {
		a.res.OtherDatabase = fmt.Sprintf("%q, cluster %s, oid %d", m.Name, m.Cluster, m.Database)
	}
	if !a.q.Apply {
		return nil
	}
	if other && a.q.Store == "" {
		return refuse("%s belongs to another database (%s; this one is %q, cluster %s, oid %d). If this database was restored from a dump of that one, and that one does not use the directory any more, name the directory's id: %s. Nothing was written",
			a.place.dir, a.res.OtherDatabase, want.Name, want.Cluster, want.Database, m.ID)
	}
	if st, err := d.root.Stat("."); err != nil {
		return refuse("archive.cold_dir: %v", err)
	} else if uid, known := ownerOf(st); !known {
		return refuse("whom %s belongs to cannot be told on this system. Nothing was written", a.place.dir)
	} else if uid != os.Geteuid() {
		return refuse("%s belongs to uid %d, and this is uid %d: ctxd could not read what this run writes there. Run it as that user. Nothing was written", a.place.dir, uid, os.Geteuid())
	}
	if err := enterPlace(ctx, a.options.Pool, m.ID, a.place.dir, instead); err != nil {
		return err
	}
	if other {
		m.Cluster, m.Database, m.Name = want.Cluster, want.Database, want.Name
		if err := bindMarker(a.place, m); err != nil {
			return refuse("%s cannot be written: %v", a.place.dir, err)
		}
		if err := a.audit(ctx, a.options.Pool, m.ID, map[string]any{"place": a.place.dir, "store": m.ID, "other_database": a.res.OtherDatabase}); err != nil {
			return err
		}
		slog.Warn("call archive: the directory belongs to this database from now on, and the other one is refused there", "place", a.place.dir, "store", m.ID, "other_database", a.res.OtherDatabase)
	}
	return nil
}

// bindMarker puts m in the place of the marker that is there.
func bindMarker(out disk, m marker) error {
	const tmp = markerName + ".tmp"
	if err := out.Remove(tmp); err != nil { // of a run that stopped here
		return err
	}
	if err := write(out, tmp, m.encode); err != nil {
		return errors.Join(err, out.Remove(tmp))
	}
	return errors.Join(out.Replace(tmp, markerName), out.Sync())
}

var archiveName = regexp.MustCompile(`^(\d{4}-\d\d-\d\d)\.p([1-9]\d*)\.g([1-9]\d*)\.([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})` + regexp.QuoteMeta(arcfile.Suffix) + `$`)

// anyName is how every name begins that ctx gives to something of a day's first file.
var anyName = regexp.MustCompile(`^(\d{4}-\d\d-\d\d)\.p1\.g([1-9]\d*)(?:\.([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}))?(?:\.|$)`)

// remainders are the remnants among the names. known are the files of the catalog.
func (a *adoption) remainders(known map[string]string) {
	a.remains = map[time.Time][]remnant{}
	of := func(name string) (day time.Time, r remnant, ok bool) {
		part := anyName.FindStringSubmatch(name)
		if part == nil {
			return day, r, false
		}
		day, err := time.Parse(time.DateOnly, part[1])
		generation, err2 := strconv.Atoi(part[2])
		return day, remnant{name: name, generation: generation, attempt: part[3]}, errors.Join(err, err2) == nil
	}
	there := map[string]bool{} // the attempts whose file is in the directory, or was removed by ctx
	for name, state := range known {
		if _, r, ok := of(name); ok && (state == "removed" || a.names[name]) {
			there[r.attempt] = true
		}
	}
	for _, files := range a.days {
		for _, f := range files {
			there[f.attempt] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(a.names)) {
		day, r, ok := of(name)
		if !ok || r.attempt != "" && there[r.attempt] {
			continue
		}
		a.remains[day] = append(a.remains[day], r)
		if entry := a.catalog[day]; !strings.Contains(name, arcfile.Suffix) && (!entry.published() || r.generation > entry.Generation) {
			a.leave(AdoptedFile{File: name, Day: day.Format(time.DateOnly), Generation: r.generation}, "it is what is left of a file that is not there")
		}
	}
}

// later is a remnant of a generation that came after f, or can have been the one that
// counted in its place; nil: there is none. The catalog says which one of a generation
// counted when it has the file (packedAlready, which names no attempt). A run that was
// stopped before its file had a name (attempt.tmp) is none: nobody ever read that file.
func (a *adoption) later(day time.Time, f *foundFile) *remnant {
	for i, r := range a.remains[day] {
		if r.generation > f.generation || r.generation == f.generation && f.attempt != "" && r.attempt != f.attempt {
			return &a.remains[day][i]
		}
	}
	return nil
}

const laterRemnant = "%s is left of generation %d of the day, whose file is not there: whether this one holds rows that were deleted since cannot be told. If you know that it holds none, or have deleted them here once more, move that name out of the directory and ask again"

// look lists the directory beside the catalog.
func (a *adoption) look(ctx context.Context, d directory) error {
	entries, err := fs.ReadDir(d.root.FS(), ".")
	if err != nil {
		return refuse("%s cannot be read: %v", a.place.dir, err)
	}
	a.names, a.days, a.catalog = map[string]bool{}, map[time.Time][]*foundFile{}, map[time.Time]*catalogEntry{}
	copies := map[string]string{} // name to state, of every generation
	if err := pgxdb.Read(ctx, a.options.Pool, pgxdb.At("call archive: adopt"), func(tx pgx.Tx) error {
		found, err := collectStructs[catalogEntry](tx.Query(ctx, `SELECT c.id::text, c.state, c.range_start, c.generation, coalesce(c.attempt::text, ''), coalesce(p.file_name, ''), coalesce(p.state, '')
		  FROM context_call_archive_cold c LEFT JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation AND p.store_id = $1::uuid WHERE c.part = 1`, a.place.id))
		if err != nil {
			return err
		}
		for i := range found {
			a.catalog[found[i].Start.UTC()] = &found[i]
		}
		rows, err := tx.Query(ctx, `SELECT file_name, state FROM context_call_archive_copies WHERE store_id = $1::uuid`, a.place.id)
		if err != nil {
			return err
		}
		var name, state string
		_, err = pgx.ForEachRow(rows, []any{&name, &state}, func() error { copies[name] = state; return nil })
		return err
	}); err != nil {
		return fmt.Errorf("call archive: adopt: the catalog: %w", err)
	}
	for _, e := range entries {
		name := e.Name()
		a.names[name] = true
		if !strings.Contains(name, arcfile.Suffix) {
			continue
		}
		state, known := copies[name]
		switch part := archiveName.FindStringSubmatch(name); {
		case known && state == "removed":
			a.leave(AdoptedFile{File: name}, "the catalog has it as removed: a later generation took its place, or no row was left of it")
		case known:
			a.res.Known++
		case part == nil || !e.Type().IsRegular():
			a.leave(AdoptedFile{File: name}, "it is no finished file with a name that ctx gives one")
		case part[2] != "1":
			a.leave(AdoptedFile{File: name}, "it holds rows that came after the first file of the day, and this release reads no such file")
		default:
			day, err := time.Parse(time.DateOnly, part[1])
			generation, err2 := strconv.Atoi(part[3])
			if errors.Join(err, err2) != nil {
				a.leave(AdoptedFile{File: name}, "it is no finished file with a name that ctx gives one")
				continue
			}
			a.days[day] = append(a.days[day], &foundFile{name: name, generation: generation, attempt: part[4]})
		}
	}
	a.remainders(copies)
	for day, e := range a.catalog {
		switch {
		case e.State != "packed" && e.State != "cold" || e.Copy == "" || e.Copy == copyOffline:
		case !a.names[e.File]:
			a.leave(AdoptedFile{File: e.File, Day: day.Format(time.DateOnly), Generation: e.Generation}, "the catalog has the file as %s, and it is not in the directory", e.Copy)
		case e.State == "packed" && a.days[day] == nil:
			a.days[day] = []*foundFile{} // the table may have lost it
		}
	}
	return nil
}

func (a *adoption) leave(f AdoptedFile, format string, args ...any) {
	f.State, f.Reason = "", fmt.Sprintf(format, args...)
	a.res.Files = append(a.res.Files, f)
}

// day settles the files of one day.
func (a *adoption) day(ctx context.Context, day time.Time) error {
	r := &run{Options: a.options, place: a.place, start: day, end: day.AddDate(0, 0, 1)}
	entry := a.catalog[day]
	pick, err := a.pick(ctx, r, entry, a.days[day])
	rejected := pick == nil && len(a.days[day]) > 0
	if err == nil && pick == nil {
		pick, err = a.packedAlready(ctx, r, entry)
	}
	if err != nil || pick == nil {
		return err
	}
	f := AdoptedFile{File: pick.name, Day: day.Format(time.DateOnly), Generation: pick.generation}
	h, reason, err := pick.held(ctx, r, entry)
	if err != nil {
		return fmt.Errorf("call archive: adopt %s: %w", pick.name, err)
	}
	if reason != "" {
		a.leave(f, "%s", reason)
		return nil
	}
	f.Rows, f.InTable = len(h.inFile), h.same+h.changed
	v, err := h.decide(ctx, a.options.Pool, a.q)
	told := v                                                                                    // the counts, also of a file that stays out in the end
	same := err == nil && entry.published() && entry.File == pick.name && v.state == entry.State // as the catalog has it
	if err == nil && v.reason == "" && !same {
		if v.reason = a.besides(day, pick, rejected); v.reason == "" && a.q.Apply {
			if v, err = a.enter(ctx, r, h, f, v.state); v.reason == "" {
				told = v
			}
		}
	}
	if err != nil {
		return fmt.Errorf("call archive: adopt %s: %w", pick.name, err)
	}
	f.tell(told)
	switch {
	case v.reason != "":
		a.leave(f, "%s", v.reason)
	case same:
	default:
		f.State = v.state
		a.res.Files = append(a.res.Files, f)
		if a.q.Apply {
			slog.Info("call archive: the catalog has a file that it did not know", "file", f.File, "state", f.State, "rows", f.Rows, "in_table", f.InTable, "orders", f.Orders, "rows_taken", f.RowsTaken, "rows_of_unknown_blocks", f.UnknownBlocks)
		}
	}
	return nil
}

// besides is why pick stays out for what else the directory has of the day; "": it does
// not. rejected: a file that the catalog does not know was not taken.
func (a *adoption) besides(day time.Time, pick *foundFile, rejected bool) string {
	if rejected {
		return "another file of the day stays out: it can be a later one, and this one then holds rows that were deleted since"
	}
	if left := a.later(day, pick); left != nil {
		return fmt.Sprintf(laterRemnant, left.name, left.generation)
	}
	return ""
}

func (f *AdoptedFile) tell(v verdict) {
	f.Orders, f.RowsTaken, f.ByOrder, f.UnknownBlocks = len(v.orders), v.taken, v.orders, v.unknown
}

// audit writes down for good that somebody ran adopt, and what it did: the history
// that also has the purges. The command has no key, so the entry names the user of the
// system and of the database.
func (a *adoption) audit(ctx context.Context, q pgxdb.Execer, key string, did map[string]any) error {
	host, _ := os.Hostname()
	value, err := json.Marshal(did)
	if err != nil {
		return fmt.Errorf("call archive: adopt: the history: %w", err)
	}
	if _, err := q.Exec(ctx, `INSERT INTO context_settings_audit (entity_type, entity_key, action, new_value, metadata)
	 SELECT 'call_archive_adopt', $1, 'adopt', $2::jsonb, a.meta || jsonb_build_object('uid', $3::int, 'host', $4::text, 'db_user', session_user::text, 'deletions_repeated', $5::bool) FROM audit_actor_meta() a`,
		key, value, os.Geteuid(), host, a.q.DeletionsRepeated); err != nil {
		return fmt.Errorf("call archive: adopt: the history: %w", err)
	}
	return nil
}

const changedMeanwhile = "the archive changed while the file was read: ask again"

// packedAlready is the file that the catalog has the day packed in: the table may have
// lost the rows since. nil: there is none to ask.
func (a *adoption) packedAlready(ctx context.Context, r *run, entry *catalogEntry) (*foundFile, error) {
	if entry == nil || entry.State != "packed" || entry.Attempt != "" || entry.Copy != copyPresent || !a.names[entry.File] {
		return nil, nil
	}
	f := &foundFile{name: entry.File, generation: entry.Generation}
	var err error
	if f.idx, err = a.whole(ctx, r, f); err != nil || f.idx == nil {
		return nil, err
	}
	return f, nil
}

// whole reads a file whole and holds it against its name; nil: it is left out.
func (a *adoption) whole(ctx context.Context, r *run, f *foundFile) (*arcfile.Index, error) {
	src, err := a.place.Open(f.name)
	if err == nil {
		defer func() { _ = src.Close() }()
		var idx *arcfile.Index
		if idx, err = arcfile.Read(src, arcfile.ReaderOptions{Memory: r.Memory}, func(*arcfile.Row) error { return ctx.Err() }); err == nil && idx.Archive != nil {
			err = checkDay(idx, &arcfile.Archive{ID: idx.Archive.ID, RangeStart: &r.start, RangeEnd: &r.end, Part: 1, Generation: f.generation})
		} else if err == nil {
			err = errors.New("it does not say which range it holds")
		}
		if err == nil {
			err = uuid.Validate(idx.Archive.ID)
		}
		if err == nil {
			return idx, nil
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	a.leave(AdoptedFile{File: f.name, Day: r.start.Format(time.DateOnly), Generation: f.generation}, "it does not pass its check: %v", err)
	return nil, nil
}

// pick is step 2: the one file of those that the catalog does not know which can be
// the day's, or nil. Whatever is in doubt stays out.
func (a *adoption) pick(ctx context.Context, r *run, entry *catalogEntry, files []*foundFile) (*foundFile, error) {
	var good []*foundFile
	damaged := 0 // the highest generation of those that do not pass
	for _, f := range files {
		var err error
		if f.idx, err = a.whole(ctx, r, f); err != nil {
			return nil, err
		}
		if f.idx == nil {
			damaged = max(damaged, f.generation)
			continue
		}
		good = append(good, f)
	}
	if len(good) == 0 {
		return nil, nil
	}
	slices.SortFunc(good, func(a, b *foundFile) int { return b.generation - a.generation })
	out := func(f *foundFile, format string, args ...any) {
		a.leave(AdoptedFile{File: f.name, Day: r.start.Format(time.DateOnly), Generation: f.generation, Rows: int(f.idx.Rows)}, format, args...)
	}
	all := func(format string, args ...any) (*foundFile, error) {
		for _, f := range good {
			out(f, format, args...)
		}
		return nil, nil
	}
	top := good[0]
	for _, f := range good {
		if f.idx.Archive.ID != top.idx.Archive.ID {
			return all("the directory has files of two packings of the day, and nothing says which of them was published")
		}
	}
	switch {
	case entry.published() && entry.ID != top.idx.Archive.ID:
		return all("the catalog has another file for the day, %s, which is %s", cmp.Or(entry.File, entry.ID), entry.State)
	case entry.published() && entry.State != "packed" && entry.State != "cold":
		return all("the catalog has the file of the day as %s: every row of it was deleted, or it was given up", entry.State)
	case entry.published() && top.generation <= entry.Generation:
		return all("the catalog has generation %d of it: this one can hold rows that were deleted since", entry.Generation)
	case damaged >= top.generation:
		return all("a file of generation %d does not pass its check: whether this one holds rows that were deleted since cannot be told", damaged)
	case len(good) > 1 && good[1].generation == top.generation:
		return all("the directory has two files of the highest generation, and each can lack a deletion that the other has")
	case entry != nil && entry.Attempt != "" && entry.Attempt != top.attempt && a.leftBy(entry.Attempt):
		return all("the catalog has a run over that day that was stopped, attempt %s, and its files are there: start ctxd with this directory, which clears them or says why it does not, and adopt again", entry.Attempt)
	}
	if left := a.later(r.start, top); left != nil {
		return all(laterRemnant, left.name, left.generation)
	}
	for _, f := range good[1:] {
		out(f, "there is a later generation of it: this one holds rows that were deleted since")
	}
	return top, nil
}

// leftBy says whether the directory has a file of the attempt.
func (a *adoption) leftBy(attempt string) bool {
	for name := range a.names {
		if strings.Contains(name, attempt) {
			return true
		}
	}
	return false
}

// held is a file whose rows were held against the table.
type held struct {
	of      *foundFile
	entry   *catalogEntry // nil: the catalog has nothing of the day
	inFile  map[uuid.UUID]fileRow
	lost    map[uuid.UUID]store.ArchiveRow // those that the table does not have
	same    int                            // those that it has as they are in the file
	changed int                            // those that it has otherwise
}

// held reads f whole and holds its rows against the table. reason: it stays out.
func (f *foundFile) held(ctx context.Context, r *run, entry *catalogEntry) (h *held, reason string, err error) {
	inTable, err := r.idsInTable(ctx)
	if err != nil {
		return nil, "", err
	}
	idx, inFile, lost, err := r.rowsOf(ctx, f.name, inTable)
	switch {
	case ctx.Err() != nil:
		return nil, "", ctx.Err()
	case err != nil:
		return nil, fmt.Sprintf("it cannot be read: %v", err), nil
	case idx.File.SHA256 != f.idx.File.SHA256:
		return nil, "it was changed while it was read", nil
	}
	h = &held{of: f, entry: entry, inFile: inFile, lost: lost}
	if h.same, err = r.compare(ctx, inFile, func(uuid.UUID, map[string]bool) error { h.changed++; return nil }); err != nil {
		return nil, "", err
	}
	if len(lost)+h.same+h.changed != len(inFile) { // in the table when it was asked, and gone when they were read
		return nil, changedMeanwhile, nil
	}
	return h, "", nil
}

// verdict is what becomes of a file.
type verdict struct {
	state   string
	orders  []OrderTakes // that take rows of it
	taken   int          // the rows that they take
	unknown int          // see AdoptedFile.UnknownBlocks
	reason  string       // it stays out
}

// decide is step 3, and what step 4 goes by. Of the orders it takes those that deleted
// since the file was begun (store.ArchiveOrdersSince says which). An older one that
// takes a row by its words leaves open whether the row was deleted: it is no reason to
// take the row away, and none to show it. A deletion that was run again and names a
// time before the file was begun is such an older one: the row was there after it, so
// what is run again is not what was run then (a scope had another owner, a block other
// tags), or its time is too late, or the first run was still at work when the file was
// begun.
func (h *held) decide(ctx context.Context, q pgxdb.Querier, by AdoptRequest) (v verdict, err error) {
	blocks := map[uuid.UUID]bool{}
	for _, row := range h.lost {
		for _, b := range row.Blocks {
			blocks[b] = true
		}
	}
	shown := slices.Collect(maps.Keys(blocks))
	archive := h.of.idx.Archive.ID
	ever, err := store.ArchiveOrdersSince(ctx, q, archive, time.Time{}, shown)
	if err != nil {
		return v, err
	}
	since, err := store.ArchiveOrdersSince(ctx, q, archive, begun(archive), shown)
	if err != nil {
		return v, err
	}
	have, err := collect[uuid.UUID](q.Query(ctx, `SELECT id FROM context_blocks WHERE id = ANY($1::uuid[])`, shown))
	if err != nil {
		return v, err
	}
	for _, b := range have {
		delete(blocks, b)
	}
	takes := make([]int, len(since.List))
	unnamed, doubtful := 0, 0
	for _, row := range h.lost {
		taking := since.Taking(row)
		for _, i := range taking {
			takes[i]++
		}
		if len(taking) > 0 {
			v.taken++
			continue
		}
		unnamed++
		if len(ever.Taking(row)) > 0 {
			doubtful++
		}
		if slices.ContainsFunc(row.Blocks, func(b uuid.UUID) bool { return blocks[b] }) {
			v.unknown++
		}
	}
	for i, n := range takes {
		if o := &since.List[i]; n > 0 {
			v.orders = append(v.orders, OrderTakes{Order: o.ID, Covers: o.Covers, AsOf: o.AsOf, Rows: n})
		}
	}
	inTable := h.same + h.changed
	switch {
	case h.changed > 0:
		v.reason = fmt.Sprintf("%d of its %d rows have another content in the table", h.changed, len(h.inFile))
	case doubtful > 0:
		v.reason = fmt.Sprintf("an erasure order from before the file was begun (%s), or one that was given now for a time before it (as_of), takes %d of its rows by its words. They were in the table after that: whether they were deleted cannot be told. If they are to go, delete them here once more with a later as_of. If they are not, this database is not to have that order: restore the dump again, and repeat what was deleted then and no more",
			begun(h.of.idx.Archive.ID).Format(time.RFC3339), doubtful)
	case inTable == 0 && unnamed > 0 && !by.DeletionsRepeated:
		v.reason = fmt.Sprintf("%d of its %d rows are in the file alone, and rows can have been deleted after the dump was taken, by an order that this database does not have. Repeat those deletions here, each with the time it ran at (as_of), then say that you did, or that there were none", unnamed, len(h.inFile))
	case inTable == 0:
		v.state = "cold"
	case unnamed > 0:
		v.reason = fmt.Sprintf("the table has %d of its %d rows, and %d are nowhere else: as packed those would be shown nowhere, as cold the others twice", inTable, len(h.inFile), unnamed)
	case h.entry.published() && h.entry.State == "cold":
		v.reason = "the catalog has the day as cold, and the table has its rows"
	default:
		v.state = "packed"
	}
	return v, nil
}

// begun is when the packing of an archive began: its id is of that moment, by the clock of
// the database that it was packed from (store.ClockID), or of a ctxd before that.
func begun(archive string) time.Time {
	id, err := uuid.Parse(archive)
	if err != nil || id.Version() != 7 {
		return time.Time{} // every order counts
	}
	return time.Unix(id.Time().UnixTime()).UTC()
}

// enter is step 4: one transaction under the erase lock, so every deletion lies wholly
// before it, and its order is read here, or wholly after it, and finds the file in the
// catalog. The rows of the table are looked for once more, and what was decided has to
// hold still.
func (a *adoption) enter(ctx context.Context, r *run, h *held, f AdoptedFile, state string) (v verdict, err error) {
	err = pgxdb.Write(ctx, a.options.Pool, pgxdb.At("call archive: adopt"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, record.LockWait.Milliseconds())); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, record.EraseLockSQL); err != nil {
			return err
		}
		late, _, _, err := r.lateIn(ctx, tx, h.inFile, h.same)
		if err != nil {
			return err
		}
		if v, err = h.decide(ctx, tx, a.q); err != nil {
			return err
		}
		if v.reason != "" || v.state != state {
			return errChanged
		}
		if err := a.enterFile(ctx, tx, h, state); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT u.id, $1::uuid FROM unnest($2::uuid[]) AS u(id) ON CONFLICT DO NOTHING`, h.of.idx.Archive.ID, ids(v.orders)); err != nil {
			return fmt.Errorf("the orders: %w", err)
		}
		f.State = state
		f.tell(v)
		if err := a.audit(ctx, tx, f.File, map[string]any{"file": f, "archive_id": h.of.idx.Archive.ID, "store": a.place.id}); err != nil {
			return err
		}
		return r.enterLate(ctx, tx, 2, late)
	})
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, errChanged):
		return verdict{reason: changedMeanwhile}, nil
	case errors.As(err, &pg) && pg.Code == "55P03":
		return verdict{reason: "a deletion of archive rows is running: ask again when it is done"}, nil
	}
	return v, err
}

func ids(orders []OrderTakes) []string {
	list := make([]string, len(orders))
	for i := range orders {
		list[i] = orders[i].Order
	}
	return list
}

// enterFile writes the catalog row of the file and of its copy. What the catalog had
// of the day is as it was read: the run lock is held, and nothing else changes it but
// a file that is set offline.
func (a *adoption) enterFile(ctx context.Context, tx pgx.Tx, h *held, state string) error {
	id, attempt := h.of.idx.Archive.ID, attempt{archive: h.of.idx.Archive.ID, id: newID()}
	one := func(sql string, args ...any) error {
		tag, err := tx.Exec(ctx, sql, args...)
		if err == nil && tag.RowsAffected() != 1 {
			err = errChanged
		}
		return err
	}
	const cold = `cold_at = CASE WHEN $2 = 'cold' THEN coalesce(cold_at, statement_timestamp()) END`
	if h.entry.published() && h.entry.File == h.of.name {
		return one(`UPDATE context_call_archive_cold SET state = $2, `+cold+` WHERE id = $1::uuid AND state = $3 AND generation = $4 AND attempt IS NULL`, id, state, h.entry.State, h.entry.Generation)
	}
	if h.entry.published() {
		if err := one(`UPDATE context_call_archive_cold SET attempt = $2::uuid WHERE id = $1::uuid AND state = $3 AND generation = $4`, id, attempt.id, h.entry.State, h.entry.Generation); err != nil {
			return err
		}
		// The file before it holds what was deleted since. ctxd removes it as it does
		// after a rewrite of its own; adopt does not.
		was := "removed"
		if a.names[h.entry.File] {
			was = "replaced"
		}
		// A copy in another place is still to go as well (rewrite.enterResult).
		if _, err := tx.Exec(ctx, `UPDATE context_call_archive_copies SET state = CASE WHEN store_id = $2::uuid THEN $3 ELSE 'replaced' END,
		   removed_at = CASE WHEN store_id = $2::uuid AND $3 = 'removed' THEN statement_timestamp() END
		  WHERE archive_id = $1::uuid AND (state IN ('present', 'offline', 'damaged') OR state = 'missing' AND store_id = $2::uuid)`, id, a.place.id, was); err != nil {
			return err
		}
	} else {
		if h.entry != nil { // the day was owed this file
			if err := one(`DELETE FROM context_call_archive_cold WHERE id = $1::uuid AND state = 'packing' AND coalesce(attempt::text, '') = $2`, h.entry.ID, h.entry.Attempt); err != nil {
				return err
			}
		}
		if err := one(`INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) VALUES ($1::uuid, $2, $3, 'packing', $4::uuid)`, id, h.of.idx.Archive.RangeStart, h.of.idx.Archive.RangeEnd, attempt.id); err != nil {
			return err
		}
	}
	if err := setIndex(ctx, tx, attempt, h.of.idx, `, state = 'packed', generation = `+strconv.Itoa(h.of.generation)+`, packed_at = coalesce(packed_at, statement_timestamp()), attempt = NULL WHERE id = $1::uuid AND attempt = $2::uuid`); err != nil {
		return err
	}
	if err := one(`UPDATE context_call_archive_cold SET state = $2, `+cold+` WHERE id = $1::uuid`, id, state); err != nil {
		return err
	}
	return one(`INSERT INTO context_call_archive_copies (archive_id, generation, store_id, file_name, file_bytes, file_sha256, state, checked_at)
	  SELECT id, generation, $2::uuid, $3, file_bytes, file_sha256, 'present', statement_timestamp() FROM context_call_archive_cold WHERE id = $1::uuid`, id, a.place.id, h.of.name)
}

// collectStructs is collect for rows of more than one column.
func collectStructs[T any](found pgx.Rows, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(found, pgx.RowToStructByPos[T])
}

// encode writes m as the marker file has it.
func (m marker) encode(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(m)
}
