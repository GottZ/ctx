//go:build integration

package schemacontract

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestCheck_TextEncoding: a server that converts the text ctx sends is a
// finding of its own (issue #619), named in the report and in the log of the
// boot. The same encodings without a conversion are none, whatever they are:
// the store's hash of a content is the column's there.
func TestCheck_TextEncoding(t *testing.T) {
	admin, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	open := func(t *testing.T, database, clientEncoding string) *pgxpool.Pool {
		t.Helper()
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if database != "" {
			u.Path = "/" + database
		}
		cfg, err := pgxpool.ParseConfig(u.String())
		if err != nil {
			t.Fatal(err)
		}
		if clientEncoding != "" {
			cfg.ConnConfig.RuntimeParams["client_encoding"] = clientEncoding
		}
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	// Without an extension: the probe needs none.
	for _, enc := range []string{"LATIN1", "WIN1251"} {
		name := "ctx_enc_" + strings.ToLower(enc)
		if _, err := admin.Exec(ctx, `CREATE DATABASE `+name+` ENCODING '`+enc+`' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.Exec(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`) })
	}

	for _, tc := range []struct {
		name, database, client string
		want                   string // in the detail; "" for no finding
	}{
		{"UTF8 on both sides", "", "", ""},
		{"UTF8 named by the client", "", "UTF8", ""},
		{"a LATIN1 client of a UTF8 database", "", "LATIN1", "server_encoding=UTF8 client_encoding=LATIN1"},
		{"a UTF8 client of a LATIN1 database", "ctx_enc_latin1", "UTF8", "server_encoding=LATIN1 client_encoding=UTF8"},
		{"a database without the letter", "ctx_enc_win1251", "UTF8", "server_encoding=WIN1251 client_encoding=UTF8"},
		{"LATIN1 on both sides: nothing is converted", "ctx_enc_latin1", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drifts, err := checkTextEncoding(ctx, open(t, tc.database, tc.client))
			switch {
			case err != nil:
				t.Fatalf("check: %v", err)
			case tc.want == "" && len(drifts) != 0:
				t.Errorf("findings %+v, want none", drifts)
			case tc.want != "" && (len(drifts) != 1 || drifts[0].Class != ClassTextEncoding || drifts[0].Severity != SeverityParam || !strings.Contains(drifts[0].Detail, tc.want)):
				t.Errorf("findings %+v, want one %s/%s that names %q", drifts, ClassTextEncoding, SeverityParam, tc.want)
			}
		})
	}

	// The probe's hash is the column's.
	var column, probe string
	if err := admin.QueryRow(ctx, `SELECT encode(digest($1::text, 'sha256'), 'hex'), encode(sha256($1::text::bytea), 'hex')`, encodingProbe).Scan(&column, &probe); err != nil || column != probe {
		t.Errorf("content_hash's expression gives %s, the probe's %s (%v)", column, probe, err)
	}

	// What the finding is about, through the store: the dates of a block with
	// an umlaut are written on the plain connection and never on the
	// converting one.
	for _, tc := range []struct {
		name, client string
		dated        bool
	}{{"UTF8", "", true}, {"LATIN1", "LATIN1", false}} {
		t.Run("dates over a "+tc.name+" client", func(t *testing.T) {
			p := open(t, "", tc.client)
			b, err := store.UpsertBlock(ctx, p, "notes", "encoding "+tc.name, "Die Prüfung war am 2026-12-24.", nil, nil, "private", true, store.SensitivityWrite{}, "")
			if err != nil {
				t.Fatal(err)
			}
			applied, err := store.RefreshTemporal(ctx, p, b.ID, b.Content, b.CreatedAt)
			if err != nil || applied != tc.dated {
				t.Errorf("the write of the dates: applied %v, err %v — want applied %v and no error", applied, err, tc.dated)
			}
		})
	}

	// The whole check over a LATIN1 client cannot read the function bodies (a
	// dash in their comments has no LATIN1 form): it stays unchecked, and
	// carries the finding that says why.
	report, err := Check(ctx, open(t, "", "LATIN1"))
	if d := findDrift(report.Drifts, "setting:client_encoding"); d == nil || report.Status != StatusUnchecked || err == nil {
		t.Errorf("Check over a LATIN1 client: status %s, err %v, drifts %+v — want unchecked with the text_encoding finding", report.Status, err, report.Drifts)
	}
}
