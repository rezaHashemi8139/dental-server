package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestAIGate(t *testing.T) {
	now := time.Unix(1_000, 0)
	enabled, failure, reads := false, error(nil), 0
	gate := &AIGate{now: func() time.Time { return now }, read: func(context.Context) (bool, error) {
		reads++
		return enabled, failure
	}}
	want := func(step string, open bool, wantReads int) {
		t.Helper()
		if got := gate.Open(t.Context()); got != open || reads != wantReads {
			t.Errorf("%s: open = %v after %d reads, want %v after %d", step, got, reads, open, wantReads)
		}
	}
	want("off by default", false, 1)
	enabled = true
	want("remembered", false, 1)
	gate.Changed()
	want("switched on", true, 2)
	now = now.Add(4999 * time.Millisecond)
	want("still fresh", true, 2)
	enabled = false
	now = now.Add(time.Millisecond)
	want("5 seconds old", false, 3)

	// Not readable: off, whatever it was, and asked again soon.
	enabled, failure = true, errors.New("no database")
	gate.Changed()
	want("not readable", false, 4)
	want("not asked at once", false, 4)
	failure = nil
	now = now.Add(time.Second)
	want("readable again", true, 5)

	// A caller that gave up says nothing about the switch.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	failure = context.Canceled
	gate.Changed()
	if gate.Open(ctx) {
		t.Error("open for a caller that left")
	}
	failure = nil
	want("the next caller", true, 7)

	if (*AIGate)(nil).Open(t.Context()) {
		t.Error("a server without a gate is open")
	}
}

// A read that began before the switch was changed must not bring the old value back.
func TestAIGateSlowRead(t *testing.T) {
	var enabled = make(chan bool)
	started := make(chan struct{}, 2)
	gate := &AIGate{now: time.Now, read: func(context.Context) (bool, error) {
		started <- struct{}{}
		return <-enabled, nil
	}}
	var wg sync.WaitGroup
	wg.Go(func() { gate.Open(context.Background()) })
	<-started
	wg.Go(gate.Changed) // waits for the read
	enabled <- true
	wg.Wait()
	go func() { enabled <- false }()
	if gate.Open(t.Context()) {
		t.Error("the old value is still used")
	}
}
