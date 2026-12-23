package schemacontract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// encodingProbe is a text whose bytes differ between UTF-8 and every
// single-byte encoding that has the letter.
const encodingProbe = "ä"

// checkTextEncoding asks the server for the hash of a text that is not ASCII
// and compares it with the hash of the bytes this process sent (issue #619).
// They are equal while the server stores the bytes as they come: with
// server_encoding and client_encoding both UTF8, and also where the two are
// the same other encoding, or the server's is SQL_ASCII, because nothing is
// converted then. Where they differ the server converts, and context_blocks'
// generated content_hash is not the one the store computes for the content it
// sent (store.contentHashHex): the guard of every write of a block's dates
// then finds "another content", so a block with a letter outside ASCII never
// gets a row in context_temporal, without an error anywhere. The probe hashes
// the bytes as the server holds them, as the column's digest(content,
// 'sha256') does, with the server's own sha256: a database without pgcrypto
// keeps its finding for that instead of a check that could not run.
//
// A letter the server's encoding does not have is a finding as well (22P05,
// untranslatable character): a write of a block that holds it fails.
func checkTextEncoding(ctx context.Context, q Querier) ([]Drift, error) {
	var server, client string
	if err := q.QueryRow(ctx, `SELECT current_setting('server_encoding'), current_setting('client_encoding')`).Scan(&server, &client); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(encodingProbe))
	want := hex.EncodeToString(sum[:])
	var got string
	err := q.QueryRow(ctx, `SELECT encode(sha256($1::text::bytea), 'hex')`, encodingProbe).Scan(&got)
	var pgErr *pgconn.PgError
	untranslatable := errors.As(err, &pgErr) && pgErr.Code == "22P05"
	if err != nil && !untranslatable {
		return nil, err
	}
	if got == want {
		return nil, nil
	}
	return []Drift{{
		Class: ClassTextEncoding, Severity: SeverityParam, Object: "setting:client_encoding",
		Detail: fmt.Sprintf("server_encoding=%s client_encoding=%s: the server converts the text ctx sends (UTF-8), so content_hash is not the hash of the content sent and a block with a letter outside ASCII gets no dates; "+
			"remove the client_encoding of the role, the database or the DSN, or move to a database with encoding UTF8", server, client),
	}}, nil
}
