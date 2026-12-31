// Package packexport is what the server and a receiver of a pack export agree
// on: the lines the route POST /api/pack/export answers with, and the one way
// such an answer becomes a pack directory (Receive). The command line is one
// caller of Receive; whatever else finishes a pack calls it too, so there is
// one place that writes, verifies and renames.
package packexport

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/GottZ/ctx/internal/packfmt"
)

// ContentType is the media type of the answer: one JSON object per line.
const ContentType = "application/x-ndjson"

// The kinds of line. An answer is one head, then blocks and refusals in the
// order of the pack, then links, then one end. An answer without its end line
// was cut and is no pack; an error line ends it instead.
const (
	KindHead    = "head"
	KindBlock   = "block"
	KindRefused = "refused"
	KindLink    = "link"
	KindEnd     = "end"
	KindError   = "error"
)

// The codes of what an export leaves out. A block counted under one of the
// first five was not selected; one under the rest was selected and refused,
// and is named in a line of its own.
const (
	// CodeAboveCeiling: the block's level, or the floor of its scope, is
	// above the ceiling of the export.
	CodeAboveCeiling = "above_ceiling"
	// CodeUntrustedOrigin: the block's type is marked untrusted, or the block
	// was re-typed out of such a type.
	CodeUntrustedOrigin = "untrusted_origin"
	// CodeDerived: an insight or a catalog, or a block with a provenance; the
	// target derives its own.
	CodeDerived = "derived_block"
	// CodeIssueDomain: an issue or a comment; they belong to a forge sync.
	CodeIssueDomain = "issue_domain"
	// CodeDetectorHit: the credentials detector finds a secret in the text,
	// the title, the category or a tag of a block below the level credentials.
	CodeDetectorHit = "detector_hit"
	// CodeUnrepresentable: the format has no spelling for a value of the
	// block or link (a time outside the years 0001 to 9999, a confidence
	// outside 0 to 1, a class or origin that is no name).
	CodeUnrepresentable = "unrepresentable"
	// CodeLinkOutside: a link with one block in the pack and the other
	// outside it, which the export with outward links would have written.
	CodeLinkOutside = "link_outside"
	// CodeParentOutside: a block of the pack whose parent is outside it and
	// which the export with outward links would have named.
	CodeParentOutside = "parent_outside"
	// CodeLinkOfRefused: a link that stays behind because a block at one of
	// its ends was refused.
	CodeLinkOfRefused = "link_of_refused"
)

// Head is the first line: what the server fixes for the pack.
type Head struct {
	PackID      string `json:"pack_id"`
	Source      string `json:"source"`
	Ceiling     string `json:"ceiling"`
	CtxVersion  string `json:"ctx_version"`
	GeneratedAt string `json:"generated_at"`
	Scope       string `json:"scope"`
}

// Block is one block of the pack. Bytes is the length of the content; under a
// dry run the content itself is not sent.
type Block struct {
	ID          string          `json:"id"`
	Category    string          `json:"category"`
	Title       string          `json:"title"`
	Tags        []string        `json:"tags,omitempty"`
	Type        string          `json:"type,omitempty"`
	Sensitivity string          `json:"sensitivity,omitempty"`
	CreatedAt   string          `json:"created_at,omitempty"`
	UpdatedAt   string          `json:"updated_at,omitempty"`
	Parent      string          `json:"parent,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	Content     string          `json:"content"`
	Bytes       int             `json:"bytes"`
}

// Refusal names one block or link the export selected and did not write.
type Refusal struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// End is the last line. Blocks and Links are what the answer carried; a
// receiver that counted otherwise lost a line. LeftOut counts by code what the
// selection held and the pack does not.
type End struct {
	Blocks  int            `json:"blocks"`
	Links   int            `json:"links"`
	LeftOut map[string]int `json:"left_out,omitempty"`
}

// Line is one line of the answer; the field its Kind names is set.
type Line struct {
	Kind    string        `json:"kind"`
	Head    *Head         `json:"head,omitempty"`
	Block   *Block        `json:"block,omitempty"`
	Refused *Refusal      `json:"refused,omitempty"`
	Link    *packfmt.Link `json:"link,omitempty"`
	End     *End          `json:"end,omitempty"`
	Error   string        `json:"error,omitempty"`
}

// Encode writes one line.
func Encode(w io.Writer, line Line) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(line)
}

// Pack is what the caller of Receive decides about a pack: where it goes and
// the fields of pack.json the server does not fix.
type Pack struct {
	// Out is the directory to write. It must not exist. Empty under DryRun.
	Out         string
	Name        string
	Version     int
	Title       string
	Description string
	License     string
	// DryRun reads the answer to its end and writes nothing.
	DryRun bool
	// OnBlock and OnRefused, when set, see each block and refusal as it is
	// read, for a listing.
	OnBlock   func(Block)
	OnRefused func(Refusal)
	// Alive, when set, is asked while the written pack is verified, before
	// every file of it, and once more before the pack takes its place: its
	// error ends Receive and nothing is left behind. A command passes the
	// error of its context.
	Alive func() error
}

// Result is what Receive read and wrote.
type Result struct {
	Head    Head
	End     End
	Refused int
	// Bytes is the sum of the content lengths.
	Bytes int64
	// Report is the verifier's report of the written pack; zero under a dry
	// run and when the answer held no block.
	Report packfmt.Report
	// Written says that the directory exists.
	Written bool
}

// ErrNoBlocks is Receive's error for an answer that ended without a block: a
// pack has at least one, so nothing was written. Result still holds the head
// and the counts.
var ErrNoBlocks = errors.New("the export selected no block")

// Receive reads the answer of an export from r and writes the pack p names:
// every block and link into a directory beside the target, pack.json last,
// then the verifier over the whole tree, then the rename. The target exists
// only when Receive returns without an error. An answer that ends in an error
// line, that ends without its end line or whose end line counts otherwise
// than the receiver did is an error, and what was written is removed.
func Receive(r io.Reader, p Pack) (res Result, err error) {
	var w *packfmt.Writer
	if !p.DryRun {
		if w, err = packfmt.NewWriter(p.Out); err != nil {
			return res, err
		}
		w.Until(p.Alive)
		defer func() {
			if closeErr := w.Close(); err == nil {
				err = closeErr
			}
		}()
	}
	blocks, links, ended, err := read(r, p, w, &res)
	if err != nil {
		return res, err
	}
	if !ended {
		return res, errors.New("the answer ended before its end line: the export is incomplete")
	}
	if blocks != res.End.Blocks || links != res.End.Links {
		return res, fmt.Errorf("the answer carried %d blocks and %d links, its end line counts %d and %d", blocks, links, res.End.Blocks, res.End.Links)
	}
	if blocks == 0 {
		return res, ErrNoBlocks
	}
	if p.DryRun {
		return res, nil
	}
	res.Report, err = w.Finish(packfmt.Manifest{
		PackID: res.Head.PackID, Source: res.Head.Source, Name: p.Name, Version: p.Version,
		Title: p.Title, Description: p.Description, License: p.License, Ceiling: res.Head.Ceiling,
		GeneratedBy: "ctx", CtxVersion: res.Head.CtxVersion, GeneratedAt: res.Head.GeneratedAt,
	})
	res.Written = err == nil
	return res, err
}

// reading is the state of one answer as its lines arrive.
type reading struct {
	p             Pack
	w             *packfmt.Writer
	res           *Result
	blocks, links int
	headed, ended bool
}

// read takes the lines of the answer up to its end line.
func read(r io.Reader, p Pack, w *packfmt.Writer, res *Result) (blocks, links int, ended bool, err error) {
	br := bufio.NewReaderSize(r, 1<<16)
	st := &reading{p: p, w: w, res: res}
	for n := 1; ; n++ {
		raw, readErr := br.ReadBytes('\n')
		if len(raw) == 0 && errors.Is(readErr, io.EOF) {
			return st.blocks, st.links, st.ended, nil
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return st.blocks, st.links, st.ended, fmt.Errorf("read the answer: %w", readErr)
		}
		var line Line
		if err := json.Unmarshal(raw, &line); err != nil {
			return st.blocks, st.links, st.ended, fmt.Errorf("line %d of the answer is not a line of an export: %w", n, err)
		}
		if err := st.take(line, n); err != nil {
			return st.blocks, st.links, st.ended, err
		}
	}
}

// take reads line n of the answer.
func (st *reading) take(line Line, n int) error {
	switch {
	case st.ended:
		return fmt.Errorf("line %d of the answer stands after its end line", n)
	case line.Kind == KindError:
		return fmt.Errorf("the server ended the export: %s", line.Error)
	case line.Kind == KindHead && !st.headed && line.Head != nil:
		st.res.Head, st.headed = *line.Head, true
		// A pack that may hold more than public text is its user's alone.
		if st.w != nil && line.Head.Ceiling != "public" {
			st.w.Private()
		}
	case !st.headed && line.Kind == "" && line.Error != "":
		// The envelope of a refusal where the lines belong.
		return errors.New(line.Error)
	case !st.headed:
		return fmt.Errorf("line %d of the answer stands before its head line", n)
	case line.Kind == KindBlock && line.Block != nil:
		return st.block(*line.Block)
	case line.Kind == KindRefused && line.Refused != nil:
		st.res.Refused++
		if st.p.OnRefused != nil {
			st.p.OnRefused(*line.Refused)
		}
	case line.Kind == KindLink && line.Link != nil:
		st.links++
		if st.w != nil {
			return st.w.AddLink(*line.Link)
		}
	case line.Kind == KindEnd && line.End != nil:
		st.res.End, st.ended = *line.End, true
	default:
		return fmt.Errorf("line %d of the answer has the kind %.40q, which this version does not read", n, line.Kind)
	}
	return nil
}

func (st *reading) block(b Block) error {
	st.blocks++
	st.res.Bytes += int64(b.Bytes)
	if st.p.OnBlock != nil {
		st.p.OnBlock(b)
	}
	if st.w == nil {
		return nil
	}
	return st.w.AddBlock(frontmatter(b), []byte(b.Content))
}

func frontmatter(b Block) packfmt.Frontmatter {
	return packfmt.Frontmatter{
		ID: b.ID, Category: b.Category, Title: b.Title, Tags: b.Tags, Type: b.Type, Sensitivity: b.Sensitivity,
		CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt, Parent: b.Parent, Metadata: b.Metadata,
	}
}
