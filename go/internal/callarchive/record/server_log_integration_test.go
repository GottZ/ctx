//go:build integration

package record_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/record"
)

// TestInsertKeepsItsParametersOutOfTheServerLog (#698 point 19): on a server
// that logs statements with their parameters the writer's insert runs with
// that logging off for its transaction, so no body reaches the log; the
// connection's other statements keep the server's setting. A role that may
// not change it writes its rows all the same.
func TestInsertKeepsItsParametersOutOfTheServerLog(t *testing.T) {
	f, _, _ := border(t, record.Options{})
	ctx := context.Background()
	for _, sql := range []string{
		`CREATE TABLE seen (who text, on_statement text, on_error text)`,
		`CREATE FUNCTION note_log() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		   INSERT INTO seen VALUES (current_user, current_setting('log_parameter_max_length'), current_setting('log_parameter_max_length_on_error'));
		   RETURN NEW; END $$`,
		`CREATE TRIGGER note_log BEFORE INSERT ON context_call_archive FOR EACH ROW EXECUTE FUNCTION note_log()`,
		`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET log_parameter_max_length_on_error = -1', current_database()); END $$`,
		`CREATE ROLE arch_plain LOGIN PASSWORD 'plain' NOSUPERUSER`,
		`GRANT ALL ON ALL TABLES IN SCHEMA public TO arch_plain`,
		`GRANT ALL ON SCHEMA _timescaledb_internal TO arch_plain`,
		`GRANT ALL ON ALL TABLES IN SCHEMA _timescaledb_internal TO arch_plain`,
	} {
		if _, err := f.pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(ctx, `DROP OWNED BY arch_plain; DROP ROLE arch_plain`) })
	write := func(user, password string) *pgxpool.Pool {
		t.Helper()
		cfg, err := pgxpool.ParseConfig(f.pool.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		if user != "" {
			cfg.ConnConfig.User, cfg.ConnConfig.Password = user, password
		}
		cfg.MaxConns = 1
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		f.rec = record.New(record.Options{Pool: pool, Policy: func() record.Policy { return *f.pol.Load() }})
		record.Install(f.rec)
		f.call(t, "guard-verdict", "bd-a1")
		f.settle(t)
		if s := f.rec.Stats(); s.Recorded != 1 {
			t.Fatalf("as %q: stats %+v, want the row written", user, s)
		}
		return pool
	}
	own := write("", "")
	var stmt, onError string
	if err := f.pool.QueryRow(ctx, `SELECT on_statement, on_error FROM seen WHERE who <> 'arch_plain'`).Scan(&stmt, &onError); err != nil {
		t.Fatal(err)
	}
	if stmt != "0" || onError != "0" {
		t.Errorf("the insert ran with log_parameter_max_length %q and …_on_error %q, want 0 and 0", stmt, onError)
	}
	if err := own.QueryRow(ctx, `SELECT current_setting('log_parameter_max_length'), current_setting('log_parameter_max_length_on_error')`).Scan(&stmt, &onError); err != nil {
		t.Fatal(err)
	}
	if stmt != "-1" || onError != "-1" {
		t.Errorf("after the insert the connection says %q and %q, want the server's -1", stmt, onError)
	}
	write("arch_plain", "plain")
	if err := f.pool.QueryRow(ctx, `SELECT on_statement FROM seen WHERE who = 'arch_plain'`).Scan(&stmt); err != nil || stmt != "-1" {
		t.Errorf("a role that may not set it: %q (err %v), want the server's -1 and its row", stmt, err)
	}
}
