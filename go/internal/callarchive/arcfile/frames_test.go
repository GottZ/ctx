package arcfile

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestReadFrames: some frames of a file give the rows Read gives of them, in
// the order that is asked for; a frame that is damaged, or not the one the index
// has, is an error; and an error of visit comes back as it is.
func TestReadFrames(t *testing.T) {
	var out bytes.Buffer
	w, err := NewWriter(&out, Header{}, WriterOptions{WindowBytes: 1 << 20, FrameBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	id := func(n int) string { return fmt.Sprintf("00000000-0000-7000-8000-%012d", n) }
	for n := range 5 {
		if err := w.Write(&Row{Columns: fmt.Appendf(nil, `{"id":%q,"created_at":%q,"scopes":["s"]}`, id(n), time.Unix(int64(n), 0).UTC().Format(time.RFC3339)), Request: []byte{byte(n)}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Close(nil); err != nil {
		t.Fatal(err)
	}
	x, err := Read(bytes.NewReader(out.Bytes()), ReaderOptions{}, nil)
	if err != nil || len(x.Frames) != 5 {
		t.Fatalf("%d frames, %v", len(x.Frames), err)
	}
	var got []string
	read := func(data []byte, frames ...int) error {
		got = nil
		return ReadFrames(bytes.NewReader(data), x, frames, ReaderOptions{}, func(r *Row) error {
			got = append(got, fmt.Sprintf("%s%d", r.ID(), r.Request))
			return nil
		})
	}
	if err := read(out.Bytes(), 3, 0, 1); err != nil || !slices.Equal(got, []string{id(3) + "[3]", id(0) + "[0]", id(1) + "[1]"}) {
		t.Errorf("%q, %v", got, err)
	}
	bad := bytes.Clone(out.Bytes())
	bad[x.Frames[3].Offset+x.Frames[3].Bytes-1] ^= 1 // its checksum
	if err := read(bad, 0, 3); !errors.Is(err, ErrDamaged) {
		t.Errorf("a damaged frame: %q, %v", got, err)
	}
	if err := read(bad, 0, 1); err != nil {
		t.Errorf("the frames beside it: %v", err)
	}
	x.Frames[1].Rows = 2
	if err := read(out.Bytes(), 1); !errors.Is(err, ErrDamaged) {
		t.Errorf("a frame with other rows than the index has: %v", err)
	}
	x.Frames[1].Rows, x.Frames[1].Bytes = 1, x.Frames[1].Bytes+3
	if err := read(out.Bytes(), 1); !errors.Is(err, ErrDamaged) {
		t.Errorf("a frame of another length than the index has: %v", err)
	}
	enough := errors.New("enough")
	if err := ReadFrames(bytes.NewReader(out.Bytes()), x, []int{0, 2}, ReaderOptions{}, func(*Row) error { return enough }); err != enough { //nolint:errorlint // as it is
		t.Errorf("an error of visit: %v", err)
	}
}
