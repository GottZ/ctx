package goldset

import (
	"errors"
	"fmt"

	"github.com/GottZ/ctx/internal/backends"
)

// ErrAboveTrust: a prompt shows a block whose level is above what the backend
// row may receive (its trust, backends.Trust.Allows). The run ends before the
// first call and sends nothing. The prompt is not left out instead: a slice
// drawn from the blocks a backend may see is another slice than the one asked
// for, and its result would not say so.
var ErrAboveTrust = errors.New("the backend's trust does not admit the level of the blocks (one that is archived or gone counts as credentials)")

// Levels are the effective levels of blocks by id: the block's sensitivity
// raised by the floor of its scope, as every other call sends it (issue #750).
// cmd/ctx-goldset reads them with the server's own functions; this package
// only applies them.
type Levels map[string]backends.Sensitivity

// Of is the level of a prompt that shows the blocks ids: the highest of
// theirs. A block without a level (gone or archived since it was drawn) counts
// as credentials, and so does a prompt that names no block.
func (l Levels) Of(ids ...string) backends.Sensitivity {
	parts := make([]backends.Sensitivity, len(ids))
	for i, id := range ids {
		parts[i] = l[id]
	}
	return backends.MaxSensitivity(parts...)
}

// Admit is ErrAboveTrust when the backend may not receive a prompt of one of
// levels, for a run to ask before its first call; Ask holds each call to it.
func (c *ChatClient) Admit(levels ...backends.Sensitivity) error {
	return admit(c.Trust, levels...)
}

func admit(trust backends.Trust, levels ...backends.Sensitivity) error {
	above := 0
	for _, l := range levels {
		if !trust.Allows(l) {
			above++
		}
	}
	if above == 0 {
		return nil
	}
	return fmt.Errorf("%w: %d of %d prompts, up to %s, for a backend with trust %q", ErrAboveTrust, above, len(levels), backends.MaxSensitivity(levels...), trust)
}
