package arcfile

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
)

// ReaderOptions bound a read.
type ReaderOptions struct {
	// Memory bounds the longest line, and apart from it what is kept about
	// the rows until the end (their ids, the names of the index); 0:
	// DefaultMemory. At the peak a read takes a few times as much, a line
	// and its parts, and up to twice the window of the file's frames.
	Memory int64
	// maxWindow is MaxWindow; a fuzz run takes less, for its speed.
	maxWindow uint64
}

// reader is one pass over a file.
type reader struct {
	src   *frameSource
	dec   *zstd.Decoder
	lines *bufio.Reader
	limit int64
	// window is the largest window of a frame.
	window uint64
	buf    []byte
	rows   rowParser
	visit  func(*Row) error
	idx    *indexer
	// begin runs before the first byte of a frame that is not the seal is read,
	// end behind the last of a frame of rows; nil but in Rewrite.
	begin, end func() error

	version int // 0: the header is still to come
	lineMax int64
	lineNo  int64
	frameNo int
	ended   bool // the trailer has been read
	sealed  bool
}

// visitError keeps what visit returned apart from what is wrong with a file.
type visitError struct{ error }

func (e visitError) Unwrap() error { return e.error }

// Read reads a whole file, hands every row to visit (nil: to nobody) and
// returns the index of what it read. It checks everything the format says as
// it goes: the zstd checksum of every frame, the SHA-256 of every body, that
// no id comes twice, that the trailer's count and digest are those of the
// rows, the seal, and that nothing follows. A row visit gets is whole, but
// only a nil error at the end says that the file is. The row is valid until
// visit returns. An error of visit ends the read and comes back as it is.
func Read(src io.Reader, o ReaderOptions, visit func(*Row) error) (*Index, error) {
	r, free, err := newReader(o, visit)
	if err != nil {
		return nil, err
	}
	defer free()
	return r.whole(src)
}

// whole reads src from its first byte to its last.
func (r *reader) whole(src io.Reader) (*Index, error) {
	r.src, r.idx = newFrameSource(src, r.window), newIndexer(r.limit)
	if err := r.run(); err != nil {
		return nil, readError(err, r.frameNo, r.src.off, r.lineNo)
	}
	return r.idx.finish(r.src.off, r.src.sum.Sum(nil)), nil
}

func newReader(o ReaderOptions, visit func(*Row) error) (r *reader, free func(), err error) {
	if o.Memory <= 0 {
		o.Memory = DefaultMemory
	}
	if o.maxWindow == 0 {
		o.maxWindow = MaxWindow
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(o.maxWindow),
		zstd.WithDecoderMaxMemory(1<<63)) // of the whole text, which is never held
	if err != nil {
		return nil, nil, fmt.Errorf("arcfile: zstd decoder: %w", err)
	}
	return &reader{dec: dec, lines: bufio.NewReader(nil), limit: o.Memory, window: o.maxWindow, lineMax: o.Memory, visit: visit}, dec.Close, nil
}

// readError says where in the file err was found; an error of visit comes back
// as visit gave it.
func readError(err error, frame int, off, line int64) error {
	var v visitError
	switch {
	case errors.As(err, &v):
		return v.error
	case errors.Is(err, ErrMemory), errors.Is(err, ErrFormat):
	default:
		err = fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	return fmt.Errorf("frame %d, byte %d, line %d: %w", frame, off, line, err)
}

func (r *reader) run() error {
	for {
		sealed, err := r.src.next()
		switch {
		case errors.Is(err, io.EOF):
			return r.atEnd()
		case err != nil && r.version == 0:
			return fmt.Errorf("%w: %w", ErrFormat, err)
		case r.sealed:
			return errors.New("data behind the seal")
		case err != nil && r.ended:
			return fmt.Errorf("data behind the last frame: %w", err)
		case err != nil:
			return err
		}
		r.frameNo++
		if sealed {
			err = r.seal()
		} else {
			err = r.frame()
		}
		if err != nil {
			return err
		}
	}
}

// atEnd judges a stream that ends at the boundary of a frame.
func (r *reader) atEnd() error {
	switch {
	case r.version == 0:
		return fmt.Errorf("%w: empty", ErrFormat)
	case !r.ended:
		return errors.New("the file ends without its trailer")
	case r.version >= 2 && !r.sealed:
		return errors.New("the file ends without its seal")
	}
	return nil
}

func (r *reader) seal() error {
	if !r.ended || r.version < 2 {
		return errors.New("a seal that is not at the end of a version 2 file")
	}
	r.sealed = true
	return r.src.readSeal()
}

// frame reads the lines of one frame.
func (r *reader) frame() error {
	if r.ended {
		return errors.New("data behind the trailer")
	}
	if r.version == 1 {
		return errors.New("a second frame in a version 1 file")
	}
	if r.begin != nil {
		if err := r.begin(); err != nil {
			return err
		}
	}
	f := Frame{Offset: r.src.off}
	if err := r.dec.Reset(r.src); err != nil {
		return err
	}
	r.lines.Reset(r.dec)
	// In version 2 the header and the trailer have a frame of their own.
	alone := false
	for n := 0; ; n++ {
		line, err := r.readLine()
		if errors.Is(err, io.EOF) {
			if n == 0 {
				return errors.New("a frame without a line")
			}
			break
		}
		if err != nil {
			return err
		}
		r.lineNo++
		if alone || r.ended {
			return errors.New("a line behind the header or the trailer in the same frame")
		}
		switch isRow, err := r.line(line, &f); {
		case err != nil:
			return err
		case !isRow && r.version >= 2:
			if n > 0 {
				return errors.New("a trailer in a frame of rows")
			}
			alone = true
		}
	}
	if n, _ := io.Copy(io.Discard, r.src); n > 0 {
		return errors.New("bytes in the frame behind its content")
	}
	if f.Rows == 0 {
		return nil
	}
	f.Bytes = r.src.off - f.Offset
	if err := r.idx.frame(f); err != nil || r.end == nil {
		return err
	}
	return r.end()
}

// readLine returns the next line of the frame with its newline, valid until
// the next call; io.EOF at the end of the frame.
func (r *reader) readLine() ([]byte, error) {
	r.buf = r.buf[:0]
	for {
		part, err := r.lines.ReadSlice('\n')
		if int64(len(r.buf)+len(part)) > r.lineMax {
			if r.lineMax < r.limit {
				return nil, fmt.Errorf("a line longer than the %d bytes the header allows", r.lineMax)
			}
			return nil, fmt.Errorf("a line %w of %d bytes", ErrMemory, r.limit)
		}
		switch {
		case err == nil && len(r.buf) == 0:
			return part, nil
		case err == nil:
			r.buf = append(r.buf, part...)
			return r.buf, nil
		case errors.Is(err, io.EOF) && len(r.buf)+len(part) == 0:
			return nil, io.EOF
		case errors.Is(err, io.EOF):
			return nil, errors.New("a frame ends within a line")
		case !errors.Is(err, bufio.ErrBufferFull):
			return nil, err
		}
		r.buf = append(r.buf, part...)
	}
}

// trailerStart is how a trailer begins, in both versions. No row line can: a
// member of that name in one is refused.
const trailerStart = `{"trailer":true`

// line reads one line: the header first, then rows, then the trailer.
func (r *reader) line(line []byte, f *Frame) (isRow bool, err error) {
	switch {
	case r.version == 0:
		return false, r.header(line)
	case bytes.HasPrefix(line, []byte(trailerStart)):
		return false, r.trailer(line)
	}
	row, err := r.rows.parse(line)
	if err == nil {
		err = r.idx.row(row, len(line), f)
	}
	if err != nil {
		if id := r.rows.row.id; id != (uuid.UUID{}) {
			err = fmt.Errorf("row %s: %w", id, err)
		}
		return true, err
	}
	if r.visit != nil {
		row.line = line
		if err := r.visit(row); err != nil {
			return true, visitError{err}
		}
	}
	return true, nil
}

// decode reads the header or the trailer. Unlike a row they are read into Go
// values whole; those take up to some sixteen bytes per byte of text (an
// array of empty strings), so the line may take that part of the limit.
func decode(line []byte, limit int64, into any) error {
	if int64(len(line)) > limit/16 {
		return fmt.Errorf("a header or trailer of %d bytes, sixteen times that is %w of %d bytes", len(line), ErrMemory, limit)
	}
	// Whoever takes every line with an id for a row, as jq 'select(.id)'
	// does, must find the same rows.
	var row struct {
		ID jsontext.Value `json:"id"`
	}
	if err := jsonv2.Unmarshal(line, &row); err != nil {
		return err
	}
	if row.ID != nil {
		return errors.New("a header or trailer with the id of a row")
	}
	return jsonv2.Unmarshal(line, into)
}

func (r *reader) header(line []byte) error {
	r.idx.line(len(line))
	h, err := readHeader(line, r.limit)
	if err != nil {
		return err
	}
	r.version, r.rows.version, r.rows.limit = h.Version, h.Version, r.limit
	r.idx.header(h)
	if h.Limits != nil {
		r.lineMax = min(r.lineMax, h.Limits.LineBytes)
		r.src.maxWindow = min(r.src.maxWindow, uint64(max(h.Limits.WindowBytes, 0)))
		if int64(len(line)) > r.lineMax || r.src.window > r.src.maxWindow {
			return fmt.Errorf("a header of %d bytes in a window of %d, over the limits it gives", len(line), r.src.window)
		}
	}
	return nil
}

func readHeader(line []byte, limit int64) (*Header, error) {
	var kind struct {
		Format  string `json:"format"`
		Version int    `json:"version"`
	}
	if err := jsonv2.Unmarshal(line[:min(int64(len(line)), limit/16)], &kind); err != nil || kind.Format != Format {
		return nil, fmt.Errorf("%w: the first line is no header of the format %q", ErrFormat, Format)
	}
	if kind.Version < 1 || kind.Version > Version {
		return nil, fmt.Errorf("%w: version %d, this program reads 1 to %d", ErrFormat, kind.Version, Version)
	}
	var h Header
	if err := decode(line, limit, &h); err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	if a := h.Archive; a != nil {
		if _, err := parseID(a.ID); err != nil {
			return nil, fmt.Errorf("header: archive: id: %w", err)
		}
		if a.Part < 1 || a.Generation < 1 {
			return nil, fmt.Errorf("header: archive: part %d, generation %d: both count from 1", a.Part, a.Generation)
		}
	}
	return &h, nil
}

func (r *reader) trailer(line []byte) error {
	r.ended = true
	r.idx.line(len(line))
	return checkTrailer(line, r.limit, r.version, r.idx)
}

// checkTrailer holds what the trailer says against the rows of idx.
func checkTrailer(line []byte, limit int64, version int, idx *indexer) error {
	var t trailer
	if err := decode(line, limit, &t); err != nil {
		return fmt.Errorf("trailer: %w", err)
	}
	var counts struct {
		Rows *int64 `json:"rows"`
	}
	if len(t.Counts) > 0 {
		if err := jsonv2.Unmarshal(t.Counts, &counts); err != nil {
			return fmt.Errorf("trailer: counts: %w", err)
		}
	}
	rows := idx.x.Rows
	if version == 1 {
		t.Rows = counts.Rows
	}
	if t.Rows == nil {
		return errors.New("a trailer without the number of rows")
	}
	for _, n := range []*int64{t.Rows, counts.Rows} {
		if n != nil && *n != rows {
			return fmt.Errorf("the trailer counts %d rows, the file holds %d", *n, rows)
		}
	}
	if version >= 2 && t.RowIDs != hex.EncodeToString(idx.rowIDs.Sum(nil)) {
		return errors.New("the ids of the rows do not have the SHA-256 the trailer gives")
	}
	return nil
}
