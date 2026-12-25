package export

import (
	"context"
	"fmt"
	"slices"
	"strings"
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
	// owner is the tenant of each scope the rows name, "" for none, as it was
	// when the export began.
	owner map[string]string
	rows  int
}

type rowKey struct {
	at time.Time
	id uuid.UUID
}

// plan lists the rows of the window, at most opts.Limit of them, the oldest.
func (w *walker) plan(ctx context.Context) (*plan, error) {
	q := `SELECT t.created_at, t.id, array_replace(t.scopes, NULL, '') FROM context_call_archive t WHERE ` + w.where + ` ORDER BY t.created_at, t.id`
	args := w.args
	if w.opts.Limit > 0 {
		args = append(slices.Clone(args), w.opts.Limit)
		q += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	p := &plan{owner: map[string]string{}}
	// Rows by the list of their scopes first: the lists repeat, and who owns
	// a scope is asked once for all.
	var lists [][]string
	var bySet [][]rowKey
	setOf := map[string]int{}
	if err := pgxdb.Read(ctx, w.pool, pgxdb.Stages{Begin: "call archive export: plan: begin"}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k rowKey
			var scopes []string
			if err := rows.Scan(&k.at, &k.id, &scopes); err != nil {
				return err
			}
			set := fmt.Sprintf("%q", scopes)
			i, known := setOf[set]
			if !known {
				i = len(lists)
				setOf[set] = i
				lists, bySet = append(lists, scopes), append(bySet, nil)
				for _, s := range scopes {
					p.owner[s] = ""
				}
			}
			bySet[i] = append(bySet[i], k)
			p.rows++
		}
		return rows.Err()
	}); err != nil {
		return nil, fmt.Errorf("call archive export: plan: %w", err)
	}
	if err := w.owners(ctx, p.owner); err != nil {
		return nil, err
	}

	groupOf := map[string]int{}
	for i, keys := range bySet {
		g := arcfile.TenantGroup(p.owners(lists[i]))
		j, known := groupOf[g]
		if !known {
			j = len(p.groups)
			groupOf[g] = j
			p.groups = append(p.groups, nil)
		}
		p.groups[j] = append(p.groups[j], keys...)
	}
	for _, g := range p.groups {
		slices.SortFunc(g, func(a, b rowKey) int {
			if c := a.at.Compare(b.at); c != 0 {
				return c
			}
			return strings.Compare(string(a.id[:]), string(b.id[:]))
		})
	}
	slices.SortFunc(p.groups, func(a, b []rowKey) int { return a[0].at.Compare(b[0].at) })
	return p, nil
}

// owners fills in the tenant of every scope in owner.
func (w *walker) owners(ctx context.Context, owner map[string]string) error {
	scopes := make([]string, 0, len(owner))
	for s := range owner {
		scopes = append(scopes, s)
	}
	if err := pgxdb.Read(ctx, w.pool, pgxdb.Stages{Begin: "call archive export: owners: begin"}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT ts.scope, ts.tenant_id::text FROM context_tenant_scopes ts WHERE ts.scope = ANY($1::text[])`, scopes)
		if err != nil {
			return err
		}
		var scope, tenant string
		_, err = pgx.ForEachRow(rows, []any{&scope, &tenant}, func() error {
			owner[scope] = tenant
			return nil
		})
		return err
	}); err != nil {
		return fmt.Errorf("call archive export: who owns the scopes: %w", err)
	}
	return nil
}

// owners is the owner of each of scopes, in their order.
func (p *plan) owners(scopes []string) []string {
	out := make([]string, len(scopes))
	for i, s := range scopes {
		out[i] = p.owner[s]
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
