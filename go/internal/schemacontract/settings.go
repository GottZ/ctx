package schemacontract

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// fixedSettings are the settings every read of a definition runs under.
// PostgreSQL writes the definition of an index, a constraint, a default or a
// trigger anew for each reader: a constant in it as the session prints a value,
// a name as the session quotes one. Under a TimeZone or DateStyle of the
// database's own idx_temporal_source_time read differently from the manifest
// and stood as drift for good. These are the settings out of all a session can
// change that change such a text (each tried by itself on PostgreSQL 18, on
// constants of every built-in kind), at the values the manifest is generated
// under.
//
// search_path changes it too and stays the session's own: it decides which
// tables and functions the statements of ctx find, so what the contract reads
// through it is what they meet.
const fixedSettings = `SET LOCAL TimeZone = 'UTC'; SET LOCAL DateStyle = 'ISO, MDY'; SET LOCAL IntervalStyle = 'postgres';
SET LOCAL extra_float_digits = 1; SET LOCAL bytea_output = 'hex';
SET LOCAL quote_all_identifiers = off; SET LOCAL standard_conforming_strings = on`

// underFixedSettings runs read under fixedSettings and gives the session its
// own back. On a pool that is a transaction of its own, READ COMMITTED whatever
// the session's default is: a statement that waited behind a lock, and every one
// after it, reads what stands by then. In a transaction of the caller's it is a
// savepoint, rolled back.
func underFixedSettings(ctx context.Context, q Querier, read func(Querier) error) error {
	under := func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fixedSettings); err != nil {
			return fmt.Errorf("the settings of the read: %w", err)
		}
		return read(tx)
	}
	if db, ok := q.(pgxdb.Beginner); ok {
		return pgxdb.WriteOpts(ctx, db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly}, pgxdb.At("the read of the catalog"), under)
	}
	tx, err := q.Begin(ctx) //nolint:forbidigo // a savepoint in the transaction of the caller, always rolled back: no bracket of pgxdb opens one.
	if err != nil {
		return fmt.Errorf("the read of the catalog: %w", err)
	}
	if err := under(tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Rollback(ctx); err != nil {
		return fmt.Errorf("the read of the catalog: %w", err)
	}
	return nil
}

// sessionSettings are the fixedSettings whose other value changes what the
// statements of ctx do, with what to say about it. The contract no longer
// stumbles over them, so it names them. session_replication_role is no setting of
// a definition: a trigger that is there and enabled fires by it, and what the
// contract says about triggers and foreign keys it says of a session of origin
// (local is the same to both).
var sessionSettings = []struct{ name, want, consequence string }{
	{"session_replication_role", "origin", "no trigger of ctx fires and no foreign key is enforced, so its writes leave out what those keep: the counters, the logs, the search columns"},
	{"quote_all_identifiers", "off", "ctx reads the definition of an index before it sends a statement that needs it and does not recognize a quoted one, " +
		"so those statements run without their indexes, and the daemon warns that something else has their names"},
	{"standard_conforming_strings", "on", "a backslash in a string of a statement of ctx is an escape, so a pattern matches what it should not and a statement with ESCAPE '\\' fails"},
}

// checkSessionSettings names the sessionSettings that ctx's sessions do not
// have as ctx needs them.
func checkSessionSettings(ctx context.Context, q Querier) ([]Drift, error) {
	var drifts []Drift
	for _, s := range sessionSettings {
		var got string
		if err := q.QueryRow(ctx, `SELECT current_setting($1)`, s.name).Scan(&got); err != nil {
			return nil, err
		}
		if got == s.want || s.name == "session_replication_role" && got == "local" {
			continue
		}
		drifts = append(drifts, Drift{
			Class: ClassSessionSetting, Severity: SeverityParam, Object: "setting:" + s.name,
			Detail: fmt.Sprintf("%s=%s, ctx needs %s: %s; remove the setting of the role, the database, the server or the DSN and restart ctxd, whose connections keep it", s.name, got, s.want, s.consequence),
		})
	}
	return drifts, nil
}
