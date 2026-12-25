package arcfile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/klauspost/compress/zstd"
)

// WriterOptions are the choices of a writer. None of them makes another
// format: a reader takes every file they give.
type WriterOptions struct {
	// WindowBytes is the zstd window, a power of two up to MaxWindow; 0:
	// MaxWindow. The packer's memory follows it: packing a made-up day of
	// 930 MB of text took a process of 616 MiB at 128 MiB and one of 139 MiB
	// at 8 MiB, for a file of 31 and of 63 MB (at GOGC=100; 463 MiB at 50).
	WindowBytes int
	// FrameBytes is the text after which a new frame begins; 0:
	// DefaultFrameBytes.
	FrameBytes int64
	// Memory bounds the longest line and what is kept about the rows, as
	// ReaderOptions.Memory does; 0: DefaultMemory.
	Memory int64
}

// Writer writes one file, row by row. The caller hands it the rows of one
// tenant group after the other: a row whose scopes belong to other tenants
// than those of the row before begins a new frame.
type Writer struct {
	out   *sink
	enc   *zstd.Encoder
	opts  WriterOptions
	line  bytes.Buffer
	idx   *indexer
	frame Frame  // the open frame
	open  bool   // a frame is open
	group string // the tenants of its rows
	err   error  // the first failure: nothing is written after it
}

// sink counts and hashes what reaches the target.
type sink struct {
	w   io.Writer
	n   int64
	sum hash.Hash
}

func (s *sink) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	s.n += int64(n)
	s.sum.Write(p[:n])
	return n, err
}

// NewWriter begins a file on dst with its header. Format, version, the
// private note, the limits and the fields are the writer's to set.
func NewWriter(dst io.Writer, h Header, o WriterOptions) (*Writer, error) {
	if o.WindowBytes == 0 {
		o.WindowBytes = MaxWindow
	}
	if o.WindowBytes > MaxWindow {
		return nil, fmt.Errorf("arcfile: a window of %d bytes, the format allows %d", o.WindowBytes, MaxWindow)
	}
	if o.FrameBytes <= 0 {
		o.FrameBytes = DefaultFrameBytes
	}
	if o.Memory <= 0 {
		o.Memory = DefaultMemory
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression),
		zstd.WithWindowSize(o.WindowBytes), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, fmt.Errorf("arcfile: zstd encoder: %w", err)
	}
	h.Format, h.Version, h.Private, h.Fields = Format, Version, PrivateNote, fields
	h.Limits = &Limits{WindowBytes: int64(o.WindowBytes), LineBytes: o.Memory}
	w := &Writer{out: &sink{w: dst, sum: sha256.New()}, enc: enc, opts: o, idx: newIndexer(o.Memory)}
	w.idx.header(&h)
	if err := w.alone(h, func(line []byte) error { _, err := readHeader(line, o.Memory); return err }); err != nil {
		return nil, fmt.Errorf("arcfile: header: %w", err)
	}
	return w, nil
}

// Bytes is what reached the target so far.
func (w *Writer) Bytes() int64 { return w.out.n }

// Write appends r. It fails for a row a reader would refuse: one whose line
// is longer than the limit, one whose id the file holds already.
func (w *Writer) Write(r *Row) error {
	if w.err != nil {
		return w.err
	}
	w.err = w.write(r)
	return w.err
}

func (w *Writer) write(r *Row) error {
	w.line.Reset()
	if err := r.appendLine(&w.line, w.opts.Memory); err != nil {
		return fmt.Errorf("arcfile: row %s: %w", r.id, err)
	}
	if n := int64(w.line.Len()); n > w.opts.Memory {
		return fmt.Errorf("arcfile: row %s: a line of %d bytes, %w of %d bytes", r.id, n, ErrMemory, w.opts.Memory)
	}
	group := TenantGroup(r.ScopeTenants)
	if w.open && (group != w.group || w.frame.PlainBytes >= w.opts.FrameBytes) {
		if err := w.endFrame(); err != nil {
			return err
		}
	}
	if !w.open {
		w.group = group
		w.beginFrame()
	}
	if err := w.idx.row(r, w.line.Len(), &w.frame); err != nil {
		return fmt.Errorf("arcfile: row %s: %w", r.id, err)
	}
	if _, err := w.enc.Write(w.line.Bytes()); err != nil {
		return fmt.Errorf("arcfile: write row %s: %w", r.id, err)
	}
	return nil
}

// Close ends the file with the trailer and the seal and returns the index of
// what was written. counts is the caller's own account of the rows (nil:
// none).
func (w *Writer) Close(counts any) (*Index, error) {
	if w.err != nil {
		return nil, w.err
	}
	w.err = errors.New("arcfile: the file is closed")
	if w.open {
		if err := w.endFrame(); err != nil {
			return nil, err
		}
	}
	t := trailer{Trailer: true, Rows: &w.idx.x.Rows, RowIDs: hex.EncodeToString(w.idx.rowIDs.Sum(nil))}
	if counts != nil {
		b, err := json.Marshal(counts)
		if err != nil {
			return nil, fmt.Errorf("arcfile: trailer: %w", err)
		}
		t.Counts = b
	}
	if err := w.alone(t, func(line []byte) error { return checkTrailer(line, w.opts.Memory, Version, w.idx) }); err != nil {
		return nil, fmt.Errorf("arcfile: trailer: %w", err)
	}
	if _, err := w.out.Write(seal(w.out.sum.Sum(nil))); err != nil {
		return nil, fmt.Errorf("arcfile: seal: %w", err)
	}
	return w.idx.finish(w.out.n, w.out.sum.Sum(nil)), nil
}

// alone writes v as the one line of a frame of its own, once check, the
// reader's, has taken it.
func (w *Writer) alone(v any, check func(line []byte) error) error {
	w.line.Reset()
	enc := json.NewEncoder(&w.line)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	if err := check(w.line.Bytes()); err != nil {
		return err
	}
	w.idx.line(w.line.Len())
	w.enc.Reset(w.out)
	if _, err := w.enc.Write(w.line.Bytes()); err != nil {
		return err
	}
	return w.enc.Close()
}

func (w *Writer) beginFrame() {
	w.enc.Reset(w.out)
	w.frame, w.open = Frame{Offset: w.out.n}, true
}

func (w *Writer) endFrame() error {
	w.open = false
	if err := w.enc.Close(); err != nil {
		return fmt.Errorf("arcfile: end of a frame: %w", err)
	}
	w.frame.Bytes = w.out.n - w.frame.Offset
	return w.idx.frame(w.frame)
}
