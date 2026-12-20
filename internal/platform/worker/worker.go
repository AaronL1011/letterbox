// Package worker holds what reactors and jobs share about handling one JetStream
// message: a time limit, keeping the message from redelivery while it runs,
// turning a panic into an error, and the backoff between attempts.
package worker

import (
	"context"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Backoff is the default wait before each retry: attempt 1 failed → Backoff[0].
var Backoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour}

// Delay picks the wait after a failed attempt (1-based) from a backoff table,
// repeating the last entry.
func Delay(table []time.Duration, attempt int) time.Duration {
	if len(table) == 0 {
		table = Backoff
	}
	return table[min(max(attempt-1, 0), len(table)-1)]
}

// heartbeat is how often a running handler tells JetStream it's still working.
// It must be well under the consumer's AckWait.
const heartbeat = 20 * time.Second

// AckWait is the consumer setting Run's heartbeat is designed for.
const AckWait = time.Minute

// Run calls fn with a timeout, keeping m from redelivery while it works and
// recovering a panic as an error.
func Run(ctx context.Context, m jetstream.Msg, timeout time.Duration, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stop := keepAlive(m)
	defer stop()
	return Safely(func() error { return fn(ctx) })
}

func keepAlive(m jetstream.Msg) (stop func()) {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				_ = m.InProgress()
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

// Safely runs fn, turning a panic into an error that carries the stack.
func Safely(fn func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return fn()
}
