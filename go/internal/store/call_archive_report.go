package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// The report over the call archive's files (migration 216, issue #698): which
// of them a request for access or erasure has to bring back. It reads the
// catalog, never a file, and answers from the index a file was published with.
// That index is exact, so a file that lacks what was asked for is out; where the
// index counts rows that do not say it, the file cannot be ruled out, and the
// report says that instead of leaving it away.

// ArchiveQuestion is what a report is asked: rows that name one of its tenants
// or scopes, that show one of its blocks, or whose call one of its API keys or
// consumers made. Any of them is enough, since the identifiers of one person
// come from several of these. Since and Until narrow it to files whose range
// overlaps [Since, Until), and the table's rows to those begun in it.
type ArchiveQuestion struct {
	TenantIDs, Scopes, APIKeyIDs, ConsumerIDs, BlockIDs []string

	Since, Until *time.Time
}

// ArchiveMatches is the number of rows per asked value that is there; S and B
// are what is known of a scope and of a block.
type ArchiveMatches[S, B any] struct {
	TenantID   map[string]int64 `json:"tenant_id,omitempty"`
	Scope      map[string]S     `json:"scope,omitempty"`
	APIKeyID   map[string]int64 `json:"api_key_id,omitempty"`
	ConsumerID map[string]int64 `json:"consumer_id,omitempty"`
	BlockID    B                `json:"block_id,omitempty"`
}

// ArchiveReport is the answer.
type ArchiveReport struct {
	AsOf time.Time `json:"as_of"`
	// FilesChecked: the published files whose range the question covers.
	FilesChecked int64 `json:"files_checked"`
	// InTable: what the table itself still holds, the days included that are in
	// a file as well.
	InTable ArchiveTableRows `json:"in_table"`
	// Access: the files with asked rows that are nowhere else.
	Access int64 `json:"files_for_access"`
	// Erasure: the files with asked rows that an order still has to be applied to.
	Erasure int64 `json:"files_for_erasure"`
	// Files hold rows that were asked for, or wait for an order of an asked tenant
	// or over an asked scope.
	Files []ArchiveFile `json:"files"`
	// NotExcluded hold none that say so, and rows that do not say it.
	NotExcluded []ArchiveFile `json:"not_excluded"`
	// Unpublished are the files of days in the question's range that a packing
	// run has open, or left when it was stopped: nobody knows yet what is in one,
	// and any row of its day can be (openAttempt).
	Unpublished []UnpublishedFile `json:"unpublished_files"`
	// Owed are the days in the question's range whose packing was begun and has no file
	// yet: those of Unpublished, and those of which nothing is left but the entry.
	Owed []OwedArchiveDay `json:"owed_days"`
	// Unfinished: deletions that run now or stopped part-way, whatever was asked.
	Unfinished []UnfinishedErasure `json:"unfinished_deletions"`
}

// ArchiveTableRows counts rows of context_call_archive.
type ArchiveTableRows struct {
	Rows    int64                                   `json:"rows"`
	Matches ArchiveMatches[int64, map[string]int64] `json:"matches"`
	// RowsWithoutLog, for a question about a caller alone: rows of the range
	// whose caller is not known, because their call has no context_llm_log row.
	RowsWithoutLog *int64 `json:"rows_without_log,omitempty"`
}

// ArchiveFile is one file of the catalog as the report shows it.
type ArchiveFile struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"` // of its current generation; "" when no place holds it
	State      string     `json:"state"`
	Generation int        `json:"generation"`
	RangeStart time.Time  `json:"range_start"`
	RangeEnd   time.Time  `json:"range_end"`
	Part       int        `json:"part"`
	Rows       int64      `json:"rows"`
	FirstRow   *time.Time `json:"first_row"`
	LastRow    *time.Time `json:"last_row"`
	Bytes      int64      `json:"bytes"`
	SHA256     string     `json:"sha256"`
	// Matches counts rows of the whole file: of a scope by the tenant that owned
	// it when the file was written ("": nobody), because the name can have had
	// several owners; of a block the index says that it is in there, not how
	// often.
	Matches ArchiveMatches[map[string]int64, []string] `json:"matches"`
	// Unknown counts, per question asked, the rows that do not say it.
	Unknown map[string]int64 `json:"rows_that_do_not_say,omitempty"`
	// OnlyInFile: the rows are not in the table any more.
	OnlyInFile bool `json:"only_in_file"`
	// Reachable: a place ctx can read holds the current generation.
	Reachable bool              `json:"reachable"`
	Copies    []ArchiveCopy     `json:"copies"`
	Erasures  []ArchiveErasures `json:"open_erasures"`
}

// UnpublishedFile is a file that no deletion's orders name.
type UnpublishedFile struct {
	// Attempt is in the name of each of its files in archive.cold_dir.
	Attempt    string    `json:"attempt"`
	RangeStart time.Time `json:"range_start"`
	RangeEnd   time.Time `json:"range_end"`
	Part       int       `json:"part"`
	StartedAt  time.Time `json:"started_at"`
	// Kept is why the finished file of a stopped run is still there. The catalog does
	// not know: the instance that has the directory finds out before each run of its
	// janitor, and whoever asks there adds it (record.KeptFiles).
	Kept *callarchive.KeptFile `json:"kept,omitempty" db:"-"`
}

// ArchiveCopy is one generation of a file in one place. The generations before
// the current one are listed too: a backup of the place can still hold them.
type ArchiveCopy struct {
	Generation int        `json:"generation"`
	StoreID    string     `json:"store_id"`
	Place      string     `json:"place"`
	PlaceNote  *string    `json:"place_note,omitempty"`
	File       string     `json:"file"`
	Bytes      int64      `json:"bytes"`
	SHA256     string     `json:"sha256"`
	State      string     `json:"state"`
	Note       *string    `json:"note,omitempty"`
	CheckedAt  *time.Time `json:"checked_at"`
	RemovedAt  *time.Time `json:"removed_at,omitempty"`
}

// ArchiveErasures is the open orders of one deletion for one file.
type ArchiveErasures struct {
	DeletionID string    `json:"deletion_id"`
	Reason     string    `json:"reason"`
	TenantID   *string   `json:"tenant_id"`
	RequestID  *string   `json:"request_id"`
	Orders     int64     `json:"orders"`
	FirstAt    time.Time `json:"first_at"`
	LastAt     time.Time `json:"last_at"`
}

// UnfinishedErasure is an order whose deletion runs now or stopped part-way.
type UnfinishedErasure struct {
	OrderID    string    `json:"order_id"`
	DeletionID string    `json:"deletion_id"`
	Reason     string    `json:"reason"`
	Covers     string    `json:"covers"`
	Scopes     []string  `json:"scopes"`
	TenantID   *string   `json:"tenant_id"`
	RequestID  *string   `json:"request_id"`
	AsOf       time.Time `json:"as_of"`
	StartedAt  time.Time `json:"started_at"`
}

// reportFilesSQL reads the published files whose range overlaps [$6, $7), each
// with what it holds of the asked tenants ($1), scopes ($2), API keys ($3),
// consumers ($4) and blocks ($5), and with
// the rows that do not say it. A packed file is a copy as long as its day is in
// the table; where the table holds no row of the range any more (a day dropped
// for its age before the catalog knew), the file is what is left. The last
// column: the file waits for an order of an asked tenant or over an asked scope.
// Its index need not say so: its rows can name others' scopes and show a block of
// the tenant, and once the tenant is deleted its order alone knows that block.
const reportFilesSQL = `WITH b AS (
  SELECT f.id, array_agg(q.id::text ORDER BY q.id) AS ids
    FROM unnest($5::uuid[]) AS q(id), ctx_call_archive_files_of(ARRAY[q.id]) AS f(id) GROUP BY f.id
)
SELECT c.id::text, c.state, c.generation, c.range_start, c.range_end, c.part, c.rows, c.first_row, c.last_row, c.file_bytes, encode(c.file_sha256, 'hex'),
       (SELECT jsonb_object_agg(k, c.tenants->k) FROM unnest($1::text[]) k WHERE c.tenants ? k),
       (SELECT jsonb_object_agg(k, c.scopes->k) FROM unnest($2::text[]) k WHERE c.scopes ? k),
       (SELECT jsonb_object_agg(k, c.api_keys->k) FROM unnest($3::text[]) k WHERE c.api_keys ? k),
       (SELECT jsonb_object_agg(k, c.consumers->k) FROM unnest($4::text[]) k WHERE c.consumers ? k),
       b.ids, c.rows_without_tenant, c.rows_without_scope, c.rows_without_log, c.rows_without_block_ids,
       c.state = 'cold' OR NOT EXISTS (SELECT 1 FROM context_call_archive a WHERE a.created_at >= c.range_start AND a.created_at < c.range_end),
       EXISTS (SELECT 1 FROM context_call_archive_erasure_targets g JOIN context_call_archive_erasures e ON e.id = g.erasure_id
         WHERE g.archive_id = c.id AND g.applied_at IS NULL AND (e.tenant_id = ANY($1::text[]::uuid[]) OR e.scopes && $2::text[]))
  FROM context_call_archive_cold c LEFT JOIN b ON b.id = c.id
 WHERE ` + publishedFile + ` AND ($6::timestamptz IS NULL OR c.range_end > $6) AND ($7::timestamptz IS NULL OR c.range_start < $7)
 ORDER BY c.range_start, c.range_end, c.part`

const reportUnpublishedSQL = `SELECT c.attempt::text, c.range_start, c.range_end, c.part, c.created_at FROM context_call_archive_cold c
 WHERE ` + openAttempt + ` AND ($1::timestamptz IS NULL OR c.range_end > $1) AND ($2::timestamptz IS NULL OR c.range_start < $2) ORDER BY c.range_start, c.part`

const reportCopiesSQL = `SELECT p.archive_id::text, p.generation, p.store_id::text, s.place, s.note, p.file_name, p.file_bytes, encode(p.file_sha256, 'hex'),
       p.state, p.note, p.checked_at, p.removed_at
  FROM context_call_archive_copies p JOIN context_call_archive_stores s ON s.id = p.store_id
 WHERE p.archive_id = ANY($1::uuid[]) ORDER BY p.archive_id, p.generation DESC, s.created_at, s.id`

const reportErasuresSQL = `SELECT g.archive_id::text, e.deletion_id::text, e.reason, e.tenant_id::text, e.request_id, count(*), min(e.created_at), max(e.created_at)
  FROM context_call_archive_erasure_targets g JOIN context_call_archive_erasures e ON e.id = g.erasure_id
 WHERE g.applied_at IS NULL AND g.archive_id = ANY($1::uuid[])
 GROUP BY g.archive_id, e.deletion_id, e.reason, e.tenant_id, e.request_id ORDER BY g.archive_id, min(e.created_at), e.deletion_id`

// reportUnfinishedSQL: an order that is not complete, unless a later deletion
// of at least the same scopes went through, for the same tenant or by the names
// alone: it took what the first one left.
const reportUnfinishedSQL = `SELECT e.id::text, e.deletion_id::text, e.reason, e.covers, e.scopes, e.tenant_id::text, e.request_id, e.as_of, e.created_at
  FROM context_call_archive_erasures e
 WHERE e.completed_at IS NULL AND NOT EXISTS (SELECT 1 FROM context_call_archive_erasures l
         WHERE l.completed_at IS NOT NULL AND l.covers IN (e.covers, 'scopes') AND l.scopes @> e.scopes AND l.as_of >= e.as_of
           AND (l.tenant_id IS NULL OR l.tenant_id = e.tenant_id))
 ORDER BY e.created_at, e.id`

// The table's side. $1 to $5 are the question as in reportFilesSQL, $6 and $7
// its range. A caller stands in the call's context_llm_log row alone, joined
// over the call id its metadata carries.
const (
	reportRange   = ` AND ($6::timestamptz IS NULL OR a.created_at >= $6) AND ($7::timestamptz IS NULL OR a.created_at < $7)`
	reportCallID  = `CASE WHEN pg_input_is_valid(l.metadata->>'call_id', 'uuid') THEN (l.metadata->>'call_id')::uuid END`
	reportTenants = `a.scopes && ARRAY(SELECT ts.scope::text FROM context_tenant_scopes ts WHERE ts.tenant_id = ANY($1::text[]::uuid[]))`
	reportScopes  = `a.scopes && $2::text[]`
	reportCallers = `a.call_id IN (SELECT ` + reportCallID + ` FROM context_llm_log l WHERE l.api_key_id = ANY($3::text[]::uuid[]) OR l.consumer_id = ANY($4::text[]::uuid[]))`
	reportBlocks  = `a.block_ids && $5::uuid[]`

	// Every statement below names all seven parameters.
	reportParams = `WITH p AS (SELECT $1::text[], $2::text[], $3::text[], $4::text[], $5::uuid[], $6::timestamptz, $7::timestamptz) `

	reportTableTenantsSQL = reportParams + `SELECT t, (SELECT count(*) FROM context_call_archive a
   WHERE a.scopes && ARRAY(SELECT ts.scope::text FROM context_tenant_scopes ts WHERE ts.tenant_id = t::uuid)` + reportRange + `) FROM unnest($1::text[]) t`
	reportTableScopesSQL = reportParams + `SELECT s, (SELECT count(*) FROM context_call_archive a WHERE a.scopes @> ARRAY[s]` + reportRange + `) FROM unnest($2::text[]) s`
	reportTableBlocksSQL = reportParams + `SELECT b::text, (SELECT count(*) FROM context_call_archive a WHERE a.block_ids @> ARRAY[b]` + reportRange + `) FROM unnest($5::uuid[]) b`
	reportTableKeysSQL   = reportParams + `SELECT l.api_key_id::text, count(DISTINCT a.id) FROM context_llm_log l JOIN context_call_archive a ON a.call_id = ` + reportCallID + reportRange + `
  WHERE l.api_key_id = ANY($3::text[]::uuid[]) GROUP BY 1`
	reportTableConsumersSQL = reportParams + `SELECT l.consumer_id::text, count(DISTINCT a.id) FROM context_llm_log l JOIN context_call_archive a ON a.call_id = ` + reportCallID + reportRange + `
  WHERE l.consumer_id = ANY($4::text[]::uuid[]) GROUP BY 1`
	// A log row is written after its call began.
	reportTableNoLogSQL = reportParams + `SELECT count(*) FROM context_call_archive a WHERE NOT EXISTS (SELECT 1 FROM context_llm_log l
   WHERE ` + reportCallID + ` = a.call_id AND l.created_at >= (SELECT min(o.created_at) FROM context_call_archive o))` + reportRange
)

// ReportCallArchive answers q. It holds the erase lock, shared, while it reads:
// no day leaves the table between its look at the catalog and its look at the
// table, so none is counted twice or not at all.
func ReportCallArchive(ctx context.Context, pool *pgxpool.Pool, q ArchiveQuestion) (*ArchiveReport, error) {
	r := &ArchiveReport{Files: []ArchiveFile{}, NotExcluded: []ArchiveFile{}}
	args := []any{q.TenantIDs, q.Scopes, q.APIKeyIDs, q.ConsumerIDs, q.BlockIDs, q.Since, q.Until}
	err := pgxdb.Read(ctx, pool, pgxdb.At("store: call archive report"), func(tx pgx.Tx) error {
		if err := holdEraseLock(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&r.AsOf); err != nil {
			return err
		}
		if err := r.readTable(ctx, tx, q, args); err != nil {
			return fmt.Errorf("the table: %w", err)
		}
		if err := r.readFiles(ctx, tx, q, args); err != nil {
			return fmt.Errorf("the catalog: %w", err)
		}
		rows, err := tx.Query(ctx, reportUnpublishedSQL, q.Since, q.Until)
		if err != nil {
			return err
		}
		if r.Unpublished, err = pgx.CollectRows(rows, pgx.RowToStructByPos[UnpublishedFile]); err != nil {
			return fmt.Errorf("the packing runs: %w", err)
		}
		if r.Owed, err = OwedArchiveDays(ctx, tx, q.Since, q.Until); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, reportUnfinishedSQL)
		if err != nil {
			return err
		}
		if r.Unfinished, err = pgx.CollectRows(rows, pgx.RowToStructByPos[UnfinishedErasure]); err != nil {
			return fmt.Errorf("the unfinished deletions: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: call archive report: %w", err)
	}
	return r, nil
}

// readTable counts the asked rows of the table.
func (r *ArchiveReport) readTable(ctx context.Context, tx pgx.Tx, q ArchiveQuestion, args []any) error {
	counts := func(asked []string, sql string) (map[string]int64, error) {
		if len(asked) == 0 {
			return nil, nil
		}
		out := make(map[string]int64, len(asked))
		for _, v := range asked {
			out[v] = 0
		}
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		var v string
		var n int64
		_, err = pgx.ForEachRow(rows, []any{&v, &n}, func() error { out[v] = n; return nil })
		return out, err
	}
	m := &r.InTable.Matches
	var err error
	for _, c := range []struct {
		into  *map[string]int64
		asked []string
		sql   string
	}{
		{&m.TenantID, q.TenantIDs, reportTableTenantsSQL},
		{&m.Scope, q.Scopes, reportTableScopesSQL},
		{&m.APIKeyID, q.APIKeyIDs, reportTableKeysSQL},
		{&m.ConsumerID, q.ConsumerIDs, reportTableConsumersSQL},
		{&m.BlockID, q.BlockIDs, reportTableBlocksSQL},
	} {
		if *c.into, err = counts(c.asked, c.sql); err != nil {
			return err
		}
	}
	callers := len(q.APIKeyIDs)+len(q.ConsumerIDs) > 0
	var conds []string // one is enough
	for cond, asked := range map[string]bool{reportTenants: len(q.TenantIDs) > 0, reportScopes: len(q.Scopes) > 0,
		reportCallers: callers, reportBlocks: len(q.BlockIDs) > 0} {
		if asked {
			conds = append(conds, cond)
		}
	}
	if len(conds) == 0 {
		conds = []string{"true"}
	}
	if err := tx.QueryRow(ctx, reportParams+`SELECT count(*) FROM context_call_archive a WHERE (`+strings.Join(conds, " OR ")+`)`+reportRange, args...).
		Scan(&r.InTable.Rows); err != nil {
		return err
	}
	if callers {
		return tx.QueryRow(ctx, reportTableNoLogSQL, args...).Scan(&r.InTable.RowsWithoutLog)
	}
	return nil
}

// reportedFile is a row of reportFilesSQL.
type reportedFile struct {
	f                                         ArchiveFile
	noTenant, noScope, noCaller, noBlockInRow int64
	waits                                     bool // for an order of who was asked for
}

// readFiles sorts the files into those that hold what was asked for and those
// that cannot be ruled out, and reads what hangs on them.
func (r *ArchiveReport) readFiles(ctx context.Context, tx pgx.Tx, q ArchiveQuestion, args []any) error {
	rows, err := tx.Query(ctx, reportFilesSQL, args...)
	if err != nil {
		return err
	}
	files, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (x reportedFile, err error) {
		f := &x.f
		err = row.Scan(&f.ID, &f.State, &f.Generation, &f.RangeStart, &f.RangeEnd, &f.Part, &f.Rows, &f.FirstRow, &f.LastRow, &f.Bytes, &f.SHA256,
			&f.Matches.TenantID, &f.Matches.Scope, &f.Matches.APIKeyID, &f.Matches.ConsumerID, &f.Matches.BlockID,
			&x.noTenant, &x.noScope, &x.noCaller, &x.noBlockInRow, &f.OnlyInFile, &x.waits)
		return x, err
	})
	if err != nil {
		return err
	}
	r.FilesChecked = int64(len(files))
	var ids []string
	for i := range files {
		x := &files[i]
		if x.sort(q); x.f.asked(q) || x.waits || len(x.f.Unknown) > 0 {
			ids = append(ids, x.f.ID)
		}
	}
	copies, erasures, err := reportHangsOn(ctx, tx, ids)
	if err != nil {
		return err
	}
	for i := range files {
		f := files[i].f
		f.Copies, f.Erasures = append([]ArchiveCopy{}, copies[f.ID]...), append([]ArchiveErasures{}, erasures[f.ID]...)
		for _, c := range f.Copies {
			if c.Generation == f.Generation {
				f.Name = c.File
				f.Reachable = f.Reachable || c.State == "present"
			}
		}
		switch {
		case f.asked(q) || files[i].waits:
			r.Files = append(r.Files, f)
			if f.OnlyInFile && f.asked(q) {
				r.Access++
			}
			if len(f.Erasures) > 0 {
				r.Erasure++
			}
		case len(f.Unknown) > 0:
			r.NotExcluded = append(r.NotExcluded, f)
		}
	}
	return nil
}

// asked: the file holds a row that q asks for. A question about nothing but a
// range asks for every row in it.
func (f *ArchiveFile) asked(q ArchiveQuestion) bool {
	m := f.Matches
	return len(m.TenantID)+len(m.Scope)+len(m.APIKeyID)+len(m.ConsumerID)+len(m.BlockID) > 0 ||
		len(q.TenantIDs)+len(q.Scopes)+len(q.APIKeyIDs)+len(q.ConsumerIDs)+len(q.BlockIDs) == 0
}

// sort fills f.Unknown: per question asked, the rows that do not say it.
func (x *reportedFile) sort(q ArchiveQuestion) {
	for _, u := range []struct {
		name  string
		asked int
		rows  int64
	}{
		{"tenant_id", len(q.TenantIDs), x.noTenant},
		{"scope", len(q.Scopes), x.noScope},
		{"api_key_id", len(q.APIKeyIDs), x.noCaller},
		{"consumer_id", len(q.ConsumerIDs), x.noCaller},
		{"block_id", len(q.BlockIDs), x.noBlockInRow},
	} {
		if u.asked > 0 && u.rows > 0 {
			if x.f.Unknown == nil {
				x.f.Unknown = map[string]int64{}
			}
			x.f.Unknown[u.name] = u.rows
		}
	}
}

// reportHangsOn reads the copies and the open orders of the files ids.
func reportHangsOn(ctx context.Context, tx pgx.Tx, ids []string) (map[string][]ArchiveCopy, map[string][]ArchiveErasures, error) {
	copies, erasures := map[string][]ArchiveCopy{}, map[string][]ArchiveErasures{}
	rows, err := tx.Query(ctx, reportCopiesSQL, ids)
	if err != nil {
		return nil, nil, err
	}
	var id string
	var c ArchiveCopy
	if _, err = pgx.ForEachRow(rows, []any{&id, &c.Generation, &c.StoreID, &c.Place, &c.PlaceNote, &c.File, &c.Bytes, &c.SHA256, &c.State, &c.Note, &c.CheckedAt, &c.RemovedAt}, func() error {
		copies[id] = append(copies[id], c)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if rows, err = tx.Query(ctx, reportErasuresSQL, ids); err != nil {
		return nil, nil, err
	}
	var e ArchiveErasures
	_, err = pgx.ForEachRow(rows, []any{&id, &e.DeletionID, &e.Reason, &e.TenantID, &e.RequestID, &e.Orders, &e.FirstAt, &e.LastAt}, func() error {
		erasures[id] = append(erasures[id], e)
		return nil
	})
	return copies, erasures, err
}
