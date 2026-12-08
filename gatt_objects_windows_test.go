package bluetooth

import (
	"errors"
	"testing"
	"time"
)

func noStep(string) func() { return func() {} }

func TestGattObjectsRelease(t *testing.T) {
	var g gattObjects
	var order []string
	record := func(what string) func() { return func() { order = append(order, what) } }

	generation := g.generation.Load()
	g.addService(record("close service"), record("release service"))
	g.addCharacteristic(record("release characteristic"))
	g.subscribe("characteristic", record("unsubscribe"))

	if err := g.use(generation, func() error { return nil }); err != nil {
		t.Fatalf("use() before a release = %v", err)
	}
	if !g.release(time.Second, noStep) {
		t.Fatal("release() = false, want the objects released")
	}

	want := []string{"unsubscribe", "close service", "release service", "release characteristic"}
	if len(order) != len(want) {
		t.Fatalf("release order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("release order = %v, want %v", order, want)
		}
	}

	// A released object takes no more calls; objects of the next discovery do.
	called := false
	err := g.use(generation, func() error { called = true; return nil })
	if !errors.Is(err, errDeviceClosed) || called {
		t.Errorf("use() of a released object = %v (called %v), want %v", err, called, errDeviceClosed)
	}
	if err := g.use(g.generation.Load(), func() error { return nil }); err != nil {
		t.Errorf("use() of the next generation = %v", err)
	}

	// Everything is released once.
	order = nil
	g.release(time.Second, noStep)
	if len(order) != 0 {
		t.Errorf("second release touched %v again", order)
	}
}

func TestGattObjectsReleaseWaitsForRunningCalls(t *testing.T) {
	tests := []struct {
		name        string
		callReturns bool
		wantFreed   bool
	}{
		{"a running call finishes first", true, true},
		{"a call that never returns leaks its generation", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var g gattObjects
			closed, freed := false, false
			g.addService(func() { closed = true }, func() { freed = true })
			generation := g.generation.Load()

			running := make(chan struct{})
			finish := make(chan struct{})
			callDone := make(chan struct{})
			go func() {
				defer close(callDone)
				_ = g.use(generation, func() error {
					close(running)
					<-finish
					return nil
				})
			}()
			<-running

			if tt.callReturns {
				time.AfterFunc(20*time.Millisecond, func() { close(finish) })
			}
			got := g.release(200*time.Millisecond, noStep)
			if got != tt.wantFreed || freed != tt.wantFreed {
				t.Errorf("release() = %v, freed = %v, want %v", got, freed, tt.wantFreed)
			}
			if !closed {
				t.Error("the service was not closed")
			}

			// Retired either way, and the next generation is not held up
			// behind a stuck call.
			if err := g.use(generation, func() error { return nil }); !errors.Is(err, errDeviceClosed) {
				t.Errorf("use() of the retired generation = %v, want %v", err, errDeviceClosed)
			}
			if err := g.use(g.generation.Load(), func() error { return nil }); err != nil {
				t.Errorf("use() of the next generation = %v", err)
			}

			if !tt.callReturns {
				close(finish)
			}
			<-callDone
		})
	}
}

func TestGattObjectsUnsubscribe(t *testing.T) {
	var g gattObjects
	cancelled := 0
	g.subscribe("a", func() { cancelled++ })

	g.unsubscribe("b") // no handler: nothing happens
	g.unsubscribe("a")
	g.unsubscribe("a")
	if cancelled != 1 {
		t.Errorf("cancelled %d times, want 1", cancelled)
	}

	g.release(time.Second, noStep)
	if cancelled != 1 {
		t.Errorf("release cancelled a removed handler again")
	}
}
