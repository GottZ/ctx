package arcfile

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"

	"crypto/sha256"

	"github.com/klauspost/compress/zstd"
)

// The seal is the last frame of a version 2 file: a skippable zstd frame
// whose content is the line "ctxarc-seal sha256 <hex>\n", the SHA-256 of
// every byte before the frame. sealMagic is one of the sixteen magic numbers
// zstd reserves for skippable frames; 0x184D2A50 (pzstd) and 0x184D2A5E (the
// seekable format) are in use elsewhere.
const (
	sealMagic = 0x184D2A5C
	sealText  = "ctxarc-seal sha256 "
	sealBody  = len(sealText) + 2*sha256.Size + 1
	sealBytes = 8 + sealBody
)

func seal(sum []byte) []byte {
	b := binary.LittleEndian.AppendUint32(make([]byte, 0, sealBytes), sealMagic)
	b = binary.LittleEndian.AppendUint32(b, uint32(sealBody))
	return append(b, sealText+hex.EncodeToString(sum)+"\n"...)
}

// frameSource cuts a stream into its zstd frames without decompressing it:
// a frame is a header, blocks that each begin with their length, and a
// checksum (RFC 8878). Read hands out the bytes of the current frame and
// ends with it. That gives every frame its place in the file, and the
// decoder never sees a frame this package would not take.
type frameSource struct {
	br  *bufio.Reader
	sum hash.Hash // over every byte handed out
	off int64
	// tee gets every byte handed out as well; nil: nobody.
	tee io.Writer

	maxWindow uint64
	window    uint64 // of the current frame
	left      int    // bytes of the current piece still to hand out
	last      bool   // the current piece is the frame's last
	inFrame   bool
}

func newFrameSource(r io.Reader, maxWindow uint64) *frameSource {
	return &frameSource{br: bufio.NewReader(r), sum: sha256.New(), maxWindow: maxWindow}
}

// peek returns the next n bytes without taking them.
func (s *frameSource) peek(n int) ([]byte, error) {
	b, err := s.br.Peek(n)
	if errors.Is(err, io.EOF) && len(b) > 0 {
		err = io.ErrUnexpectedEOF
	}
	return b, err
}

// next begins the frame at the current place: io.EOF at the end of the
// stream, sealed for a skippable frame with the seal's magic number.
func (s *frameSource) next() (sealed bool, err error) {
	b, err := s.peek(4)
	if err != nil {
		return false, err
	}
	if binary.LittleEndian.Uint32(b) == sealMagic {
		return true, nil
	}
	b, err = s.peek(zstd.HeaderMaxSize)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	var h zstd.Header
	if err := h.Decode(b); err != nil {
		return false, err
	}
	window := h.WindowSize
	if h.SingleSegment {
		window = h.FrameContentSize
	}
	switch {
	case h.Skippable:
		return false, errors.New("a skippable frame that is not the seal")
	case h.DictionaryID != 0:
		return false, errors.New("a frame with a dictionary")
	case !h.HasCheckSum:
		return false, errors.New("a frame without a checksum")
	case window > s.maxWindow:
		return false, fmt.Errorf("a frame with a window of %d bytes, the format allows %d", window, s.maxWindow)
	}
	s.window, s.left, s.last, s.inFrame = window, h.HeaderSize, false, true
	return false, nil
}

// Read hands out the bytes of the current frame, io.EOF behind its last.
func (s *frameSource) Read(p []byte) (int, error) {
	if s.left == 0 {
		if err := s.piece(); err != nil {
			return 0, err
		}
	}
	n, err := s.br.Read(p[:min(len(p), s.left)])
	s.took(p[:n])
	s.left -= n
	if s.tee != nil {
		if _, terr := s.tee.Write(p[:n]); terr != nil {
			return 0, visitError{terr} // the target's, and nothing is wrong with the file
		}
	}
	return n, noEOF(err)
}

// piece finds the next piece of the frame: a block with its header, the
// checksum with the last one.
func (s *frameSource) piece() error {
	if s.last || !s.inFrame {
		s.inFrame = false
		return io.EOF
	}
	b, err := s.peek(3)
	if err != nil {
		return noEOF(err)
	}
	head := uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
	size := int(head >> 3)
	switch head >> 1 & 3 {
	case 1: // one byte, repeated size times
		size = 1
	case 3:
		return errors.New("a block of a reserved type")
	}
	s.left = 3 + size
	if head&1 != 0 {
		s.last = true
		s.left += 4 // the frame's checksum
	}
	return nil
}

func (s *frameSource) took(b []byte) {
	s.sum.Write(b)
	s.off += int64(len(b))
}

// readSeal takes the seal and holds it against the bytes before it.
func (s *frameSource) readSeal() error {
	want := seal(s.sum.Sum(nil))
	got := make([]byte, sealBytes)
	if _, err := io.ReadFull(s.br, got); err != nil {
		return fmt.Errorf("the seal is cut: %w", noEOF(err))
	}
	s.took(got)
	if string(got) != string(want) {
		return errors.New("the bytes do not have the SHA-256 of the seal")
	}
	return nil
}
