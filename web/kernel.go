package web

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/config"
	"go.laravel.com/cookie"
	"go.laravel.com/head"
	"go.laravel.com/internal/cloud"
	"go.laravel.com/internal/loghandler"
	"go.laravel.com/internal/scope"
)

// Kernel is the outermost HTTP layer of a Laravel application. It implements
// [http.Handler], wrapping each incoming [*http.Request] into a [*Request],
// invoking Handler, and writing the returned [*Response].
//
// Around Handler, Kernel resolves client IP and scheme from trusted [Proxies],
// trims trailing path slashes, assigns a request ID, recovers panics, renders
// and reports errors, and logs each completed request.
//
// Package laravel constructs the application's Kernel automatically. Construct
// a Kernel directly when unit-testing a [Handler] or [Middleware] in
// isolation; the zero Kernel responds with 404 Not Found.
type Kernel struct {
	// Config holds the application configuration. When nil, [config.Default]
	// is used.
	Config *config.Config
	// Handler handles incoming requests, typically the global middleware stack
	// wrapping the router.
	Handler Handler
	// Errors configures error ignoring, reporting, and custom rendering.
	Errors Errors
	// Head sets the default HTML head metadata for rendered pages.
	Head head.Config
	// Logger receives request logs and reported errors. When nil,
	// [slog.Default] is used.
	Logger *slog.Logger
	// Proxies lists reverse proxies trusted for X-Forwarded-* headers.
	Proxies Proxies
	// Health is the GET/HEAD path (such as "/up") answered with a 200 OK
	// health page without running Handler. Empty disables the health check.
	Health string
	// Views renders HTML templates for [View]. When nil, view rendering fails.
	Views Views
	// Public is the directory containing static files. Requests targeting a
	// directory inside Public preserve their trailing slash.
	Public string
	// Stop is closed when the server begins shutting down, terminating active
	// server-sent event streams.
	Stop <-chan struct{}
	// Tracer creates OpenTelemetry server spans for requests. When nil,
	// tracing is disabled.
	Tracer trace.Tracer
	// Background runs tasks scheduled with [Request.Background] and tracks
	// them for graceful shutdown. When nil, tasks run in untracked goroutines.
	Background func(ctx context.Context, work func(ctx context.Context))
	// Scope attaches the application scope to each incoming request's context
	// so framework packages can resolve services from the request. Package
	// laravel sets Scope automatically. When nil, Kernel attaches a minimal
	// scope exposing Config, Logger, Views, and Report.
	Scope func(r *Request) context.Context
}

var defaultConfig = config.Default()

func (k *Kernel) config() *config.Config {
	if k.Config != nil {
		return k.Config
	}

	return defaultConfig
}

// kernelScope is the minimal request scope attached when Kernel.Scope is nil,
// exposing only the services Kernel itself owns.
type kernelScope struct {
	k       *Kernel
	request *Request
}

func (s kernelScope) Config() *config.Config {
	return s.k.config()
}

func (s kernelScope) Logger() *slog.Logger {
	return s.k.logger()
}

func (s kernelScope) Views() Views {
	return s.k.views()
}

func (s kernelScope) Report(ctx context.Context, err error) {
	s.k.Report(s.request.WithContext(ctx), err)
}

func (s kernelScope) ReportFailure(ctx context.Context, err error, attrs ...any) {
	s.k.Report(s.request.WithContext(ctx), err, attrs...)
}

func (k *Kernel) logger() *slog.Logger {
	if k.Logger != nil {
		return k.Logger
	}

	return slog.Default()
}

// ServeHTTP implements [http.Handler], wrapping hr into a [*Request], running
// k.Handler, writing the response, and running registered [Request.OnFinish]
// cleanup callbacks.
func (k *Kernel) ServeHTTP(w http.ResponseWriter, hr *http.Request) {
	started := time.Now()
	hr, span := k.startSpan(hr)
	r, written := k.request(hr, w)
	status := http.StatusInternalServerError
	spanStatus := status
	// Outside local development, the platform's access logs already record
	// each request.
	level := slog.LevelDebug
	if k.config().App.Env == config.Local {
		level = slog.LevelInfo
	}

	defer func() {
		// Cleanup happens after the visitor has the response, so it stays
		// out of the duration.
		logger := k.logger()
		logEnabled := logger.Enabled(r.Context(), level)
		var elapsed time.Duration
		if logEnabled {
			elapsed = time.Since(started)
		}
		r.state.cancel()
		r.state.finish(w)
		r.state.captured.record(func() { r.state.captured.answered = true })

		if logEnabled {
			logger.Log(r.Context(), level, fmt.Sprintf("%s %s %d", r.Method, r.URL.Path, status),
				"status", status,
				"duration_ms", float64(elapsed.Microseconds())/1000,
			)
		}
		endSpan(span, r, spanStatus)
	}()

	if capture, ok := hr.Context().Value(captureKey{}).(capture); ok {
		capture.into.Request = r
		r.state.plainCookies = capture.plainCookies
		r.state.captured = capture.into
	}

	var res *Response
	switch {
	case k.isHealthCheck(hr):
		r.state.route.URI, res, level = k.Health, HTML(healthy), slog.LevelDebug
	case k.isReloadStream(hr):
		res, level = k.reloadStream(r), slog.LevelDebug
	case k.Handler == nil:
		res = k.renderError(r, &Error{Status: http.StatusNotFound}, 0)
	default:
		res = k.Handler.Respond(r)
	}
	if err := r.ensureBrowsersKeep(res.cookies); err != nil {
		res = k.renderError(r, err, 0)
	}

	if vals := res.Header[RequestIDHeader]; len(vals) == 0 || vals[0] == "" {
		res.Header[RequestIDHeader] = []string{r.ID()}
	}

	// A handler that returned its response is done with the body. One that
	// writes the response itself may still read it.
	if res.stream == nil {
		written.end()
	}
	func() {
		// A handler that panics as it writes is done with the body too.
		defer written.end()
		res.write(written, r)
	}()
	status = cmp.Or(written.status, res.status())
	spanStatus = status
	// The visitor may also leave after the handler has returned, part way
	// through a stream or a download. The server ends the request's context
	// when it notices, but a file sent with sendfile fails without telling
	// it, so the writer notices too. Keep a 5xx status on the span so a
	// server error isn't masked as a client disconnect.
	// Giving up on a body the client still owed ends the request's context
	// too, with the client still there to get the response.
	if ctx := hr.Context(); written.left || !written.owed && ctx.Err() != nil && context.Cause(ctx) == context.Canceled {
		status = statusClientClosed
		if spanStatus < http.StatusInternalServerError {
			spanStatus = statusClientClosed
		}
	}
}

// statusWriter records the status that was sent, which only the writer
// knows for a file, a range request, or a standard handler, and whether the
// connection failed while it was sent.
type statusWriter struct {
	http.ResponseWriter
	status int
	left   bool
	// body is an HTTP/1 request's body, which is read no further once the
	// handler is done with it.
	body *connBody
	// stream is an HTTP/2 or HTTP/3 request's body, which lets go of the
	// writer once the request is done.
	stream *connBody
	// duplex reports whether the handler may read the body while it writes
	// the response, so the body ends only once the handler returns.
	duplex bool
	// reads reports whether the handler asked to read the body while it
	// writes the response, so a flush leaves the body to it.
	reads bool
	// owed reports whether the client still owed some of the body when the
	// server stopped reading it.
	owed bool
}

// begin lets the response begin with some of the request's body unread. An
// HTTP/1 server sends no response until it has read what's left of the body,
// which a client may never send.
//
// A handler writing the response itself may still read the body, so the
// server leaves the body to it, and end reads what's left once it returns.
func (w *statusWriter) begin() {
	if w.body != nil && !w.duplex && w.body.unread() {
		w.duplex = true
		_ = http.NewResponseController(w.ResponseWriter).EnableFullDuplex()
	}
}

// settle reads what's left of a short body once the handler sends the start
// of its response, as Go's server does. Only with the body at its end does
// the server watch the connection and end the request's context when the
// client leaves, which a stream waiting for its next event relies on. A
// handler that asked for full duplex keeps its body, and so does one whose
// body is too long to read here.
func (w *statusWriter) settle() {
	if w.body != nil && !w.reads && w.body.brief() {
		w.end()
	}
}

// end stops reading the request's body once the handler is done with it.
func (w *statusWriter) end() {
	if w.stream != nil {
		w.stream.release()
		w.stream = nil
	}
	if w.body == nil {
		return
	}
	w.body.finish()
	// Closing the connection after the response keeps the server from
	// reading the rest of the body before it answers.
	if w.owed = w.body.owed(); w.owed {
		w.Header().Set("Connection", "close")
	}
	w.body = nil
}

// Hijack hands the connection to a standard handler, which reads the rest of
// the request from it.
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.body = nil
	}

	return conn, rw, err
}

// SetReadDeadline keeps a standard handler's own deadline for reading the
// request, as [http.ResponseController.SetReadDeadline] sets it.
func (w *statusWriter) SetReadDeadline(deadline time.Time) error {
	if w.body != nil {
		w.body.waitUntil(deadline)
	}
	if w.stream != nil {
		w.stream.waitUntil(deadline)
	}

	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(deadline)
}

// EnableFullDuplex lets a standard handler read the request's body while it
// writes the response, as [http.ResponseController.EnableFullDuplex] does.
func (w *statusWriter) EnableFullDuplex() error {
	if err := http.NewResponseController(w.ResponseWriter).EnableFullDuplex(); err != nil {
		return err
	}
	w.duplex = true
	w.reads = true

	return nil
}

// sent notes a write to the connection that failed.
func (w *statusWriter) sent(err error) {
	if _, ok := errors.AsType[*net.OpError](err); ok {
		w.left = true
	}
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	// An informational response, such as 103 Early Hints, isn't the answer.
	if status >= 200 {
		w.begin()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.begin()
	n, err := w.ResponseWriter.Write(p)
	w.sent(err)

	return n, err
}

// ReadFrom keeps the connection's fast path for sending a file.
func (w *statusWriter) ReadFrom(src io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.begin()
	n, err := io.Copy(w.ResponseWriter, src)
	w.sent(err)

	return n, err
}

// FlushError flushes the underlying writer and reports any write error, so
// [http.ResponseController.Flush] doesn't lose disconnect errors behind Flush.
func (w *statusWriter) FlushError() error {
	w.begin()
	w.settle()
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	w.sent(err)

	return err
}

// Flush supports handlers that ask the writer itself to flush.
func (w *statusWriter) Flush() {
	_ = w.FlushError()
}

// Unwrap lets [http.ResponseController] reach the connection, to hijack it
// or set its deadlines.
func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (k *Kernel) isHealthCheck(r *http.Request) bool {
	return k.Health != "" && r.URL.Path == k.Health && (r.Method == http.MethodGet || r.Method == http.MethodHead)
}

const healthy = `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>Application up</title>
<style>html{min-height:100%;background:linear-gradient(oklch(84.5% 0.143 164.978),#fff)}</style></head><body></body></html>`

// requestAlloc packs the per-request heap objects allocated by Kernel.request
// into one allocation. Pointer fields on state (cleanup, limits) continue to
// share identity across Within state copies.
type requestAlloc struct {
	req     Request
	state   state
	cleanup cleanup
	limits  Limits
	body    connBody
	written statusWriter
}

// request wraps a standard request in the state the pipeline shares.
func (k *Kernel) request(hr *http.Request, w http.ResponseWriter) (*Request, *statusWriter) {
	cfg := k.config()
	id := requestID(hr.Header)
	alloc := &requestAlloc{
		limits: Limits{
			Body:    2 << 20,
			Uploads: 16 << 20,
			Fields:  cfg.Server.MaxInputVars,
			Files:   cfg.Server.MaxFileUploads,
		},
		written: statusWriter{ResponseWriter: w},
	}
	hasBody := hr.Body != nil && hr.Body != http.NoBody
	var ctx context.Context
	var cancel context.CancelFunc
	if hasBody && hr.ProtoMajor == 1 {
		ctx, cancel = alloc.body.context(hr.Context())
	} else {
		ctx, cancel = context.WithCancel(hr.Context())
	}
	ctx = loghandler.WithRequestID(ctx, id)
	if vals := hr.Header["Cloud-Request-Id"]; len(vals) > 0 && isReasonableID(vals[0]) {
		ctx = cloud.WithRequestID(ctx, vals[0])
	}
	// The kernel copies the server's request once, then changes its own
	// copy in place.
	hrCopy := *hr
	hr = &hrCopy
	ip, secure := k.Proxies.apply(hr)
	k.trimTrailingSlashes(hr)
	root := scheme(secure) + "://" + hr.Host
	ctx = head.NewContext(ctx, k.Head, head.Page{Name: cfg.App.Name, Root: root, URL: hr.URL})
	setContext(hr, ctx)

	var cookies []*http.Cookie
	if len(hr.Header["Cookie"]) > 0 {
		cookies = hr.Cookies()
		for _, c := range cookies {
			c.Value = cookie.Unescape(c.Value)
		}
	}

	st := &alloc.state
	st.kernel = k
	st.id = id
	st.ip = ip
	st.secure = secure
	st.host = hr.Host
	st.root = root
	st.cancel = cancel
	st.cleanup = &alloc.cleanup
	st.limits = &alloc.limits
	st.pipeline = pipeline{cookies: cookies}

	if hasBody {
		// The request's context already refers to the body, so its fields
		// are set in place.
		body := &alloc.body
		body.body = hr.Body
		body.conn = http.NewResponseController(w)
		body.timeout = cfg.Server.BodyTimeout
		body.continues = strings.EqualFold(strings.TrimSpace(hr.Header.Get("Expect")), "100-continue")
		body.stream = hr.ProtoMajor > 1
		body.left = hr.ContentLength
		// A server that bounds reading the whole request keeps that bound.
		if server, ok := hr.Context().Value(http.ServerContextKey).(*http.Server); ok && server.ReadTimeout > 0 {
			alloc.body.until = time.Now().Add(server.ReadTimeout)
		}
		if hr.ProtoMajor == 1 {
			alloc.written.body = &alloc.body
		} else {
			alloc.written.stream = &alloc.body
		}
		hr.Body = &alloc.body
		hr.Body = newLimitedBody(hr, st.limits)
	}

	r := &alloc.req
	r.Request = hr
	r.state = st
	if k.Scope != nil {
		setContext(hr, k.Scope(r))
	} else {
		setContext(hr, scope.With(r.Context(), kernelScope{k: k, request: r}))
	}

	return r, &alloc.written
}

// setContext points hr, a request the kernel owns, at ctx. Unlike
// WithContext, it doesn't copy hr to the heap.
func setContext(hr *http.Request, ctx context.Context) {
	*hr = *hr.WithContext(ctx)
}

// trimTrailingSlashes routes /users/ as /users, so routing and everything
// after it sees the path without the slash. A directory of static files
// keeps its slash: the file server redirects /docs to /docs/ to serve its
// index.html, so trimming it would loop.
//
// The slashes are trimmed from the path as it was sent, so an encoded slash
// that ends a parameter, as in /users/a%2F, stays part of its value.
func (k *Kernel) trimTrailingSlashes(hr *http.Request) {
	escaped := hr.URL.EscapedPath()
	if len(escaped) <= 1 || !strings.HasSuffix(escaped, "/") {
		return
	}

	path := hr.URL.Path
	if k.Public != "" && !strings.Contains(path, "..") {
		if info, err := os.Stat(filepath.Join(k.Public, filepath.FromSlash(path))); err == nil && info.IsDir() {
			return
		}
	}

	trimmed := *hr.URL
	trimmed.RawPath = cmp.Or(strings.TrimRight(escaped, "/"), "/")
	trimmed.Path, _ = url.PathUnescape(trimmed.RawPath)
	hr.URL = &trimmed
}

// RequestIDHeader is the HTTP header used to read an incoming request ID and
// return the active request ID on responses.
const RequestIDHeader = "X-Request-Id"

// RequestID returns the request ID carried by ctx, or "" if ctx is not
// associated with an HTTP request.
func RequestID(ctx context.Context) string {
	return loghandler.RequestID(ctx)
}

// requestID keeps the ID a load balancer gave the request, so one ID follows
// it through every service, and makes a new one otherwise.
func requestID(header http.Header) string {
	if vals := header[RequestIDHeader]; len(vals) > 0 && isReasonableID(vals[0]) {
		return vals[0]
	}

	var id [16]byte
	rand.Read(id[:])
	var dst [32]byte
	hex.Encode(dst[:], id[:])

	return string(dst[:])
}

// isReasonableID reports whether a client's ID is safe to log. An ID with
// spaces or line breaks could forge a log line.
func isReasonableID(id string) bool {
	if len(id) < 1 || len(id) > 128 {
		return false
	}
	for _, char := range []byte(id) {
		if !isAlphanumeric(char) && !strings.ContainsRune("-_.:", rune(char)) {
			return false
		}
	}

	return true
}

type captureKey struct{}

type capture struct {
	into         *Captured
	plainCookies []string
}

// Captured holds request and error state recorded by [Kernel.ServeHTTP] for a
// request tagged with [Capture].
type Captured struct {
	// Request is the [*Request] observed by the application, including its
	// matched route and session.
	Request *Request
	// Cause is the error that produced the response, or nil.
	Cause error
	// Reported holds all errors reported during the request, in order.
	Reported []error

	mu sync.Mutex
	// answered stops what a handler past its deadline does from changing
	// the record once the kernel has returned.
	answered bool
}

// record changes the record, unless the kernel has answered.
func (c *Captured) record(change func()) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.answered {
		change()
	}
}

// Capture returns a shallow copy of hr that instructs [Kernel.ServeHTTP] to
// populate into with the processed [*Request], error cause, and reported
// errors for test assertions. Cookie names listed in plainCookies bypass
// decryption in [go.laravel.com/middleware.EncryptCookies].
func Capture(hr *http.Request, into *Captured, plainCookies ...string) *http.Request {
	return hr.WithContext(context.WithValue(hr.Context(), captureKey{}, capture{into, plainCookies}))
}
