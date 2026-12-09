package middleware_test

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

func methods(route *routing.Router) {
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		route.Match([]string{method}, "/photos", func(r *web.Request) *web.Response {
			var body struct {
				Title string `json:"title"`
			}
			if err := r.BindInto(&body); err != nil {
				return web.Fail(err)
			}

			return web.Text(r.Method + " " + body.Title)
		})
	}
}

func TestFormsReachOtherMethods(t *testing.T) {
	client := serve(t, settings(), methods, middleware.SpoofMethods{})

	client.Post("/photos", url.Values{"title": {"Sunset"}}).AssertSee("POST Sunset")
	client.Post("/photos", url.Values{"_method": {"put"}, "title": {"Sunset"}}).AssertSee("PUT Sunset")
	client.Post("/photos", url.Values{"_method": {"PATCH"}}).AssertSee("PATCH")
	client.Post("/photos", url.Values{"_method": {"GET"}}).AssertSee("POST")
	client.Post("/photos", url.Values{"_method": {"TRACE"}}).AssertSee("POST")
	client.Post("/photos?_method=DELETE", nil).AssertSee("DELETE")
	client.Post("/photos?_method=DELETE", url.Values{"_method": {"PUT"}}).AssertSee("PUT")

	client.Upload("/photos", url.Values{"_method": {"DELETE"}, "title": {"Sunset"}}, webtest.File{
		Field: "photo", Name: "sunset.jpg", Content: []byte("jpeg"),
	}).AssertSee("DELETE Sunset")
}

func TestTheOverrideHeaderDecidesAlone(t *testing.T) {
	client := serve(t, settings(), methods, middleware.SpoofMethods{})

	client.WithHeader("X-HTTP-Method-Override", "DELETE").Post("/photos", nil).AssertSee("DELETE")
	client.WithHeader("X-HTTP-Method-Override", "GET").Post("/photos", url.Values{"_method": {"PUT"}}).AssertSee("POST")
}

func TestOnlyPostedFormsAreSpoofed(t *testing.T) {
	client := serve(t, settings(), methods, middleware.SpoofMethods{})

	client.Get("/photos?_method=DELETE").AssertSee("GET")
	client.PostJSON("/photos", map[string]string{"_method": "DELETE"}).AssertSee("POST")
}

func TestAMethodFieldBeyondTheStartOfTheBodyIsNotSeen(t *testing.T) {
	client := serve(t, settings(), methods, middleware.SpoofMethods{})
	title := strings.Repeat("a", 64<<10)

	form := httptest.NewRequest(http.MethodPost, "/photos", strings.NewReader("title="+title+"&_method=PUT"))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res := client.Do(form)
	if res.Body != "POST "+title {
		t.Errorf("the request was answered with %.20q of %d bytes, want POST and the whole title", res.Body, len(res.Body))
	}
}

func TestTheBodyIsStillReadUnderTheRoutesLimits(t *testing.T) {
	client := serve(t, settings(), func(route *routing.Router) {
		route.Put("/photos", text("stored")).Limits(web.Limits{Body: 16})
	}, middleware.SpoofMethods{})

	client.Post("/photos", url.Values{"_method": {"PUT"}}).AssertOK()
	client.Post("/photos", url.Values{"_method": {"PUT"}, "title": {"A long title"}}).AssertStatus(http.StatusRequestEntityTooLarge)
}

func TestPeekedBytesCountAgainstLoweredRouteLimits(t *testing.T) {
	t.Run("multipart upload limit on spoofed PUT", func(t *testing.T) {
		client := serve(t, settings(), func(route *routing.Router) {
			route.Put("/uploads", text("stored")).Limits(web.Limits{Uploads: 1024})
		}, middleware.SpoofMethods{}).WithHeader("Accept", "application/json")

		client.Upload("/uploads", url.Values{"_method": {"PUT"}}, webtest.File{
			Field: "photo", Name: "small.bin", Content: bytes.Repeat([]byte("a"), 256),
		}).AssertOK()
		client.Upload("/uploads", url.Values{"_method": {"PUT"}}, webtest.File{
			Field: "photo", Name: "large.bin", Content: bytes.Repeat([]byte("a"), 2048),
		}).AssertStatus(http.StatusRequestEntityTooLarge).
			AssertJSON(map[string]any{"message": "The POST data is too large."})
	})

	t.Run("multipart upload limit on unspoofed POST", func(t *testing.T) {
		client := serve(t, settings(), func(route *routing.Router) {
			route.Post("/uploads", text("stored")).Limits(web.Limits{Uploads: 1024})
		}, middleware.SpoofMethods{}).WithHeader("Accept", "application/json")

		client.Upload("/uploads", nil, webtest.File{
			Field: "photo", Name: "large.bin", Content: bytes.Repeat([]byte("a"), 2048),
		}).AssertStatus(http.StatusRequestEntityTooLarge).
			AssertJSON(map[string]any{"message": "The POST data is too large."})
	})

	t.Run("multipart upload exact byte boundary", func(t *testing.T) {
		const boundary = "testboundary"
		body := "--" + boundary + "\r\n" +
			"Content-Disposition: form-data; name=\"_method\"\r\n\r\n" +
			"PUT\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Disposition: form-data; name=\"photo\"; filename=\"a.bin\"\r\n" +
			"Content-Type: application/octet-stream\r\n\r\n" +
			strings.Repeat("x", 128) + "\r\n" +
			"--" + boundary + "--\r\n"
		exact := int64(len(body))

		client := serve(t, settings(), func(route *routing.Router) {
			route.Put("/exact", text("stored")).Limits(web.Limits{Uploads: exact})
			route.Put("/under", text("stored")).Limits(web.Limits{Uploads: exact - 1})
			route.Put("/unlimited", text("stored")).Limits(web.Limits{Uploads: -1})
		}, middleware.SpoofMethods{})

		send := func(path string) *webtest.Response {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
			return client.Do(req)
		}

		send("/exact").AssertOK()
		send("/under").AssertStatus(http.StatusRequestEntityTooLarge)
		send("/unlimited").AssertOK()
	})

	t.Run("multipart upload larger than peek window does not double count", func(t *testing.T) {
		client := serve(t, settings(), func(route *routing.Router) {
			route.Put("/fits", text("stored")).Limits(web.Limits{Uploads: 80 << 10})
			route.Put("/too-big", text("stored")).Limits(web.Limits{Uploads: 70 << 10})
		}, middleware.SpoofMethods{})

		file := webtest.File{Field: "photo", Name: "big.bin", Content: bytes.Repeat([]byte("a"), 72<<10)}
		client.Upload("/fits", url.Values{"_method": {"PUT"}}, file).AssertOK()
		client.Upload("/too-big", url.Values{"_method": {"PUT"}}, file).AssertStatus(http.StatusRequestEntityTooLarge)
	})

	t.Run("multipart text field body limit", func(t *testing.T) {
		client := serve(t, settings(), func(route *routing.Router) {
			route.Put("/text", text("stored")).Limits(web.Limits{Body: 16})
		}, middleware.SpoofMethods{})

		client.Upload("/text", url.Values{"_method": {"PUT"}, "bio": {strings.Repeat("a", 32)}}).
			AssertStatus(http.StatusRequestEntityTooLarge)
	})

	t.Run("form and multipart field limits", func(t *testing.T) {
		client := serve(t, settings(), func(route *routing.Router) {
			route.Put("/fields", text("stored")).Limits(web.Limits{Fields: 2})
		}, middleware.SpoofMethods{})

		client.Post("/fields", url.Values{"_method": {"PUT"}, "a": {"1"}, "b": {"2"}}).
			AssertStatus(http.StatusRequestEntityTooLarge)
		client.Upload("/fields", url.Values{"_method": {"PUT"}, "a": {"1"}, "b": {"2"}}).
			AssertStatus(http.StatusRequestEntityTooLarge)
	})

	t.Run("standard handler partial read under lowered body limit", func(t *testing.T) {
		client := serve(t, settings(), func(route *routing.Router) {
			route.Handle("PUT /raw", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				buf := make([]byte, 32)
				if _, err := r.Body.Read(buf); err != nil {
					w.WriteHeader(web.StatusOf(err))
					return
				}
				w.WriteHeader(http.StatusOK)
			})).Limits(web.Limits{Body: 16})
		}, middleware.SpoofMethods{})

		client.Post("/raw", url.Values{"_method": {"PUT"}, "title": {strings.Repeat("a", 40)}}).
			AssertStatus(http.StatusRequestEntityTooLarge)
	})
}

func TestSpoofMethodsFailsWith408WhenFormBodyStallsOrTrickles(t *testing.T) {
	cfg := settings()
	cfg.Server.BodyTimeout = 200 * time.Millisecond

	var called atomic.Bool
	router := routing.New()
	router.Post("/ignore", func(*web.Request) *web.Response {
		called.Store(true)
		return web.Text("ok")
	})
	router.Delete("/ignore", func(*web.Request) *web.Response {
		called.Store(true)
		return web.Text("deleted")
	})
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}
	k := newKernel(cfg, handler.Through(middleware.SpoofMethods{}), router.Lookup)
	server := httptest.NewServer(k)
	defer server.Close()

	send := func(t *testing.T, raw string, trickle bool) int {
		t.Helper()
		called.Store(false)
		conn, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		io.WriteString(conn, raw)
		if trickle {
			go func() {
				for range 1000 {
					if _, err := conn.Write([]byte("a")); err != nil {
						return
					}
					time.Sleep(50 * time.Millisecond)
				}
			}()
		}
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("no response: %v", err)
		}
		res.Body.Close()
		if called.Load() {
			t.Error("route handler ran after body timed out in SpoofMethods")
		}
		return res.StatusCode
	}

	t.Run("stalled form with _method prefix", func(t *testing.T) {
		raw := "POST /ignore HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 1000\r\n\r\n_method=DELETE&a="
		if status := send(t, raw, false); status != http.StatusRequestTimeout {
			t.Errorf("got %d, want 408", status)
		}
	})

	t.Run("stalled multipart form", func(t *testing.T) {
		raw := "POST /ignore HTTP/1.1\r\nHost: localhost\r\nContent-Type: multipart/form-data; boundary=b\r\nContent-Length: 1000\r\n\r\n"
		if status := send(t, raw, false); status != http.StatusRequestTimeout {
			t.Errorf("got %d, want 408", status)
		}
	})

	t.Run("trickled form", func(t *testing.T) {
		raw := "POST /ignore HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 1000\r\n\r\n_method=DELETE&a="
		if status := send(t, raw, true); status != http.StatusRequestTimeout {
			t.Errorf("got %d, want 408", status)
		}
	})
}
