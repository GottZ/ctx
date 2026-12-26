package arcfile

import (
	"errors"
	"fmt"
	"io"
)

// ReadFrames reads the rows of some frames of a file again, given by their
// numbers in x.Frames, and hands them to visit in that order. x is what Read
// returned for the file. It checks what a frame says by itself (its checksum,
// the SHA-256 of every body) and that the frame is as long as x has it; that
// the file is whole, Read has checked. The row is valid until visit returns. An
// error of visit ends the read and comes back as it is.
func ReadFrames(src io.ReaderAt, x *Index, frames []int, o ReaderOptions, visit func(*Row) error) error {
	r, free, err := newReader(o, visit)
	if err != nil {
		return err
	}
	defer free()
	r.version, r.rows.version, r.rows.limit = x.File.Version, x.File.Version, r.limit
	for _, n := range frames {
		f := x.Frames[n]
		r.src, r.idx = newFrameSource(io.NewSectionReader(src, f.Offset, f.Bytes), r.window), newIndexer(r.limit)
		sealed, err := r.src.next()
		if err == nil && sealed {
			err = errors.New("the seal in place of rows")
		}
		if err == nil {
			err = r.frame()
		}
		if err == nil && (r.src.off != f.Bytes || r.idx.x.Rows != f.Rows) {
			err = fmt.Errorf("%d rows in %d bytes, not %d in %d", r.idx.x.Rows, r.src.off, f.Rows, f.Bytes)
		}
		if err != nil {
			return readError(err, n+2, f.Offset+r.src.off, r.lineNo) // behind the header's frame
		}
	}
	return nil
}
