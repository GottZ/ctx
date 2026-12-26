package arcfile

import (
	"errors"
	"fmt"
	"io"
)

// ErrFrames reports a row that is to go out of a frame that was to be copied: src
// has other frames than whoever said so knew.
var ErrFrames = errors.New("a row that is to go is in a frame that was to be copied")

// Rewrite writes the file src to dst without the rows that keep refuses, and
// under the header h. Every row that stays keeps its line, byte for byte, and
// its place. A frame that whole, asked with its number from 0, says yes to is
// copied as it stands: not one of its rows may be refused. (One with a larger
// window than o allows is not: the header would promise too little.) Of any other
// the lines that stay make a new frame, or none when none is left.
//
// src is read and checked as Read does, and has to be of the version that this
// package writes: the lines of an older one are not lines of this file. from is
// the index of src, to that of what was written; the file is good only when src
// was read to its end, so with an error dst is worth nothing. counts is the
// writer's (Writer.Close), asked when the rows are written.
func Rewrite(dst io.Writer, src io.Reader, h Header, o WriterOptions, whole func(frame int) bool, keep func(*Row) (bool, error), counts func() any) (from, to *Index, err error) {
	w, err := NewWriter(dst, h, o)
	if err != nil {
		return nil, nil, err
	}
	r, free, err := newReader(ReaderOptions{Memory: w.opts.Memory}, nil)
	if err != nil {
		return nil, nil, err
	}
	defer free()
	copied := false // the open frame is
	r.begin = func() error {
		r.src.tee, copied = nil, false
		// Frame 1 is the header. The trailer comes when the caller has no more
		// frames to say yes to.
		if n := r.frameNo - 2; n >= 0 && r.src.window <= uint64(w.opts.WindowBytes) && whole(n) { //nolint:gosec // G115: a size
			w.frame = Frame{Offset: w.out.n}
			r.src.tee, copied = w.out, true
		}
		return nil
	}
	r.visit = func(row *Row) error {
		if r.version != Version {
			return fmt.Errorf("%w: version %d, only one of version %d is rewritten", ErrFormat, r.version, Version)
		}
		stays, err := keep(row)
		switch {
		case err != nil:
			return err
		case !stays && copied:
			return fmt.Errorf("arcfile: row %s: %w", row.id, ErrFrames)
		case !stays:
			return nil
		}
		if !copied && !w.open {
			w.beginFrame()
		}
		if err := w.idx.row(row, len(row.line), &w.frame); err != nil {
			return fmt.Errorf("arcfile: row %s: %w", row.id, err)
		}
		if !copied {
			if _, err := w.enc.Write(row.line); err != nil {
				return fmt.Errorf("arcfile: write row %s: %w", row.id, err)
			}
		}
		return nil
	}
	r.end = func() error {
		switch {
		case copied:
			w.frame.Bytes = w.out.n - w.frame.Offset
			return w.idx.frame(w.frame)
		case w.open:
			if err := w.endFrame(); err != nil {
				return visitError{err}
			}
		}
		return nil
	}
	from, err = r.whole(src)
	switch {
	case err != nil:
		return nil, nil, err
	case from.File.Version != Version: // of a file without a row
		return nil, nil, fmt.Errorf("%w: version %d, only one of version %d is rewritten", ErrFormat, from.File.Version, Version)
	case w.idx.x.Rows == 0:
		return nil, nil, errors.New("arcfile: no row is left: there is no file to write")
	}
	to, err = w.Close(counts())
	return from, to, err
}
