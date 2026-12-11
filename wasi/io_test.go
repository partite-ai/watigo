package wasi

import (
	"bytes"
	"context"
	"math"
	"testing"
)

// gateWriter's first write waits until gate is closed.
type gateWriter struct {
	gate    chan struct{}
	started chan struct{}
	buf     bytes.Buffer
	first   bool
}

func (w *gateWriter) Write(b []byte) (int, error) {
	if !w.first {
		w.first = true
		close(w.started)
		<-w.gate
	}
	return w.buf.Write(b)
}

// A write abandoned when its context ends finishes on its own, before the
// stream's next write.
func TestAbandonedWriteKeepsOrder(t *testing.T) {
	w := &gateWriter{gate: make(chan struct{}), started: make(chan struct{})}
	s := &writerStream{w: w}
	ctx, cancel := context.WithCancel(context.Background())
	func() {
		defer func() {
			if r := recover(); r != context.Canceled {
				t.Fatalf("recovered %v", r)
			}
		}()
		go func() {
			<-w.started
			cancel()
		}()
		s.Write(ctx, []byte("first "))
		t.Fatal("the write returned")
	}()
	close(w.gate)
	if err := res0(s.Write(context.Background(), []byte("second"))); err != nil {
		t.Fatal(err)
	}
	if got := w.buf.String(); got != "first second" {
		t.Fatalf("%q", got)
	}
}

// A wait for the longest duration a program can ask for, as programs do
// to wait forever, lies in the future rather than wrapping around to
// the past.
func TestLongestDurationIsTheFuture(t *testing.T) {
	m := (*monotonicImpl)(Config{}.newState())
	ctx := context.Background()
	for _, d := range []uint64{1 << 63, math.MaxUint64} {
		if m.SubscribeDuration(ctx, d).Impl().(*pollable).Ready(ctx) {
			t.Errorf("a pollable for %d ns is ready at once", d)
		}
		if m.SubscribeInstant(ctx, d).Impl().(*pollable).Ready(ctx) {
			t.Errorf("a pollable for instant %d is ready at once", d)
		}
	}
}
