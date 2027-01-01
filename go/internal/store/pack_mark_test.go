package store

import (
	"errors"
	"testing"
)

// A mark is read closed: only the level trusted is not held, and a mark this
// package cannot decode is one without a level.
func TestPackMarkHeld(t *testing.T) {
	for _, c := range []struct {
		name string
		raw  []byte
		mark bool
		held bool
	}{
		{"no mark", nil, false, false},
		{"untrusted", []byte(`{"id":"p","trust":"untrusted"}`), true, true},
		{"trusted", []byte(`{"id":"p","trust":"trusted"}`), true, false},
		{"a level nobody defined", []byte(`{"id":"p","trust":"Trusted"}`), true, true},
		{"no level", []byte(`{"id":"p"}`), true, true},
		{"no object", []byte(`"trusted"`), true, true},
		{"a level of another type", []byte(`{"id":"p","trust":true}`), true, true},
		{"json null", []byte(`null`), true, true},
	} {
		m := scanPackMark(c.raw)
		if (m != nil) != c.mark || m.Held() != c.held {
			t.Errorf("%s: mark %v, held %v; want %v, %v", c.name, m != nil, m.Held(), c.mark, c.held)
		}
	}
	m := scanPackMark([]byte(`{"id":"p","name":"n","version":3,"source":"s","manifest_sha256":"m","trust":"trusted","block_sha256":"b","row_sha256":"r"}`))
	if m == nil || *m != (PackMark{ID: "p", Name: "n", Version: 3, Source: "s", ManifestSHA256: "m", Trust: PackTrusted, BlockSHA256: "b", RowSHA256: "r"}) {
		t.Errorf("a whole mark decodes to %+v", m)
	}
	if serverHeldReason(false, false) != nil || !errors.Is(serverHeldReason(true, false), ErrProvenanceProtected) ||
		!errors.Is(serverHeldReason(false, true), ErrPackProtected) || !errors.Is(serverHeldReason(true, true), ErrPackProtected) {
		t.Error("serverHeldReason names the wrong refusal")
	}
}
