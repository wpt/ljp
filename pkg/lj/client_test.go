package lj

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPostURL(t *testing.T) {
	c := NewClient()
	got := c.postURL("news", 166511)
	want := "https://news.livejournal.com/166511.html"
	if got != want {
		t.Errorf("postURL = %q, want %q", got, want)
	}
}

func TestCommentsURL(t *testing.T) {
	c := NewClient()
	got := c.commentsURL("news", 166511, 3)
	want := "https://news.livejournal.com/166511.html?view=flat&page=3&format=light"
	if got != want {
		t.Errorf("commentsURL = %q, want %q", got, want)
	}
}

func TestSetConcurrencyRetunesTransport(t *testing.T) {
	c := NewClient()
	c.SetConcurrency(7)
	if c.HTTPConcurrency != 7 {
		t.Errorf("HTTPConcurrency = %d, want 7", c.HTTPConcurrency)
	}
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatal("transport is not *http.Transport")
	}
	if tr.MaxConnsPerHost != 7 || tr.MaxIdleConnsPerHost != 7 {
		t.Errorf("pool = %d/%d, want 7/7", tr.MaxConnsPerHost, tr.MaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns < 100 {
		t.Errorf("MaxIdleConns = %d, want >= 100 (warm pool floor)", tr.MaxIdleConns)
	}
	// Above the 100 default the global idle cap must track concurrency.
	c.SetConcurrency(150)
	if tr.MaxIdleConns != 150 {
		t.Errorf("MaxIdleConns = %d, want 150", tr.MaxIdleConns)
	}
	// Sub-1 is floored to 1.
	c.SetConcurrency(0)
	if c.HTTPConcurrency != 1 {
		t.Errorf("HTTPConcurrency = %d, want 1 (floor)", c.HTTPConcurrency)
	}
}

func TestGetStatusErrorIsTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	_, err := c.Get(context.Background(), srv.URL+"/x")
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("error %v is not a *StatusError — callers can't distinguish 404", err)
	}
	if se.Code != 404 {
		t.Errorf("Code = %d, want 404", se.Code)
	}
}

func TestRetryExhaustedWrapsStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	_, err := c.Get(context.Background(), srv.URL+"/x")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 503 {
		t.Fatalf("want wrapped *StatusError{503}, got %v", err)
	}
}

func TestGetRetryOn429(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) <= 1 {
			w.Header().Set("Retry-After", "0") // 0 ⇒ ignored, normal backoff
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	resp, err := c.Get(context.Background(), srv.URL+"/")
	if err != nil {
		t.Fatalf("want success after a 429 retry: %v", err)
	}
	resp.Body.Close()
	if got := n.Load(); got != 2 {
		t.Errorf("requests = %d, want 2 (429 then 200)", got)
	}
}

// roundTripFunc drives Client.do's retry loop directly. A httptest server can't
// express this case: net/http transparently re-sends an idempotent request when
// a *reused* connection dies before any response bytes arrive, so a server-side
// abort is swallowed by the Transport and never surfaces as the transport error
// the retry loop is supposed to see.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestRetryAfterDoesNotPersistPastTransportError: a Retry-After applies to the
// response that carried it. Only 5xx/429 responses refresh the stored value, so
// without an explicit reset a transport error inherits the previous hint and
// every remaining attempt pays it — turning the 1/2/4/8ms ladder into seconds.
func TestRetryAfterDoesNotPersistPastTransportError(t *testing.T) {
	var n atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch n.Add(1) {
		case 1:
			h := http.Header{}
			h.Set("Retry-After", "30")
			return &http.Response{StatusCode: 429, Header: h, Body: http.NoBody, Request: r}, nil
		case 2:
			return nil, errors.New("simulated transport failure")
		default:
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		}
	})
	// Record the ladder instead of sleeping it: the delays are the behaviour
	// under test, and a wall-clock assertion would have to pay a real
	// Retry-After second on every run of every OS in the matrix.
	var delays []time.Duration
	c := &Client{
		http:         &http.Client{Transport: rt},
		baseURL:      "http://example.invalid/%s",
		retryBackoff: time.Millisecond,
		sleep: func(_ context.Context, d time.Duration) error {
			delays = append(delays, d)
			return nil
		},
	}

	resp, err := c.Get(context.Background(), "http://example.invalid/")
	if err != nil {
		t.Fatalf("want success on the third attempt: %v", err)
	}
	resp.Body.Close()

	// After the 429 the server's own hint wins over the 1ms ladder step; after
	// the transport error, which carries no hint, the ladder must resume at its
	// second step. Leaking the 30s across would be the regression.
	want := []time.Duration{30 * time.Second, 2 * time.Millisecond}
	if !slices.Equal(delays, want) {
		t.Errorf("retry delays = %v, want %v", delays, want)
	}
	if got := n.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3 (429, transport error, 200)", got)
	}
}

func TestParseRetryAfter(t *testing.T) {
	cases := map[string]time.Duration{
		"":     0,
		"5":    5 * time.Second,
		"0":    0,
		"-3":   0,
		"abc":  0,
		"9999": maxRetryAfter, // clamped
	}
	for in, want := range cases {
		if got := parseRetryAfter(in); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestExists(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "HEAD" {
			t.Errorf("expected HEAD, got %s", r.Method)
		}
		if r.URL.Path == "/yes" {
			w.WriteHeader(200)
		} else {
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)

	ok, err := c.Exists(context.Background(), srv.URL+"/yes")
	if err != nil {
		t.Fatalf("Exists(/yes): %v", err)
	}
	if !ok {
		t.Error("Exists(/yes) = false, want true")
	}

	ok, err = c.Exists(context.Background(), srv.URL+"/no")
	if err != nil {
		t.Fatalf("Exists(/no): %v", err)
	}
	if ok {
		t.Error("Exists(/no) = true, want false")
	}
}

func TestExistsCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Exists(ctx, srv.URL+"/")
	if err == nil {
		t.Error("expected error for canceled context")
	} else if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

func TestDownloadImageCache(t *testing.T) {
	for _, state := range []string{"missing", "valid", "empty", "html"} {
		t.Run(state, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Write(testPNG)
			}))
			defer srv.Close()
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			const file = "cached.png"
			switch state {
			case "valid":
				err = root.WriteFile(file, testPNG, 0644)
			case "empty":
				err = root.WriteFile(file, nil, 0644)
			case "html":
				err = root.WriteFile(file, []byte("<html>image host error</html>"), 0644)
			}
			if err != nil {
				t.Fatal(err)
			}
			client := newTestClient(srv.URL)
			name, err := client.downloadImage(context.Background(), root, "cached", srv.URL+"/photo")
			if err != nil || name != file {
				t.Fatalf("download = %q, %v, want %q", name, err, file)
			}
			content, err := root.ReadFile(file)
			if err != nil || !bytes.Equal(content, testPNG) {
				t.Fatalf("saved %d bytes, err=%v", len(content), err)
			}
			want := int32(1)
			if state == "valid" {
				want = 0
			}
			if calls := requests.Load(); calls != want {
				t.Errorf("requests = %d, want %d", calls, want)
			}
		})
	}
}

func TestUnderscoreUsernameUsesCanonicalArchiveHost(t *testing.T) {
	client := NewClient()
	const user = "example_community"
	if got := client.postURL(user, 12); got != "https://example-community.livejournal.com/12.html" {
		t.Errorf("post URL = %q", got)
	}
	archive := `<a href="https://example-community.livejournal.com/12.html">post</a>
		<a href="https://another-community.livejournal.com/14.html">sidebar</a>`
	ids, err := ParseJournalIndex(strings.NewReader(archive), client.journalHost(user))
	if err != nil || len(ids) != 1 || ids[0] != 12 {
		t.Errorf("archive IDs = %v, err = %v, want [12]", ids, err)
	}
}

func TestDownloadImageRepairsLegacyMismatchedExtension(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	data := []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
	if err := root.WriteFile("legacy.jpg", data, 0644); err != nil {
		t.Fatal(err)
	}
	client := newTestClient("")
	name, err := client.downloadImage(context.Background(), root, "legacy", "unsupported://old")
	if err != nil || name != "legacy.svg" {
		t.Fatalf("download = %q, %v", name, err)
	}
	for _, path := range []string{"legacy.jpg", name} {
		got, err := root.ReadFile(path)
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("read %q = %q, %v", path, got, err)
		}
	}
}
