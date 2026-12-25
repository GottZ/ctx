package export

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// plan is the reading order of an export: the rows of one tenant group after
// the other (the rows whose scopes the same tenants own), each group oldest
// first, the group with the oldest row first. The file then has frames that
// each belong to one group (internal/callarchive/arcfile). It is a list of
// the rows' keys, 40 bytes a row, read in one statement: a walk per group
// would read the window once for every group.
type plan struct {
	groups [][]rowKey
	// owner is the tenant of each scope the rows name that has one. The
	// statement that lists the rows reads it, so it is what the tenant filter
	// saw.
	owner map[string]string
	rows  int
}

type rowKey struct {
	at time.Time
	id uuid.UUID
}

// plan lists the rows of the window, at most opts.Limit of them, the oldest.
func (w *walker) plan(ctx context.Context) (*plan, error) {
	q := `SELECT t.created_at, t.id, t.scopes, ARRAY(
	         SELECT ts.tenant_id::text FROM unnest(t.scopes) WITH ORDINALITY s(scope, n)
	         LEFT JOIN context_tenant_scopes ts ON ts.scope = s.scope ORDER BY s.n)
	      FROM context_call_archive t WHERE ` + w.where + ` ORDER BY t.created_at, t.id`
	args := w.args
	if w.opts.Limit > 0 {
		args = append(slices.Clone(args), w.opts.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	p := &plan{owner: map[string]string{}}
	groupOf := map[string]int{}
	if err := pgxdb.Read(ctx, w.pool, pgxdb.Stages{Begin: "call archive export: plan: begin"}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k rowKey
			var scopes, tenants []*string // a scope can be NULL, a tenant is where nobody owns it
			if err := rows.Scan(&k.at, &k.id, &scopes, &tenants); err != nil {
				return err
			}
			for i, t := range tenants {
				if t != nil {
					p.owner[*scopes[i]] = *t
				}
			}
			group := arcfile.TenantGroup(p.owners(scopes))
			i, known := groupOf[group]
			if !known {
				i = len(p.groups)
				groupOf[group] = i
				p.groups = append(p.groups, nil)
			}
			p.groups[i] = append(p.groups[i], k)
			p.rows++
		}
		return rows.Err()
	}); err != nil {
		return nil, fmt.Errorf("call archive export: plan: %w", err)
	}
	return p, nil
}

// owners is the owner of each of scopes, in their order, "" for none.
func (p *plan) owners(scopes []*string) []string {
	out := make([]string, len(scopes))
	for i, s := range scopes {
		if s != nil {
			out[i] = p.owner[*s]
		}
	}
	return out
}

// follow reads the rows of p page by page and hands each to emit, in p's
// order. Each page is its own short READ ONLY transaction; a row that is gone
// by then is not in it.
func (w *walker) follow(ctx context.Context, p *plan, emit func(*Row) error) error {
	for _, group := range p.groups {
		for keys := range slices.Chunk(group, w.opts.BatchSize) {
			ids := make([]uuid.UUID, len(keys))
			for i, k := range keys {
				ids[i] = k.id
			}
			// The time bounds are for the planner: they leave it the chunks of
			// these rows, whose primary key the ids then find.
			n := len(w.args)
			args := append(slices.Clone(w.args), keys[0].at, keys[len(keys)-1].at, ids)
			q := pageSelect + w.where + fmt.Sprintf(
				" AND t.created_at >= $%d AND t.created_at <= $%d AND t.id = ANY($%d::uuid[]) ORDER BY t.created_at, t.id", n+1, n+2, n+3)
			page, err := w.readPage(ctx, q, args)
			if err != nil {
				return err
			}
			for i := range page {
				if err := w.hand(&page[i], emit); err != nil {
					return err
				}
			}
		}
	}
	w.counts.LimitReached = w.opts.Limit > 0 && p.rows >= w.opts.Limit
	return nil
}
