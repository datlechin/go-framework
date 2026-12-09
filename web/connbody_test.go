package web_test

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/web"
)

// dial starts a server for handler, whose request bodies may pause for
// timeout, and opens a connection to it.
func dial(t *testing.T, timeout time.Duration, handler web.Handler) (net.Conn, *bufio.Reader) {
	t.Helper()
	k, _ := kernel(handler)
	k.Config = config.Default()
	k.Config.Server.BodyTimeout = timeout
	server := httptest.NewServer(k)
	t.Cleanup(server.Close)
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	return conn, bufio.NewReader(conn)
}

// answer reads the response on conn within wait and returns its status and
// body, or fails the test.
func answer(t *testing.T, conn net.Conn, reader *bufio.Reader, wait time.Duration) (int, string) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(wait))
	res, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("no response within %s: %v", wait, err)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("reading the response body: %v", err)
	}

	return res.StatusCode, string(body)
}

// closed reports whether the server closes conn within wait.
func closed(conn net.Conn, reader *bufio.Reader, wait time.Duration) bool {
	conn.SetReadDeadline(time.Now().Add(wait))
	_, err := reader.ReadByte()

	return errors.Is(err, io.EOF)
}

func TestAResponseDoesntWaitForABodyThatNeverArrives(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, func(r *web.Request) *web.Response { return web.Text("ok") })

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "ok" {
		t.Errorf("got %d %q, want 200 \"ok\"", status, body)
	}
	if !closed(conn, reader, 5*time.Second) {
		t.Error("the connection stayed open with the body still owed")
	}
}

func TestABodyThatStopsArrivingTimesOut(t *testing.T) {
	defer web.ShortenBodyDrain(time.Minute)()
	conn, reader := dial(t, 200*time.Millisecond, func(r *web.Request) *web.Response {
		if _, err := r.JSON[map[string]any](); err != nil {
			return web.Fail(err)
		}

		return web.Text("read")
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 10\r\n\r\n{\"a\"")
	started := time.Now()
	status, _ := answer(t, conn, reader, 5*time.Second)

	if status != http.StatusRequestTimeout {
		t.Errorf("got %d, want 408", status)
	}
	if waited := time.Since(started); waited > 2*time.Second {
		t.Errorf("answered after %s, want about 200ms", waited)
	}
	if !closed(conn, reader, 5*time.Second) {
		t.Error("the connection stayed open with the body still owed")
	}
}

func TestAHandlerReadingTheBodyItselfFailsWith408WhenItStopsArriving(t *testing.T) {
	defer web.ShortenBodyDrain(time.Minute)()
	var failed error
	conn, reader := dial(t, 200*time.Millisecond, func(r *web.Request) *web.Response {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			failed = err

			return web.Fail(err)
		}

		return web.Text("read")
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/octet-stream\r\nContent-Length: 10\r\n\r\nabc")
	status, _ := answer(t, conn, reader, 5*time.Second)

	if status != http.StatusRequestTimeout {
		t.Errorf("got %d, want 408", status)
	}
	if !errors.Is(failed, os.ErrDeadlineExceeded) {
		t.Errorf("the read failed with %v, which no longer matches os.ErrDeadlineExceeded", failed)
	}
}

func TestAZeroBodyTimeoutLeavesTheBodyToTheRoutesTimeout(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	read := func(r *web.Request) *web.Response {
		if _, err := r.JSON[map[string]any](); err != nil {
			return web.Fail(err)
		}

		return web.Text("read")
	}
	conn, reader := dial(t, 0, web.Handler(read).Within(300*time.Millisecond, errors.New("too slow")))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 10\r\n\r\n{\"a\"")

	if status, _ := answer(t, conn, reader, 5*time.Second); status != http.StatusServiceUnavailable {
		t.Errorf("got %d, want 503 from the route's timeout rather than 408", status)
	}
}

func TestPeekingWaitsForTheBodyOnlySoLongInAll(t *testing.T) {
	defer web.ShortenBodyDrain(time.Minute)()
	peeked := make(chan error, 1)
	conn, reader := dial(t, 300*time.Millisecond, func(r *web.Request) *web.Response {
		_, err := r.PeekBody(1000)
		peeked <- err

		return web.Text("ok")
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1000\r\n\r\n")
	// One byte every 50ms never lets a single read wait 300ms.
	go func() {
		for range 1000 {
			if _, err := conn.Write([]byte("a")); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()

	select {
	case err := <-peeked:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("peeking returned %v, want a deadline error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("peeking a trickling body didn't stop")
	}
	if status, _ := answer(t, conn, reader, 5*time.Second); status != http.StatusOK {
		t.Errorf("got %d, want 200", status)
	}
}

func TestAHandlerPastItsTimeoutWhileReadingTheBodyIsAnswered(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	read := func(r *web.Request) *web.Response {
		if _, err := r.JSON[map[string]any](); err != nil {
			return web.Fail(err)
		}

		return web.Text("read")
	}
	conn, reader := dial(t, time.Minute, web.Handler(read).Within(200*time.Millisecond, errors.New("too slow")))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 10\r\n\r\n")

	if status, _ := answer(t, conn, reader, 5*time.Second); status != http.StatusServiceUnavailable {
		t.Errorf("got %d, want 503", status)
	}
}

func TestAClientWaitingToSendItsBodyIsAnsweredAtOnce(t *testing.T) {
	defer web.ShortenBodyDrain(time.Minute)()
	conn, reader := dial(t, time.Minute, func(r *web.Request) *web.Response { return web.Text("ok") })

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nExpect: 100-continue\r\nContent-Length: 10\r\n\r\n")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "ok" {
		t.Errorf("got %d %q, want 200 \"ok\" without a 100 Continue", status, body)
	}
}

func TestABodyThatArrivesKeepsTheConnectionAndTheContext(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, 100*time.Millisecond, func(r *web.Request) *web.Response {
		if strings.HasSuffix(r.URL.Path, "/read") {
			if _, err := r.JSON[map[string]any](); err != nil {
				return web.Fail(err)
			}
		}
		// Longer than a read may wait, to show no deadline is left behind.
		time.Sleep(300 * time.Millisecond)
		if err := r.Context().Err(); err != nil {
			return web.Text("canceled: " + err.Error())
		}

		return web.Text("ok")
	})

	for _, path := range []string{"/read", "/ignore", "/read"} {
		io.WriteString(conn, "POST "+path+" HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 8\r\n\r\n{\"a\":1}\n")

		if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "ok" {
			t.Errorf("POST %s got %d %q on a reused connection, want 200 \"ok\"", path, status, body)
		}
	}
}

// fullDuplex is a standard handler that answers before it reads the body, and
// reads it only when read is set.
func fullDuplex(read bool) web.Handler {
	return web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn := http.NewResponseController(w)
		if err := conn.EnableFullDuplex(); err != nil {
			io.WriteString(w, "full duplex: "+err.Error()+"\n")

			return
		}
		io.WriteString(w, "ready\n")
		conn.Flush()
		if !read {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			io.WriteString(w, "failed: "+err.Error()+"\n")

			return
		}
		io.WriteString(w, "got "+string(body)+"\n")
	}))
}

func TestAFullDuplexHandlerReadsTheBodyAfterItsResponseBegins(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, fullDuplex(true))
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\n")
	res, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(res.Body)
	if line, _ := lines.ReadString('\n'); line != "ready\n" {
		t.Fatalf("got %q before sending the body, want \"ready\\n\"", line)
	}
	// Only once the response is under way does the client send its body.
	io.WriteString(conn, "hello")

	if line, _ := lines.ReadString('\n'); line != "got hello\n" {
		t.Errorf("got %q, want \"got hello\\n\"", line)
	}
}

func TestAFullDuplexHandlerThatLeavesTheBodyUnreadIsStillAnswered(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, fullDuplex(false))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "ready\n" {
		t.Errorf("got %d %q, want 200 \"ready\\n\"", status, body)
	}
	if !closed(conn, reader, 5*time.Second) {
		t.Error("the connection stayed open with the body still owed")
	}
}

func TestASlowButSteadyBodyIsReadInFull(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, 200*time.Millisecond, func(r *web.Request) *web.Response {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return web.Fail(err)
		}

		return web.Text("got " + string(body))
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 20\r\n\r\n")
	// A byte every 50ms takes a second in all, five times the timeout, but
	// never pauses for long.
	for range 20 {
		io.WriteString(conn, "a")
		time.Sleep(50 * time.Millisecond)
	}

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "got "+strings.Repeat("a", 20) {
		t.Errorf("got %d %q, want 200 with the whole body", status, body)
	}
}

func TestAnEarlyHintLeavesTheBodyReadable(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</app.css>; rel=preload; as=style")
		w.WriteHeader(http.StatusEarlyHints)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			io.WriteString(w, "failed: "+err.Error())

			return
		}
		io.WriteString(w, "got "+string(body))
	})))
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\n")
	hint, err := http.ReadResponse(reader, nil)
	if err != nil || hint.StatusCode != http.StatusEarlyHints {
		t.Fatalf("got %v %v, want a 103 before sending the body", hint, err)
	}
	// Only once the hint arrives does the client send its body.
	io.WriteString(conn, "hello")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "got hello" {
		t.Errorf("got %d %q, want 200 \"got hello\"", status, body)
	}
}

func TestAStandardHandlerReadsTheBodyAfterItsResponseBegins(t *testing.T) {
	for name, begin := range map[string]func(http.ResponseWriter){
		"status": func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) },
		"write":  func(w http.ResponseWriter) { io.WriteString(w, "got ") },
	} {
		t.Run(name, func(t *testing.T) {
			conn, reader := dial(t, time.Minute, web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				begin(w)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("reading the body: %v", err)
				}
				w.Write(body)
			})))

			io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\n")
			time.Sleep(50 * time.Millisecond)
			io.WriteString(conn, "hello")

			if _, body := answer(t, conn, reader, 5*time.Second); !strings.HasSuffix(body, "hello") {
				t.Errorf("got %q, want the body \"hello\"", body)
			}
		})
	}
}

func TestAStandardHandlerThatWritesFirstDoesntWaitForABodyThatNeverArrives(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
		http.NewResponseController(w).Flush()
	})))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "ok" {
		t.Errorf("got %d %q, want 200 \"ok\"", status, body)
	}
}

func TestAHijackedConnectionKeepsItsBody(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacked, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		// The handler returns, and the connection lives on.
		go func() {
			defer hijacked.Close()
			body := make([]byte, 5)
			io.ReadFull(rw, body)
			rw.WriteString("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n" + string(body))
			rw.Flush()
		}()
	})))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\n")
	// Longer than the server waits for an unread body.
	time.Sleep(300 * time.Millisecond)
	io.WriteString(conn, "hello")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "hello" {
		t.Errorf("got %d %q, want 200 \"hello\"", status, body)
	}
}

func TestAStreamedResponseKeepsItsContextWhileAnUnreadBodyArrives(t *testing.T) {
	defer web.ShortenBodyDrain(50 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, func(r *web.Request) *web.Response {
		return web.Stream(func(w io.Writer) error {
			for i := range 3 {
				// Longer than the server waits for an unread body.
				time.Sleep(100 * time.Millisecond)
				if r.Context().Err() != nil {
					return nil
				}
				fmt.Fprint(w, i)
			}

			return nil
		})
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: text/plain\r\nContent-Length: 10\r\n\r\nhello")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "012" {
		t.Errorf("got %d %q, want 200 \"012\"", status, body)
	}
}

func TestAStreamedResponseNoticesItsClientLeavingWithTheBodyUnread(t *testing.T) {
	noticed := make(chan bool, 1)
	conn, reader := dial(t, time.Minute, func(r *web.Request) *web.Response {
		return web.Stream(func(w io.Writer) error {
			io.WriteString(w, "started")
			select {
			case <-r.Context().Done():
				noticed <- true
			case <-time.After(3 * time.Second):
				noticed <- false
			}

			return nil
		})
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 3\r\n\r\na=1")
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := http.ReadResponse(reader, nil); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	if !<-noticed {
		t.Error("the stream kept running after its client left")
	}
}

func TestAStandardHandlerThatPanicsDoesntWaitForABodyThatNeverArrives(t *testing.T) {
	conn, reader := dial(t, time.Minute, web.WrapHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n")

	if !closed(conn, reader, 5*time.Second) {
		t.Error("the connection stayed open for a body that never arrives")
	}
}

func TestAStreamedResponseReadsALongBodyAfterItBegins(t *testing.T) {
	conn, reader := dial(t, time.Minute, func(r *web.Request) *web.Response {
		return web.Stream(func(w io.Writer) error {
			io.WriteString(w, "read ")
			n, err := io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, n, " ", err)

			return nil
		})
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: text/plain\r\nContent-Length: 307200\r\n\r\n"+strings.Repeat("x", 307200))

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "read 307200 <nil>" {
		t.Errorf("got %d %q, want 200 \"read 307200 <nil>\"", status, body)
	}
}

func TestAStreamedResponseDoesntWaitForALongBodyThatNeverArrives(t *testing.T) {
	conn, reader := dial(t, time.Minute, func(*web.Request) *web.Response {
		return web.Stream(func(w io.Writer) error {
			_, err := io.WriteString(w, "streamed")

			return err
		})
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: text/plain\r\nContent-Length: 307200\r\n\r\n")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "streamed" {
		t.Fatalf("got %d %q, want 200 \"streamed\"", status, body)
	}
	if !closed(conn, reader, 5*time.Second) {
		t.Error("the connection stayed open for a body that never arrives")
	}
}

func TestAStandardHandlerThatAnswersLateKeepsItsContext(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		// Longer than the server waits for an unread body.
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "sent ")
		http.NewResponseController(w).Flush()
		time.Sleep(100 * time.Millisecond)
		fmt.Fprint(w, r.Context().Err())
	})))

	// More than the server has read along with the request's head.
	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 65536\r\n\r\n"+strings.Repeat("x", 65536))

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusAccepted || body != "sent <nil>" {
		t.Errorf("got %d %q, want 202 \"sent <nil>\"", status, body)
	}
}

func TestClosingABodyThatNeverArrivesDoesntWait(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	conn, reader := dial(t, time.Minute, func(r *web.Request) *web.Response {
		r.Body.Close()

		return web.Text("ok")
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "ok" {
		t.Errorf("got %d %q, want 200 \"ok\"", status, body)
	}
}

func TestAHandlersOwnReadDeadlineIsKept(t *testing.T) {
	for name, timeout := range map[string]time.Duration{"with a body timeout": time.Minute, "without": 0} {
		t.Run(name, func(t *testing.T) {
			conn, reader := dial(t, timeout, web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.NewResponseController(w).SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				_, err := io.ReadAll(r.Body)
				fmt.Fprint(w, errors.Is(err, os.ErrDeadlineExceeded))
			})))

			io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n")

			if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "true" {
				t.Errorf("got %d %q, want the read to end at the handler's deadline", status, body)
			}
		})
	}
}

func TestAServersReadTimeoutStillBoundsTheBody(t *testing.T) {
	failed := make(chan bool, 1)
	k, _ := kernel(func(r *web.Request) *web.Response {
		_, err := io.ReadAll(r.Body)
		failed <- err != nil

		return web.Text("done")
	})
	k.Config = config.Default()
	server := httptest.NewUnstartedServer(k)
	server.Config.ReadTimeout = 300 * time.Millisecond
	server.Start()
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 20\r\n\r\n")
	// Steady, so only the server's bound on the whole request ends the read.
	go func() {
		for range 20 {
			io.WriteString(conn, "a")
			time.Sleep(100 * time.Millisecond)
		}
	}()

	select {
	case failed := <-failed:
		if !failed {
			t.Error("the body was read in full, past the server's ReadTimeout")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never finished reading")
	}
}

func TestAWriterWithoutDeadlinesLeavesAnUnreadBodyAlone(t *testing.T) {
	k, _ := kernel(func(r *web.Request) *web.Response { return web.Text("ok") })
	body, client := io.Pipe()
	defer client.Close()
	recorded := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		k.ServeHTTP(recorded, httptest.NewRequest(http.MethodPost, "/", body))
		close(done)
	}()

	select {
	case <-done:
		if recorded.Code != http.StatusOK || recorded.Body.String() != "ok" {
			t.Errorf("got %d %q, want 200 \"ok\"", recorded.Code, recorded.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Error("the kernel waited for a body its handler never read")
	}
}

func TestAnUnreadBodyEndingWithTheLastByteReadKeepsTheContext(t *testing.T) {
	conn, reader := dial(t, time.Minute, func(r *web.Request) *web.Response {
		// Long enough for a deadline left on the connection to fire.
		time.Sleep(200 * time.Millisecond)

		return web.Text(fmt.Sprint(r.Context().Err()))
	})

	// One byte more than the server reads of an unread body.
	size := 256<<10 + 1
	go io.WriteString(conn, fmt.Sprintf("POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", size)+strings.Repeat("x", size))
	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "<nil>" {
		t.Fatalf("got %d %q, want 200 \"<nil>\"", status, body)
	}
	io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")

	if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "<nil>" {
		t.Errorf("got %d with context error %q on the next request, want 200 and none", status, body)
	}
}

func TestARefusedUploadIsLoggedWithItsStatus(t *testing.T) {
	defer web.ShortenBodyDrain(100 * time.Millisecond)()
	k, logs := kernel(func(r *web.Request) *web.Response {
		return web.Fail(&web.Error{Status: http.StatusUnauthorized})
	})
	k.Config = config.Default()
	server := httptest.NewServer(k)
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)

	// The client has sent only the start of its upload.
	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1048576\r\n\r\n"+strings.Repeat("x", 1000))

	if status, _ := answer(t, conn, reader, 5*time.Second); status != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", status)
	}
	if !closed(conn, reader, 5*time.Second) {
		t.Error("the connection stayed open with the body still owed")
	}
	server.Close()
	if !strings.Contains(logs.String(), "POST / 401") {
		t.Errorf("want the request logged as 401, got:\n%s", logs.String())
	}
}

func TestAStandardHandlerAnsweringAClientWaitingToSendItsBodyDoesntHoldTheConnection(t *testing.T) {
	conn, reader := dial(t, time.Minute, web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		io.ReadAll(r.Body)
	})))

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nExpect: 100-continue\r\nContent-Length: 10\r\n\r\n")

	if status, _ := answer(t, conn, reader, 5*time.Second); status != http.StatusCreated {
		t.Errorf("got %d, want 201", status)
	}
	if !closed(conn, reader, 5*time.Second) {
		t.Error("the connection stayed open with the body still owed")
	}
}

func TestAnUnreadBodyTooLongToWaitForKeepsTheHandlersContext(t *testing.T) {
	for name, handler := range map[string]web.Handler{
		"stream": func(r *web.Request) *web.Response {
			return web.Stream(func(w io.Writer) error {
				io.WriteString(w, "started ")
				time.Sleep(100 * time.Millisecond)
				_, err := fmt.Fprint(w, r.Context().Err())

				return err
			})
		},
		"closed": func(r *web.Request) *web.Response {
			r.Body.Close()
			time.Sleep(100 * time.Millisecond)

			return web.Text("started " + fmt.Sprint(r.Context().Err()))
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn, reader := dial(t, time.Minute, handler)

			// More than the server reads of an unread body, all of it sent.
			go io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 300000\r\n\r\n"+strings.Repeat("x", 300000))

			if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "started <nil>" {
				t.Errorf("got %d %q, want 200 \"started <nil>\"", status, body)
			}
		})
	}
}

// serveHTTP2 starts a TLS server speaking HTTP/2 for handler, whose request
// bodies may pause for timeout, and returns a client for it.
func serveHTTP2(t *testing.T, timeout time.Duration, handler web.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	k, _ := kernel(handler)
	k.Config = config.Default()
	k.Config.Server.BodyTimeout = timeout
	server := httptest.NewUnstartedServer(k)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	return server, server.Client()
}

// post sends body to server over HTTP/2 and returns the response's status and
// body, or fails the test.
func post(t *testing.T, server *httptest.Server, client *http.Client, body io.Reader) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, server.URL, body)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.ProtoMajor != 2 {
		t.Fatalf("got %s, want HTTP/2", res.Proto)
	}
	got, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("reading the response body: %v", err)
	}

	return res.StatusCode, string(got)
}

func TestAnHTTP2HandlerBusyBetweenReadsGetsABodyThatKeepsArriving(t *testing.T) {
	server, client := serveHTTP2(t, 300*time.Millisecond, func(r *web.Request) *web.Response {
		first := make([]byte, 5)
		if _, err := io.ReadFull(r.Body, first); err != nil {
			return web.Fail(err)
		}
		time.Sleep(500 * time.Millisecond)
		rest, err := io.ReadAll(r.Body)
		if err != nil {
			return web.Fail(err)
		}

		return web.Text(string(first) + string(rest))
	})
	body, sender := io.Pipe()
	go func() {
		for _, part := range []string{"aaaaa", "bbbbb", "ccccc"} {
			io.WriteString(sender, part)
			time.Sleep(200 * time.Millisecond)
		}
		sender.Close()
	}()

	if status, got := post(t, server, client, body); status != http.StatusOK || got != "aaaaabbbbbccccc" {
		t.Errorf("got %d %q, want 200 \"aaaaabbbbbccccc\"", status, got)
	}
}

func TestAnHTTP2BodyThatStopsArrivingTimesOut(t *testing.T) {
	server, client := serveHTTP2(t, 200*time.Millisecond, func(r *web.Request) *web.Response {
		if _, err := r.JSON[map[string]any](); err != nil {
			return web.Fail(err)
		}

		return web.Text("read")
	})
	body, sender := io.Pipe()
	t.Cleanup(func() { sender.Close() })
	go io.WriteString(sender, `{"a"`)
	started := time.Now()

	if status, _ := post(t, server, client, body); status != http.StatusRequestTimeout {
		t.Errorf("got %d, want 408", status)
	}
	if waited := time.Since(started); waited > 2*time.Second {
		t.Errorf("answered after %s, want about 200ms", waited)
	}
}

func TestHTTP2PeekingWaitsForTheBodyOnlySoLongInAll(t *testing.T) {
	server, client := serveHTTP2(t, 250*time.Millisecond, func(r *web.Request) *web.Response {
		if _, err := r.PeekBody(1000); err != nil {
			return web.Fail(err)
		}

		return web.Text("ok")
	})
	body, sender := io.Pipe()
	t.Cleanup(func() { sender.Close() })
	go func() {
		for range 1000 {
			if _, err := io.WriteString(sender, "a"); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	started := time.Now()

	if status, _ := post(t, server, client, body); status != http.StatusRequestTimeout {
		t.Errorf("got %d, want 408", status)
	}
	if waited := time.Since(started); waited > 2*time.Second {
		t.Errorf("answered after %s, want about 250ms", waited)
	}
}

func TestClosingAnHTTP2BodyStillArrivingDoesntWait(t *testing.T) {
	var took time.Duration
	server, client := serveHTTP2(t, time.Minute, func(r *web.Request) *web.Response {
		started := time.Now()
		r.Body.Close()
		took = time.Since(started)

		return web.Text("ok")
	})
	body, sender := io.Pipe()
	t.Cleanup(func() { sender.Close() })
	go io.WriteString(sender, "a")

	if status, got := post(t, server, client, body); status != http.StatusOK || got != "ok" {
		t.Errorf("got %d %q, want 200 \"ok\"", status, got)
	}
	if took > 100*time.Millisecond {
		t.Errorf("closing the body took %s, want no wait", took)
	}
}

func TestABodyThatStopsArrivingKeepsTheContext(t *testing.T) {
	after := make(chan error, 1)
	conn, reader := dial(t, 200*time.Millisecond, func(r *web.Request) *web.Response {
		_, err := r.JSON[map[string]any]()
		// Long enough for the server's context, which the read ended, to
		// reach the request's.
		time.Sleep(100 * time.Millisecond)
		after <- r.Context().Err()

		return web.Fail(err)
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 10\r\n\r\n{\"a\"")

	if status, _ := answer(t, conn, reader, 5*time.Second); status != http.StatusRequestTimeout {
		t.Errorf("got %d, want 408", status)
	}
	if err := <-after; err != nil {
		t.Errorf("the context ended with %v, want it live for the work after the read", err)
	}
}

func TestAClientLeavingPartWayThroughItsBodyEndsTheContext(t *testing.T) {
	ended := make(chan bool, 1)
	conn, _ := dial(t, time.Minute, func(r *web.Request) *web.Response {
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			ended <- true
		case <-time.After(3 * time.Second):
			ended <- false
		}

		return web.Text("read")
	})

	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 10\r\n\r\n{\"a\"")
	time.Sleep(100 * time.Millisecond)
	conn.Close()

	if !<-ended {
		t.Error("the context stayed live after the client left")
	}
}

func TestARefusedUploadTooLongToReadIsAnsweredAtOnce(t *testing.T) {
	conn, reader := dial(t, time.Minute, func(r *web.Request) *web.Response {
		return web.Fail(&web.Error{Status: http.StatusUnauthorized})
	})

	// The client has sent only the start of its upload.
	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1048576\r\n\r\n"+strings.Repeat("x", 1000))
	started := time.Now()

	if status, _ := answer(t, conn, reader, 5*time.Second); status != http.StatusUnauthorized {
		t.Errorf("got %d, want 401", status)
	}
	if waited := time.Since(started); waited > 500*time.Millisecond {
		t.Errorf("answered after %s, want no wait for a body too long to read", waited)
	}
	if !closed(conn, reader, 5*time.Second) {
		t.Error("the connection stayed open with the body still owed")
	}
}

func TestAWriterWithoutDeadlinesIsntToldToCloseTheConnection(t *testing.T) {
	k, _ := kernel(func(r *web.Request) *web.Response { return web.Text("ok") })
	recorded := httptest.NewRecorder()

	k.ServeHTTP(recorded, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("a=1")))

	if got := recorded.Header().Get("Connection"); got != "" {
		t.Errorf("got Connection: %s, want none", got)
	}
}

func TestAStreamedResponseKeepsTheConnectionWhenItsUnreadBodyArrived(t *testing.T) {
	conn, reader := dial(t, time.Minute, func(*web.Request) *web.Response {
		return web.Stream(func(w io.Writer) error {
			_, err := io.WriteString(w, "streamed")

			return err
		})
	})

	for range 2 {
		io.WriteString(conn, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 3\r\n\r\na=1")

		if status, body := answer(t, conn, reader, 5*time.Second); status != http.StatusOK || body != "streamed" {
			t.Fatalf("got %d %q, want 200 \"streamed\"", status, body)
		}
	}
}

func TestAnHTTP2HandlerPastItsTimeoutWhileReadingTheBodyLeavesTheServerRunning(t *testing.T) {
	read := web.Handler(func(r *web.Request) *web.Response {
		io.Copy(io.Discard, r.Body)

		return web.Text("read")
	})

	// The route's timeout answers just as the body's read gives up, so some
	// reads give up after their request is done.
	for extra := time.Duration(0); extra <= 400*time.Microsecond; extra += 20 * time.Microsecond {
		server, client := serveHTTP2(t, 50*time.Millisecond+extra, read.Within(50*time.Millisecond, errors.New("too slow")))
		var requests sync.WaitGroup
		for range 100 {
			requests.Go(func() {
				body, sender := io.Pipe()
				defer sender.Close()
				go io.WriteString(sender, "x")
				req, err := http.NewRequest(http.MethodPost, server.URL, body)
				if err != nil {
					t.Error(err)

					return
				}
				res, err := client.Do(req)
				if err != nil {
					t.Error(err)

					return
				}
				res.Body.Close()
			})
		}
		requests.Wait()
	}
}
