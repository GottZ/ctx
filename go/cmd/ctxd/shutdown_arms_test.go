package main

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// deadlineDrain is a drainer that keeps what Wait was given.
type deadlineDrain struct {
	at  time.Time
	has bool
	err error
}

func (d *deadlineDrain) Wait(ctx context.Context) {
	d.at, d.has = ctx.Deadline()
	d.err = ctx.Err()
}

// TestShutdownGivesTheArmsTheDrainsTime (issue #369, point 12): the wait for
// the scheduler's arms ends with the HTTP drain's time, counted from the start
// of the shutdown, so it adds no step to the sum the stop grace period covers
// (TestShutdownBudgetSumsTheSteps); and the time still runs when the wait
// begins.
func TestShutdownGivesTheArmsTheDrainsTime(t *testing.T) {
	d := &deadlineDrain{}
	begin := time.Now()
	shutdownSequence(&http.Server{}, d, nil, func() {}, func() {}, func() {})
	end := time.Now()
	if !d.has || d.at.Before(begin.Add(shutdownHTTPTimeout)) || d.at.After(end.Add(shutdownHTTPTimeout)) {
		t.Errorf("the wait for the arms ends at %v (a deadline: %v), want %s after the start of the shutdown (%v)", d.at, d.has, shutdownHTTPTimeout, begin)
	}
	if d.err != nil {
		t.Errorf("the arms' time was over before the wait began: %v", d.err)
	}
}
