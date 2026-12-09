package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

var bodyDrainTimeout = time.Second

const maxDrain = 256 << 10

var longAgo = time.Unix(1, 0)

type connBody struct {
	body      io.ReadCloser
	conn      *http.ResponseController
	timeout   time.Duration
	continues bool
	stream    bool
	timer     *time.Timer

	mu       sync.Mutex
	until    time.Time
	deadline time.Time
	left     int64
	readGen  uint64
	started  bool
	reading  bool
	ended    bool
	stalled  bool
	stopped  bool
	unbound  bool
}

// net/http cancels parent when a read deadline expires even though the client
// is still connected to receive the 408 response.
func (b *connBody) context(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, expire := context.WithoutCancel(parent), context.CancelFunc(func() {})
	if deadline, ok := parent.Deadline(); ok {
		ctx, expire = context.WithDeadline(ctx, deadline)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(parent, func() {
		if !b.gaveUp() {
			cancel(context.Cause(parent))
		}
	})

	return ctx, func() {
		stop()
		cancel(nil)
		expire()
	}
}

func (b *connBody) gaveUp() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ended {
		return false
	}
	late := b.reading && !b.deadline.IsZero() && !time.Now().Before(b.deadline)

	return late || b.stalled || b.stopped && !b.unbound
}

func (b *connBody) Read(p []byte) (int, error) {
	if b.stream {
		return b.readStream(p)
	}

	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()

		return 0, http.ErrBodyReadAfterClose
	}
	// After EOF, net/http runs a background read to detect disconnects; a
	// leftover read deadline would trip it falsely.
	if !b.ended {
		deadline := b.until
		if b.timeout > 0 {
			if next := time.Now().Add(b.timeout); deadline.IsZero() || next.Before(deadline) {
				deadline = next
			}
		}
		if !deadline.IsZero() {
			_ = b.conn.SetReadDeadline(deadline)
		}
		b.deadline = deadline
	}
	b.started = true
	b.reading = true
	b.mu.Unlock()

	n, err := b.body.Read(p)
	b.mu.Lock()
	b.reading = false
	if b.left >= int64(n) {
		b.left -= int64(n)
	}
	switch {
	case b.stopped:
	case over(err):
		_ = b.conn.SetReadDeadline(time.Time{})
	}
	b.ended = b.ended || over(err)
	b.stalled = b.stalled || errors.Is(err, os.ErrDeadlineExceeded)
	b.mu.Unlock()

	return n, timedOut(err)
}

func timedOut(err error) error {
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		return err
	}

	return &Error{Status: http.StatusRequestTimeout, Message: "The request body took too long to arrive.", Err: err}
}

// net/http's HTTP/2 stream read deadline persists across reads, so bound each
// read with a timer instead.
func (b *connBody) readStream(p []byte) (int, error) {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()

		return 0, http.ErrBodyReadAfterClose
	}
	wait, bounded := b.timeout, b.timeout > 0
	if !b.until.IsZero() {
		if left := time.Until(b.until); !bounded || left < wait {
			wait, bounded = left, true
		}
	}
	if bounded && wait <= 0 {
		_ = b.conn.SetReadDeadline(longAgo)
		b.stalled = true
		b.mu.Unlock()

		return 0, timedOut(os.ErrDeadlineExceeded)
	}
	gen := b.readGen
	b.reading = true
	if bounded {
		if b.timer == nil {
			b.timer = time.AfterFunc(wait, func() { b.endStream(gen) })
		} else {
			b.timer.Reset(wait)
		}
	}
	b.mu.Unlock()

	n, err := b.body.Read(p)

	b.mu.Lock()
	b.reading = false
	if bounded && b.timer != nil && !b.timer.Stop() {
		b.readGen++
		b.timer = nil
	}
	b.stalled = b.stalled || errors.Is(err, os.ErrDeadlineExceeded)
	b.mu.Unlock()

	return n, timedOut(err)
}

func (b *connBody) endStream(gen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.stopped && b.reading && b.readGen == gen {
		_ = b.conn.SetReadDeadline(longAgo)
	}
}

func (b *connBody) release() {
	b.mu.Lock()
	b.stopped = true
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	b.mu.Unlock()
}

func (b *connBody) Close() error {
	if b.stream {
		return b.body.Close()
	}
	b.finish()
	if b.unread() {
		return nil
	}

	return b.body.Close()
}

type readerFunc func(p []byte) (int, error)

func (read readerFunc) Read(p []byte) (int, error) { return read(p) }

func over(err error) bool {
	return err == io.EOF
}

func (b *connBody) waitUntil(until time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.until
	b.until = until

	return old
}

func (b *connBody) unread() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return !b.ended
}

func (b *connBody) brief() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.left <= maxDrain+1
}

func (b *connBody) owed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return !b.ended && !b.unbound
}

// net/http drains unread HTTP/1 request bodies before writing the response;
// bound that drain so a client that never finishes its body can't stall it.
func (b *connBody) finish() {
	b.mu.Lock()
	if b.stopped || b.ended {
		b.stopped = true
		b.mu.Unlock()

		return
	}
	b.stopped = true
	if b.stalled || b.continues && !b.started {
		_ = b.conn.SetReadDeadline(longAgo)
		b.mu.Unlock()

		return
	}
	if b.conn.SetReadDeadline(time.Now().Add(bodyDrainTimeout)) != nil {
		b.unbound = true
		b.mu.Unlock()

		return
	}
	if b.left > maxDrain+1 {
		_ = b.conn.SetReadDeadline(longAgo)
		b.mu.Unlock()

		return
	}
	b.mu.Unlock()

	ended := false
	_, _ = io.CopyN(io.Discard, readerFunc(func(p []byte) (int, error) {
		n, err := b.body.Read(p)
		ended = ended || over(err)

		return n, err
	}), maxDrain+1)

	if ended {
		b.mu.Lock()
		b.ended = true
		b.mu.Unlock()
		_ = b.conn.SetReadDeadline(time.Time{})

		return
	}
	_ = b.conn.SetReadDeadline(longAgo)
}
