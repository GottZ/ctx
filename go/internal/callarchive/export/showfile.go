package export

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/rows"
)

// ErrNoOwners reports a tenant filter on a row whose file does not say who
// owned its scopes.
var ErrNoOwners = errors.New("the file does not name the owners of the scopes: filter by scope")

// columnsFactor is what the columns of a row, without its bodies, may take
// as Go values per byte of their JSON: a request without headers in
// request_headers is three bytes of text ("{},") and 72 of a sentShow, and a
// growing slice holds up to 2.25 times its elements (TestShowFileMemory).
const columnsFactor = 64

// errLimit ends a read at Options.Limit.
var errLimit = errors.New("limit reached")

// ShowFile is Show over a .ctxarc file, of either version, in place of the
// database: the same lines and filters, and the same rows held back without
// IncludeCredentials. The rows come in the order of the file. The tenant
// filter takes the owners the file names; a file of version 1 names none.
//
// The credentials rule goes by what the columns say, as it does in the
// database; a file somebody else made can call its rows what it likes.
//
// The read ends at the limit, so the counts are those of the rows up to it,
// and only a read without a limit has checked the file to its end
// (arcfile.Read).
func ShowFile(src io.Reader, w io.Writer, opts Options, view ShowOptions, ro arcfile.ReaderOptions) (sum Summary, err error) {
	if view.ContentMax <= 0 {
		view.ContentMax = 4096
	}
	if opts.TenantID != "" {
		id, err := uuid.Parse(opts.TenantID)
		if err != nil {
			return sum, fmt.Errorf("%w: %w", ErrTenantID, err)
		}
		opts.TenantID = id.String()
	}
	if opts.CallID != "" {
		id, err := uuid.Parse(opts.CallID)
		if err != nil {
			return sum, fmt.Errorf("%w: %w", ErrCallID, err)
		}
		opts.CallID = id.String()
	}
	if ro.Memory <= 0 {
		ro.Memory = arcfile.DefaultMemory
	}
	opts.trimEdges()
	sum.Filters = opts.filters("as in the file")
	c := &sum.Counts
	tenants, unowned := map[string]bool{}, map[string]bool{}
	bw := bufio.NewWriter(w)
	_, err = arcfile.Read(src, ro, func(r *arcfile.Row) error {
		if n := int64(len(r.Columns)); n > ro.Memory/columnsFactor {
			return fmt.Errorf("call archive show: row %s: %d bytes of columns, %d times that is %w of %d bytes", r.ID(), n, columnsFactor, arcfile.ErrMemory, ro.Memory)
		}
		var m fileMeta
		if err := rows.Exact(r.Columns, &m); err != nil {
			return fmt.Errorf("call archive show: row %s: columns: %w", r.ID(), err)
		}
		if !opts.window(r.CreatedAt(), &m) {
			return nil
		}
		if in, err := opts.tenant(r); err != nil || !in {
			return err
		}
		held, err := credentialHeaders(r.Columns)
		if err != nil {
			return fmt.Errorf("call archive show: row %s: header columns: %w", r.ID(), err)
		}
		if !opts.IncludeCredentials && c.hold(m.Sensitivity, held) {
			return nil
		}
		row := &Row{Row: *plain(r, m.Sensitivity), CredentialHeaders: held}
		if err := showRow(bw, show(row, view), view); err != nil {
			return err
		}
		c.add(row)
		if len(r.ScopeTenants) == 0 {
			c.RowsWithoutOwners++
		}
		for i, t := range r.ScopeTenants {
			if t == "" {
				unowned[m.Scopes[i]] = true
			} else {
				tenants[t] = true
			}
		}
		if opts.Limit > 0 && c.Rows >= int64(opts.Limit) {
			return errLimit
		}
		return nil
	})
	if errors.Is(err, errLimit) {
		c.LimitReached, err = true, nil
	}
	c.Tenants, c.ScopesWithoutTenant = int64(len(tenants)), int64(len(unowned))
	if ferr := bw.Flush(); ferr != nil && err == nil {
		err = fmt.Errorf("call archive show: write: %w", ferr)
	}
	return sum, err
}

// fileMeta are the columns the filters read.
type fileMeta struct {
	Pipeline    string   `json:"pipeline"`
	CallID      string   `json:"call_id"`
	Scopes      []string `json:"scopes"`
	Sensitivity *string  `json:"sensitivity"`
}

// window is windowClauses over a row of a file, without the tenant filter.
func (o *Options) window(at time.Time, m *fileMeta) bool {
	switch {
	case !o.Since.IsZero() && at.Before(o.Since),
		!o.Until.IsZero() && !at.Before(o.Until),
		len(o.Pipelines) > 0 && !slices.Contains(o.Pipelines, m.Pipeline),
		o.CallID != "" && o.CallID != m.CallID:
		return false
	}
	return len(o.Scopes) == 0 || !slices.ContainsFunc(m.Scopes, func(s string) bool { return !slices.Contains(o.Scopes, s) })
}

// tenant is the tenant filter by the owners a file names.
func (o *Options) tenant(r *arcfile.Row) (bool, error) {
	if o.TenantID == "" {
		return true, nil
	}
	if len(r.ScopeTenants) == 0 {
		return false, fmt.Errorf("row %s: %w", r.ID(), ErrNoOwners)
	}
	return !slices.ContainsFunc(r.ScopeTenants, func(t string) bool { return t != o.TenantID }), nil
}

// hold counts a row the credentials rule leaves out and reports whether it
// does.
func (c *Counts) hold(sensitivity *string, credentialHeaders bool) bool {
	if !admitted(sensitivity) {
		if sensitivity != nil && *sensitivity == "credentials" {
			c.SkippedCredentials++
		} else {
			c.SkippedUnclassified++
		}
	}
	if credentialHeaders {
		c.SkippedCredentialHeaders++
	}
	return credentialHeaders || !admitted(sensitivity)
}
