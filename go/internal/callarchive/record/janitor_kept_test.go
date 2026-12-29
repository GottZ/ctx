package record

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
)

// TestJanitorKnowsWhatStays: the files that stay are those that Tidy named last. A run
// that did not come to look at them changes nothing about it, and one that failed
// over something else has looked.
func TestJanitorKnowsWhatStays(t *testing.T) {
	one := map[string]callarchive.KeptFile{"a": {File: "f"}}
	steps := []struct {
		says map[string]callarchive.KeptFile
		err  error
		want int // afterwards
	}{
		{nil, errors.New("the disk is not there"), 0},
		{one, errors.New("a rewrite is stuck"), 1},
		{nil, nil, 1},
		{nil, errors.New("the disk is not there"), 1},
		{map[string]callarchive.KeptFile{}, nil, 0},
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	n := 0
	r := New(Options{JanitorEvery: time.Millisecond, Tidy: func(context.Context) (map[string]callarchive.KeptFile, error) {
		if n > 0 {
			if got := KeptFiles(); len(got) != steps[n-1].want {
				t.Errorf("after step %d: %v, want %d", n, got, steps[n-1].want)
			}
		}
		if n == len(steps) {
			stop()
			return nil, nil
		}
		n++
		return steps[n-1].says, steps[n-1].err
	}})
	if got := KeptFiles(); len(got) != 0 {
		t.Errorf("without a recorder: %v", got)
	}
	Install(r)
	defer Install(nil)
	r.Run(ctx)
	if n != len(steps) {
		t.Errorf("%d steps", n)
	}
}
