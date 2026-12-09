package web

import (
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

// bodyDrainTimeout is how long the server waits for the unread rest of an
// HTTP/1 request's body before it answers and closes the connection.
var bodyDrainTimeout = time.Second

// maxDrain is how much of an unread body the server reads after the handler
// to keep the connection open for the client's next request, as Go's server
// does.
const maxDrain = 256 << 10

// longAgo is a read deadline that has already passed.
var longAgo = time.Unix(1, 0)

// connBody is a request body as it arrives on the client's connection. Each
// read gets a deadline, so a client that stops sending ends the read rather
// than holding the connection.
type connBody struct {
	body io.ReadCloser
	conn *http.ResponseController
	// timeout is how long a read waits for the client's next bytes, from
	// [go.laravel.com/config.Server.BodyTimeout]. Zero means no limit.
	timeout time.Duration
	// continues reports whether the client waits for permission to send the
	// body (Expect: 100-continue).
	continues bool
	// stream reports whether the body arrives on a stream of its own, as on
	// HTTP/2 and HTTP/3, rather than on the connection the client's next
	// request uses.
	stream bool
	// timer ends a read of a stream's body that waits too long.
	timer *time.Timer

	mu      sync.Mutex
	until   time.Time // when set, no read waits past it
	started bool      // a read has asked the client for bytes
	ended   bool      // the body has been read to its end
	stalled bool      // a read gave up waiting for the client
	stopped bool      // the handler is done with the body, so reads fail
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
	// Once a body ends, Go's server reads the connection to notice the
	// client leaving, and a deadline set then would look like it left.
	if !b.ended {
		deadline := b.until
		if b.timeout > 0 {
			if next := time.Now().Add(b.timeout); deadline.IsZero() || next.Before(deadline) {
				deadline = next
			}
		}
		// With no bound of its own, a read leaves the connection's deadline
		// as it is.
		if !deadline.IsZero() {
			_ = b.conn.SetReadDeadline(deadline)
		}
	}
	b.started = true
	b.mu.Unlock()

	n, err := b.body.Read(p)
	b.mu.Lock()
	switch {
	case b.stopped:
	case over(err):
		// The body may have ended before this read, when the server read
		// the rest of it to send the response, so this read's deadline goes.
		_ = b.conn.SetReadDeadline(time.Time{})
	}
	b.ended = b.ended || over(err)
	b.stalled = b.stalled || errors.Is(err, os.ErrDeadlineExceeded)
	b.mu.Unlock()

	return n, err
}

// readStream reads a stream's body. A stream's read deadline can keep running
// after a read returns, so it would count the time the handler spends between
// reads against the client. A timer bounds each read instead, and ends the
// stream's body only if the read is still waiting when it fires.
func (b *connBody) readStream(p []byte) (int, error) {
	b.mu.Lock()
	wait, bounded := b.timeout, b.timeout > 0
	if !b.until.IsZero() {
		if left := time.Until(b.until); !bounded || left < wait {
			wait, bounded = left, true
		}
	}
	b.mu.Unlock()

	if bounded {
		if b.timer == nil {
			b.timer = time.AfterFunc(wait, func() { _ = b.conn.SetReadDeadline(longAgo) })
		} else {
			b.timer.Reset(wait)
		}
	}
	n, err := b.body.Read(p)
	if bounded {
		b.timer.Stop()
	}

	return n, err
}

// Close stops reading the body. Closing an HTTP/1 body reads what's left of
// it, as the server does, so it waits for the client no longer than finish. A
// body with more to come is left for the server to close once the request is
// done. A stream's body closes at once.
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

// readerFunc is a function that reads as an [io.Reader].
type readerFunc func(p []byte) (int, error)

func (read readerFunc) Read(p []byte) (int, error) { return read(p) }

// over reports whether err says the body has ended.
func over(err error) bool {
	return err == io.EOF
}

// waitUntil keeps reads from waiting past until, or lifts that bound when
// until is zero. It returns the bound it replaces.
func (b *connBody) waitUntil(until time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.until
	b.until = until

	return old
}

// unread reports whether some of the body is still to be read.
func (b *connBody) unread() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return !b.ended
}

// giveUp stops reading the body without waiting for the rest of it, for a
// connection that closes after the response.
func (b *connBody) giveUp() {
	b.mu.Lock()
	b.stopped = true
	if !b.ended {
		_ = b.conn.SetReadDeadline(longAgo)
	}
	b.mu.Unlock()
}

// finish stops reading an HTTP/1 request's body once the handler is done with
// it. Go's server reads what's left of a body before it sends the
// response, so a client that declares a body and never sends it would
// otherwise hold the connection forever. finish waits briefly for the rest,
// so the connection stays open for the client's next request, then gives up
// and lets the server close it after the response. A handler still reading
// the body, past its route's timeout, fails at once.
func (b *connBody) finish() {
	b.mu.Lock()
	if b.stopped || b.ended {
		b.stopped = true
		b.mu.Unlock()

		return
	}
	b.stopped = true
	// A client that already stalled won't send the rest. One waiting for
	// permission to send its body won't either, since the response refuses
	// it. Either way the server closes the connection after the response.
	if b.stalled || b.continues && !b.started {
		_ = b.conn.SetReadDeadline(longAgo)
		b.mu.Unlock()

		return
	}
	// A writer that sets no deadlines isn't the server's own, and reading
	// the body through it could wait without end.
	if b.conn.SetReadDeadline(time.Now().Add(bodyDrainTimeout)) != nil {
		b.mu.Unlock()

		return
	}
	b.mu.Unlock()

	// One byte past maxDrain, so a body that ends exactly there still reports
	// its end. A body one byte longer ends with the last read, which only
	// the reads themselves show.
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
		// The body may have ended before, when the server read the rest of
		// it to send the response, so the deadline set above goes.
		_ = b.conn.SetReadDeadline(time.Time{})

		return
	}
	// The client stopped sending, or sent more than is worth reading. A
	// deadline in the past makes the server's own read fail at once.
	_ = b.conn.SetReadDeadline(longAgo)
}
