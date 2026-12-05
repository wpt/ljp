package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wpt/ljp/pkg/lj"
)

// fakeLJServer stands in for LiveJournal. Posts and the journal index are
// supplied via the constructor; comments are derived from a per-id map. Used
// by every orchestrator test below.
type fakeLJServer struct {
	postIDs      []int       // chronological order (oldest first)
	commentsByID map[int]int // id -> number of comments to synthesize
	httpServer   *httptest.Server

	mu        sync.Mutex
	requests  []string // "METHOD path?query" of every request, for assertions
	eventDate func(int) string
}

// requested reports whether any request matched pred.
func (f *fakeLJServer) requested(pred func(string) bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.requests, pred)
}

func newFakeLJServer(postIDs []int, commentsByID map[int]int) *fakeLJServer {
	if commentsByID == nil {
		commentsByID = map[int]int{}
	}
	f := &fakeLJServer{postIDs: postIDs, commentsByID: commentsByID}
	f.httpServer = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *fakeLJServer) Close()                  { f.httpServer.Close() }
func (f *fakeLJServer) baseURLTemplate() string { return f.httpServer.URL + "/%s" }

func (f *fakeLJServer) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	eventDate := f.eventDate
	f.mu.Unlock()

	// XML-RPC getevents lastn: newest first, one hour apart, exact reply_count,
	// beforedate exclusive. Pages of 50 like LJ.
	if r.URL.Path == "/interface/xmlrpc" {
		body, _ := io.ReadAll(r.Body)
		before := ""
		if m := regexp.MustCompile(`<name>beforedate</name><value><string>([^<]*)<`).FindSubmatch(body); m != nil {
			before = string(m[1])
		}
		fmt.Fprint(w, `<?xml version="1.0"?><methodResponse><params><param><value><struct><member><name>events</name><value><array><data>`)
		n := 0
		for i := len(f.postIDs) - 1; i >= 0 && n < 50; i-- {
			id := f.postIDs[i]
			ts := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(id) * time.Hour).Format("2006-01-02 15:04:05")
			if eventDate != nil {
				ts = eventDate(id)
				if ts == "" {
					continue
				}
			}
			if before != "" && ts >= before {
				continue
			}
			n++
			fmt.Fprintf(w, `<value><struct><member><name>ditemid</name><value><int>%d</int></value></member><member><name>eventtime</name><value><string>%s</string></value></member><member><name>reply_count</name><value><int>%d</int></value></member></struct></value>`, id, ts, f.commentsByID[id])
		}
		fmt.Fprint(w, `</data></array></value></member></struct></value></param></params></methodResponse>`)
		return
	}

	// __rpc_get_thread: the post's comments, each replying to the previous one.
	if strings.HasSuffix(r.URL.Path, "/__rpc_get_thread") {
		id, _ := strconv.Atoi(q.Get("itemid"))
		n := f.commentsByID[id]
		var items []string
		for i := 1; i <= n; i++ {
			parent := ""
			if i > 1 {
				parent = fmt.Sprintf(`"parent":%d,`, 1000+i-1)
			}
			items = append(items, fmt.Sprintf(
				`{"article":"comment %d","uname":"u%d","dname":"User %d","talkid":%d,"dtalkid":%d,%s"level":%d,"loaded":1,"deleted":0,"ctime":"January 1 2020, 12:00:00 UTC","ctime_ts":1577880000}`,
				i, i, i, 100+i, 1000+i, parent, i))
		}
		fmt.Fprintf(w, `{"replycount":%d,"comments":[%s]}`, n, strings.Join(items, ","))
		return
	}

	// ?skip=N — index page in newest-first order (LJ ordering).
	if skip := q.Get("skip"); skip != "" {
		skipN, _ := strconv.Atoi(skip)
		// Newest first: reverse postIDs.
		newest := make([]int, len(f.postIDs))
		for i, id := range f.postIDs {
			newest[len(f.postIDs)-1-i] = id
		}
		if skipN >= len(newest) {
			fmt.Fprint(w, `<html><body></body></html>`)
			return
		}
		end := skipN + 20
		if end > len(newest) {
			end = len(newest)
		}
		fmt.Fprint(w, "<html><body>")
		for _, id := range newest[skipN:end] {
			fmt.Fprintf(w, `<a href="/%d.html">post %d</a>`, id, id)
		}
		fmt.Fprint(w, "</body></html>")
		return
	}

	// /YYYY/MM/ monthly archive (FetchFullPostIndex). For test simplicity
	// every month returns the full post list; BuildCommentTree/dedupe in
	// FetchFullPostIndex collapses the duplicates so the final index is the
	// same as supplying it once.
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) >= 3 {
		fmt.Fprint(w, "<html><body>")
		for _, id := range f.postIDs {
			fmt.Fprintf(w, `<a href="/%d.html">post %d</a>`, id, id)
		}
		fmt.Fprint(w, "</body></html>")
		return
	}

	// Comment page (?format=light).
	if q.Get("format") == "light" {
		idStr := strings.TrimSuffix(filepath.Base(r.URL.Path), ".html")
		id, _ := strconv.Atoi(idStr)
		n := f.commentsByID[id]
		var items []string
		for i := 1; i <= n; i++ {
			items = append(items, fmt.Sprintf(
				`{"article":"comment %d","uname":"u%d","dname":"User %d","talkid":%d,"dtalkid":%d,"parent":0,"level":1,"ctime":"January 1 2020, 12:00:00 UTC","ctime_ts":1577836800,"subject":"","userpic":"","deleted":0}`,
				i, i, i, 100+i, 1000+i))
		}
		fmt.Fprintf(w, `<html><body><script>Site.page = {"replycount":%d,"comments":[%s]};</script></body></html>`,
			n, strings.Join(items, ","))
		return
	}

	// Post page, with the Site.page reply count real post pages carry.
	idStr := strings.TrimSuffix(filepath.Base(r.URL.Path), ".html")
	id, _ := strconv.Atoi(idStr)
	fmt.Fprintf(w, `<html><head>
<meta property="og:title" content="post %d"/>
</head><body>
<h1 class="aentry-post__title">Post %d</h1>
<time>January 1 2020, 12:00</time>
<div class="aentry-post__text aentry-post__text--view">
<p>Body of %d</p>
</div>
<script>Site.page = {"replycount":%d,"comments":[]};</script>
</body></html>`, id, id, id, f.commentsByID[id])
}

// newOrchestratorClient talks to srv with the XML-RPC index disabled, which
// exercises the journal-page fallbacks; see newXMLRPCOrchestratorClient.
func newOrchestratorClient(srv *fakeLJServer) *lj.Client {
	c := lj.NewClient()
	c.SetBaseURL(srv.baseURLTemplate())
	c.SetConcurrency(2)
	return c
}

// newXMLRPCOrchestratorClient is newOrchestratorClient with srv's XML-RPC
// endpoint enabled — the default path against real LiveJournal.
func newXMLRPCOrchestratorClient(srv *fakeLJServer) *lj.Client {
	c := newOrchestratorClient(srv)
	c.SetXMLRPCURL(srv.httpServer.URL + "/interface/xmlrpc")
	return c
}

// isIndexPage matches requests for the ?skip= index or monthly archives.
func isIndexPage(req string) bool {
	return strings.Contains(req, "?skip=") || regexp.MustCompile(`^GET /\w+/\d{4}/\d{2}/`).MatchString(req)
}

// captureStderr redirects os.Stderr for the duration of fn so the orchestrator
// test output stays clean.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	_ = w.Close()
	return <-done
}

// TestRenderedArchiveImagesResolve is the end-to-end assertion the unit tests
// can only approximate: take the src actually written into posts/{id}.html,
// resolve it the way a browser does — relative to that file's own directory —
// and require it to name a file that exists. This is what `ljp --render
// --images ./img --dir ./posts` has to satisfy to be browsable offline.
func TestRenderedArchiveImagesResolve(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pic.jpg") {
			w.Header().Set("Content-Type", "image/jpeg")
			png.Encode(w, image.NewGray(image.Rect(0, 0, 1, 1)))
			return
		}
		fmt.Fprintf(w, `<html><head><meta property="og:title" content="p"/></head><body>
<h1 class="aentry-post__title">Post 42</h1>
<time>January 1 2020, 12:00</time>
<div class="aentry-post__text aentry-post__text--view">
<p>Body</p><img src="http://%s/pic.jpg">
</div>
</body></html>`, r.Host)
	}))
	defer srv.Close()

	t.Chdir(t.TempDir())

	client := lj.NewClient()
	client.SetBaseURL(srv.URL + "/%s")
	// Exactly what main() wires up for `--images ./img --dir ./posts`.
	client.ImagesDir = "img"
	client.ImagesRef = imagesRefFor("img", "posts", "")

	post, err := lj.ParsePost(context.Background(), client, "testuser", 42)
	if err != nil {
		t.Fatalf("ParsePost: %v", err)
	}
	onPost, err := makePostWriter("posts", false, true, archiveOptions{}) // render=true
	if err != nil {
		t.Fatalf("makePostWriter: %v", err)
	}
	if err := onPost(post); err != nil {
		t.Fatalf("write: %v", err)
	}

	page, err := os.ReadFile(filepath.Join("posts", "42.html"))
	if err != nil {
		t.Fatalf("reading rendered post: %v", err)
	}
	m := regexp.MustCompile(`<img[^>]+src="([^"]+)"`).FindSubmatch(page)
	if m == nil {
		t.Fatalf("no <img src> survived rendering:\n%s", page)
	}
	src := string(m[1])
	if strings.Contains(src, "://") {
		t.Fatalf("src was never localised, still remote: %q", src)
	}
	// Resolve like a browser: relative to the document, i.e. posts/.
	resolved := filepath.Join("posts", filepath.FromSlash(src))
	if _, err := os.Stat(resolved); err != nil {
		t.Errorf("src %q resolved from posts/ is %q, which does not exist: %v",
			src, resolved, err)
	}
}

func TestRunParallel(t *testing.T) {
	srv := newFakeLJServer([]int{1, 2, 3}, map[int]int{1: 0, 2: 1, 3: 2})
	defer srv.Close()

	dir := t.TempDir()
	client := newOrchestratorClient(srv)

	stderr := captureStderr(t, func() {
		runParallel(context.Background(), client, "testuser", []int{1, 2, 3}, true, dir, false, false)
	})

	entries, _ := os.ReadDir(dir)
	jsonCount := 0
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".json" {
			jsonCount++
		}
	}
	if jsonCount != 3 {
		t.Errorf("got %d .json files, want 3 (stderr: %s)", jsonCount, stderr)
	}
	if !strings.Contains(stderr, "3/3") {
		t.Errorf("expected progress 3/3 in stderr, got: %s", stderr)
	}
}

func TestRunLatestWithComments(t *testing.T) {
	// 5 posts; only ids 3 and 5 have comments; ask for 2 newest with comments.
	srv := newFakeLJServer([]int{1, 2, 3, 4, 5}, map[int]int{3: 1, 5: 2})
	defer srv.Close()

	dir := t.TempDir()
	client := newOrchestratorClient(srv)

	stderr := captureStderr(t, func() {
		runLatestWithComments(context.Background(), client, "testuser", 2, dir, false, false)
	})

	entries, _ := os.ReadDir(dir)
	got := map[int]bool{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		if err == nil {
			got[id] = true
		}
	}
	// Expect post 5 (2 comments) and post 3 (1 comment). Posts 1/2/4 have zero
	// comments so they're skipped without consuming a slot.
	if !got[3] || !got[5] {
		t.Errorf("got %v, want {3, 5} (stderr: %s)", got, stderr)
	}
	if got[1] || got[2] || got[4] {
		t.Errorf("zero-comment posts shouldn't have been written: %v", got)
	}
}

func TestRunJournalMode(t *testing.T) {
	srv := newFakeLJServer([]int{1, 2}, nil)
	defer srv.Close()

	dir := t.TempDir()
	client := newOrchestratorClient(srv)

	stderr := captureStderr(t, func() {
		runJournalMode(context.Background(), client, "testuser", false, dir, false, false)
	})

	entries, _ := os.ReadDir(dir)
	got := map[int]bool{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id, _ := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		got[id] = true
	}
	if !got[1] || !got[2] || len(got) != 2 {
		t.Errorf("got %v, want {1, 2} (stderr: %s)", got, stderr)
	}
}

func TestRunSelectionMode_OrdinalRange(t *testing.T) {
	srv := newFakeLJServer([]int{10, 20, 30, 40, 50}, nil)
	defer srv.Close()

	dir := t.TempDir()
	client := newOrchestratorClient(srv)

	sel, err := parseSelector("2-4")
	if err != nil {
		t.Fatalf("parseSelector: %v", err)
	}

	stderr := captureStderr(t, func() {
		runSelectionMode(context.Background(), client, "testuser", sel, false, dir, false, false)
	})

	// Ordinal 1 = oldest. After FetchPostIndex reverses LJ's newest-first,
	// chronological order is [10, 20, 30, 40, 50]. So 2-4 should select ids 20, 30, 40.
	entries, _ := os.ReadDir(dir)
	got := map[int]bool{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id, _ := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		got[id] = true
	}
	for _, want := range []int{20, 30, 40} {
		if !got[want] {
			t.Errorf("missing post %d (got %v, stderr: %s)", want, got, stderr)
		}
	}
	// Ordinals outside 2-4 must NOT be in the output.
	if got[10] || got[50] {
		t.Errorf("posts outside range 2-4 should not be written, got %v", got)
	}
}

func TestRunSelectionMode_LJIDList(t *testing.T) {
	srv := newFakeLJServer([]int{100, 200, 300}, nil)
	defer srv.Close()

	dir := t.TempDir()
	client := newOrchestratorClient(srv)

	sel, err := parseSelector("@100,@300")
	if err != nil {
		t.Fatalf("parseSelector: %v", err)
	}

	captureStderr(t, func() {
		runSelectionMode(context.Background(), client, "testuser", sel, false, dir, false, false)
	})

	entries, _ := os.ReadDir(dir)
	got := map[int]bool{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id, _ := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		got[id] = true
	}
	if !got[100] || !got[300] {
		t.Errorf("got %v, want {100, 300}", got)
	}
	if got[200] {
		t.Errorf("post 200 should not have been fetched: %v", got)
	}
}

func TestFetchAndWrite_PostFailureIsWarning(t *testing.T) {
	// Server that 404s every post fetch — fetchAndWrite must log a warning
	// and return nil (not propagate as fatal).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := lj.NewClient()
	client.SetBaseURL(srv.URL + "/%s")
	client.SetConcurrency(2)

	dir := t.TempDir()
	writer, err := makePostWriter(dir, false, false, archiveOptions{})
	if err != nil {
		t.Fatalf("makePostWriter: %v", err)
	}

	captureStderr(t, func() {
		err = fetchAndWrite(context.Background(), client, "testuser", 42, false, false, writer)
	})
	if err != nil {
		t.Errorf("fetchAndWrite returned error %v, want nil (404 should be a warning)", err)
	}
	// No file should have been written.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("no files should be written on fetch failure, got %d", len(entries))
	}
}

func TestFetchAndWriteCancelledIsFatal(t *testing.T) {
	// A cancelled context (SIGINT) must propagate as an error so the orchestrator
	// exits non-zero (130), not get swallowed as a per-post warning.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := lj.NewClient()
	client.SetBaseURL(srv.URL + "/%s")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	writer, err := makePostWriter(t.TempDir(), false, false, archiveOptions{})
	if err != nil {
		t.Fatalf("makePostWriter: %v", err)
	}
	captureStderr(t, func() {
		err = fetchAndWrite(ctx, client, "testuser", 42, false, false, writer)
	})
	if err == nil {
		t.Error("fetchAndWrite swallowed a cancelled context; want error so the run exits 130")
	}
}

func TestFetchAndWriteFatalOnError(t *testing.T) {
	// With fatalOnError set (a single explicitly-named post), a 404 must be an
	// error, not a warning+nil — so `ljp news @missing` exits non-zero.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := lj.NewClient()
	client.SetBaseURL(srv.URL + "/%s")

	writer, err := makePostWriter(t.TempDir(), false, false, archiveOptions{})
	if err != nil {
		t.Fatalf("makePostWriter: %v", err)
	}
	captureStderr(t, func() {
		err = fetchAndWrite(context.Background(), client, "testuser", 42, false, true, writer)
	})
	if err == nil {
		t.Error("fetchAndWrite returned nil on 404 with fatalOnError set; want error")
	}
}

func TestResolveLJIDs_OrdinalRangeOutOfBounds(t *testing.T) {
	srv := newFakeLJServer([]int{1, 2, 3}, nil)
	defer srv.Close()
	client := newOrchestratorClient(srv)

	sel, _ := parseSelector("10-20")
	captureStderr(t, func() {
		ids, err := resolveLJIDs(context.Background(), client, "testuser", sel)
		if err == nil {
			t.Errorf("expected error for out-of-range start ordinal, got ids=%v", ids)
		}
	})
}

func TestResolveLJIDs_OrdinalRangeCapped(t *testing.T) {
	srv := newFakeLJServer([]int{1, 2, 3}, nil)
	defer srv.Close()
	client := newOrchestratorClient(srv)

	sel, _ := parseSelector("1-100")
	var ids []int
	var err error
	captureStderr(t, func() {
		ids, err = resolveLJIDs(context.Background(), client, "testuser", sel)
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(ids, []int{1, 2, 3}) {
		t.Errorf("got ids=%v, want [1 2 3] (chronological, capped to journal length)", ids)
	}
}

func TestResolveLJIDs_LJIDRange(t *testing.T) {
	// Journal has posts 100, 250, 999. Range @200-@800 should match 250 only.
	srv := newFakeLJServer([]int{100, 250, 999}, nil)
	defer srv.Close()
	client := newOrchestratorClient(srv)

	sel, _ := parseSelector("@200-@800")
	var ids []int
	captureStderr(t, func() {
		ids, _ = resolveLJIDs(context.Background(), client, "testuser", sel)
	})
	if len(ids) != 1 || ids[0] != 250 {
		t.Errorf("got ids=%v, want [250]", ids)
	}
}

// quietJSONUnmarshal is a tiny convenience for asserting written posts.
func quietJSONUnmarshal(t *testing.T, path string) lj.Post {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var p lj.Post
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return p
}

func TestRunSelectionMode_SingleLJID(t *testing.T) {
	// Single-ID case takes the sequential fetchAndWrite path, not runParallel.
	srv := newFakeLJServer([]int{77}, nil)
	defer srv.Close()
	client := newOrchestratorClient(srv)

	sel, _ := parseSelector("@77")
	dir := t.TempDir()
	captureStderr(t, func() {
		runSelectionMode(context.Background(), client, "testuser", sel, false, dir, false, false)
	})

	p := quietJSONUnmarshal(t, filepath.Join(dir, "77.json"))
	if p.ID != 77 {
		t.Errorf("got id %d, want 77", p.ID)
	}
}

func TestRunLatest(t *testing.T) {
	srv := newFakeLJServer([]int{1, 2, 3, 4, 5}, nil)
	defer srv.Close()

	dir := t.TempDir()
	client := newOrchestratorClient(srv)

	stderr := captureStderr(t, func() {
		runLatest(context.Background(), client, "testuser", 2, false, dir, false, false)
	})

	entries, _ := os.ReadDir(dir)
	got := map[int]bool{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id, _ := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		got[id] = true
	}
	if len(got) != 2 || !got[4] || !got[5] {
		t.Errorf("got %v, want {4, 5} (stderr: %s)", got, stderr)
	}
}

func TestRunLatestResumeCountsExisting(t *testing.T) {
	// Post 5 is already on disk (resume). --latest 2 must fetch only post 4 and
	// NOT reach back to post 3: present posts count toward the target.
	srv := newFakeLJServer([]int{1, 2, 3, 4, 5}, nil)
	defer srv.Close()

	dir := t.TempDir()
	client := newOrchestratorClient(srv)
	client.SkipIDs = map[int]bool{5: true}

	captureStderr(t, func() {
		runLatest(context.Background(), client, "testuser", 2, false, dir, false, false)
	})

	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != "4.json" {
		t.Errorf("got %v, want [4.json]", names)
	}
}

func TestRunLatestMoreThanJournal(t *testing.T) {
	// Requesting more posts than the journal holds clamps to the journal size
	// with a shortfall notice — and, because the fake server 200s every HEAD
	// probe, FindFirstPostID proves the fast index complete, so the
	// 300+-page monthly-walk fallback must NOT run.
	srv := newFakeLJServer([]int{1, 2, 3}, nil)
	defer srv.Close()

	dir := t.TempDir()
	client := newOrchestratorClient(srv)

	stderr := captureStderr(t, func() {
		runLatest(context.Background(), client, "testuser", 10, false, dir, false, false)
	})

	entries, _ := os.ReadDir(dir)
	jsonCount := 0
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".json" {
			jsonCount++
		}
	}
	if jsonCount != 3 {
		t.Errorf("got %d posts, want 3 (stderr: %s)", jsonCount, stderr)
	}
	// Assert the exact clamp message — a bare "only 3 posts" substring would
	// also match the full-index fallback notice and prove nothing.
	if !strings.Contains(stderr, "Journal has only 3 posts (requested 10)") {
		t.Errorf("expected shortfall notice in stderr: %s", stderr)
	}
	if strings.Contains(stderr, "building full index") {
		t.Errorf("complete index should not trigger the monthly-walk fallback: %s", stderr)
	}
}

func TestRunSelectionMode_DateRangeSingleMissingIsWarning(t *testing.T) {
	// A date selector resolving to exactly one post whose fetch 404s must be a
	// per-post warning (bulk semantics), not a fatal exit — fatalOnError is
	// reserved for posts the user named explicitly (@ID / single ordinal).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/2019/05/") {
			fmt.Fprint(w, `<html><body><a href="/999.html">deleted post</a></body></html>`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := lj.NewClient()
	client.SetBaseURL(srv.URL + "/%s")
	client.SetConcurrency(2)

	sel, err := parseSelector("2019/05")
	if err != nil {
		t.Fatalf("parseSelector: %v", err)
	}
	dir := t.TempDir()
	stderr := captureStderr(t, func() {
		// Must return normally; a fatalOnError regression would os.Exit(1) here
		// and abort the whole test binary.
		runSelectionMode(context.Background(), client, "testuser", sel, false, dir, false, false)
	})
	if !strings.Contains(stderr, "Warning: post 999") {
		t.Errorf("expected per-post warning, stderr: %s", stderr)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("no files should be written, got %d", len(entries))
	}
}

// jsonIDs lists the post IDs saved as {id}.json in dir.
func jsonIDs(t *testing.T, dir string) map[int]bool {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	got := map[int]bool{}
	for _, e := range entries {
		if id, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json")); err == nil && filepath.Ext(e.Name()) == ".json" {
			got[id] = true
		}
	}
	return got
}

// TestRunLatestWithCommentsXMLRPC: the XML-RPC index carries reply counts, so
// zero-comment posts are never requested at all, and no index page is walked.
func TestRunLatestWithCommentsXMLRPC(t *testing.T) {
	srv := newFakeLJServer([]int{1, 2, 3, 4, 5}, map[int]int{3: 1, 5: 2})
	defer srv.Close()
	dir := t.TempDir()
	client := newXMLRPCOrchestratorClient(srv)

	stderr := captureStderr(t, func() {
		runLatestWithComments(context.Background(), client, "testuser", 2, dir, false, false)
	})

	if got := jsonIDs(t, dir); len(got) != 2 || !got[3] || !got[5] {
		t.Errorf("got %v, want {3, 5} (stderr: %s)", got, stderr)
	}
	for _, id := range []int{1, 2, 4} {
		if srv.requested(func(r string) bool { return strings.HasPrefix(r, fmt.Sprintf("GET /testuser/%d.html", id)) }) {
			t.Errorf("zero-reply post %d was fetched", id)
		}
	}
	if srv.requested(isIndexPage) {
		t.Errorf("index pages walked despite XML-RPC: %v", srv.requests)
	}
	// Post 5's two comments are a reply chain: the tree must be nested.
	p := quietJSONUnmarshal(t, filepath.Join(dir, "5.json"))
	if len(p.Comments) != 1 || len(p.Comments[0].Children) != 1 {
		t.Errorf("post 5 comments not threaded: %+v", p.Comments)
	}
}

// TestRunLatestXMLRPC: --latest N reads just the newest page of the XML-RPC
// index — no index pages, no FindFirstPostID probes.
func TestRunLatestXMLRPC(t *testing.T) {
	srv := newFakeLJServer([]int{1, 2, 3, 4, 5}, nil)
	defer srv.Close()
	dir := t.TempDir()
	client := newXMLRPCOrchestratorClient(srv)
	client.SkipIDs = map[int]bool{5: true} // --resume: counts toward N

	stderr := captureStderr(t, func() {
		runLatest(context.Background(), client, "testuser", 2, false, dir, false, false)
	})

	if got := jsonIDs(t, dir); len(got) != 1 || !got[4] {
		t.Errorf("got %v, want {4} (stderr: %s)", got, stderr)
	}
	if srv.requested(isIndexPage) || srv.requested(func(r string) bool { return strings.HasPrefix(r, "HEAD ") }) {
		t.Errorf("index pages or HEAD probes despite XML-RPC: %v", srv.requests)
	}
}

// TestPostIndexXMLRPC: ordinals and --count get the exhaustive XML-RPC list,
// ascending; without XML-RPC the ?skip= index stands in, flagged incomplete.
func TestPostIndexXMLRPC(t *testing.T) {
	srv := newFakeLJServer([]int{10, 20, 30}, nil)
	defer srv.Close()

	ids, complete, err := postIndex(context.Background(), newXMLRPCOrchestratorClient(srv), "testuser")
	if err != nil || !complete || !slices.Equal(ids, []int{10, 20, 30}) {
		t.Errorf("xmlrpc: ids=%v complete=%v err=%v", ids, complete, err)
	}
	ids, complete, err = postIndex(context.Background(), newOrchestratorClient(srv), "testuser")
	if err != nil || complete || !slices.Equal(ids, []int{10, 20, 30}) {
		t.Errorf("fallback: ids=%v complete=%v err=%v", ids, complete, err)
	}
}

func TestPostIndexUsesArchiveForEmptyXMLRPC(t *testing.T) {
	srv := newFakeLJServer([]int{10, 20, 30}, nil)
	defer srv.Close()
	srv.mu.Lock()
	srv.eventDate = func(int) string { return "" }
	srv.mu.Unlock()

	ids, complete, err := postIndex(context.Background(), newXMLRPCOrchestratorClient(srv), "testuser")
	if err != nil || !complete || !slices.Equal(ids, []int{10, 20, 30}) {
		t.Fatalf("ids=%v complete=%t err=%v, want full monthly index", ids, complete, err)
	}
}

func TestNewestModesUseEventDateForBackdatedPosts(t *testing.T) {
	srv := newFakeLJServer([]int{20, 10}, nil)
	defer srv.Close()
	srv.mu.Lock()
	srv.eventDate = func(id int) string {
		if id == 20 {
			return "2020-01-01 00:00:00"
		}
		return "2020-01-02 00:00:00"
	}
	srv.mu.Unlock()

	// --last takes its ID from the same lookup used by --latest.
	client := newXMLRPCOrchestratorClient(srv)
	dir := t.TempDir()
	ids, err := latestPostIDs(context.Background(), client, "testuser", 1)
	if err != nil || !slices.Equal(ids, []int{10}) {
		t.Fatalf("latest IDs = %v, err = %v, want [10]", ids, err)
	}
	runLatest(context.Background(), client, "testuser", 1, false, dir, false, false)
	if got := jsonIDs(t, dir); len(got) != 1 || !got[10] {
		t.Fatalf("posts on disk = %v, want 10", got)
	}
}

func TestLatestWithCommentsRecoversSaturatedTimestamp(t *testing.T) {
	ids := make([]int, 52)
	for i := range ids {
		ids[i] = i + 1
	}
	// The lowest ID sharing the timestamp is outside the XML-RPC page.
	srv := newFakeLJServer(ids, map[int]int{1: 1, 52: 1})
	defer srv.Close()
	srv.mu.Lock()
	srv.eventDate = func(id int) string {
		if id == 52 {
			return "2020-01-02 00:00:00"
		}
		return "2020-01-01 00:00:00"
	}
	srv.mu.Unlock()
	client := newXMLRPCOrchestratorClient(srv)
	client.SetConcurrency(1)
	dir := t.TempDir()
	runLatestWithComments(context.Background(), client, "testuser", 2, dir, false, false)
	if got := jsonIDs(t, dir); len(got) != 2 || !got[1] || !got[52] {
		t.Fatalf("posts on disk = %v, want 1 and 52", got)
	}
}

// TestFetchAndWriteSkipsCommentsForNoReplies: a post page reporting zero
// replies costs no comment request.
func TestFetchAndWriteSkipsCommentsForNoReplies(t *testing.T) {
	srv := newFakeLJServer([]int{1, 2}, map[int]int{2: 1})
	defer srv.Close()
	dir := t.TempDir()
	client := newOrchestratorClient(srv)

	captureStderr(t, func() {
		runParallel(context.Background(), client, "testuser", []int{1, 2}, true, dir, false, false)
	})

	isComments := func(id int) func(string) bool {
		return func(r string) bool {
			return strings.Contains(r, "__rpc_get_thread") && strings.Contains(r, fmt.Sprintf("itemid=%d&", id))
		}
	}
	if srv.requested(isComments(1)) {
		t.Error("comments requested for a post with no replies")
	}
	if !srv.requested(isComments(2)) {
		t.Error("comments not requested for a post with replies")
	}
}

// TestResolveOrdinalsUseXMLRPC checks that ordinals use the full index.
func TestResolveOrdinalsUseXMLRPC(t *testing.T) {
	srv := newFakeLJServer([]int{10, 20, 30, 40}, nil)
	defer srv.Close()
	client := newXMLRPCOrchestratorClient(srv)

	sel, err := parseSelector("1,3")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	captureStderr(t, func() {
		ids, err = resolveLJIDs(context.Background(), client, "testuser", sel)
	})
	if err != nil || !slices.Equal(ids, []int{10, 30}) {
		t.Errorf("ids = %v, err = %v; want [10 30]", ids, err)
	}
	if srv.requested(isIndexPage) {
		t.Errorf("index pages walked despite XML-RPC: %v", srv.requests)
	}
}

func TestRunLatestWithCommentsResumeKeepsNewest(t *testing.T) {
	for _, xmlrpc := range []bool{false, true} {
		t.Run(fmt.Sprintf("xmlrpc=%t", xmlrpc), func(t *testing.T) {
			srv := newFakeLJServer([]int{1, 2, 3}, map[int]int{1: 1, 2: 1, 3: 1})
			defer srv.Close()
			client := newOrchestratorClient(srv)
			if xmlrpc {
				client = newXMLRPCOrchestratorClient(srv)
			}
			client.SetConcurrency(3)
			client.SkipIDs = map[int]bool{2: true}
			dir := t.TempDir()
			runLatestWithComments(context.Background(), client, "testuser", 1, dir, false, false)
			if got := jsonIDs(t, dir); len(got) != 1 || !got[3] {
				t.Fatalf("saved %v, want post 3", got)
			}
		})
	}
}

func TestResumeRetriesFailedImages(t *testing.T) {
	for _, ext := range []string{".json", ".html"} {
		t.Run(ext, func(t *testing.T) {
			var available atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/photo" {
					if !available.Load() {
						http.NotFound(w, r)
						return
					}
					png.Encode(w, image.NewGray(image.Rect(0, 0, 1, 1)))
					return
				}
				fmt.Fprint(w, `<div class="aentry-post__text"><img src="/photo"></div>`)
			}))
			defer srv.Close()
			dir := t.TempDir()
			client := lj.NewClient()
			client.SetBaseURL(srv.URL + "/%s")
			client.ImagesDir = filepath.Join(dir, "img")
			client.ImagesRef = "img"
			opts := archiveOptionsFor(client, false)
			writer, err := makePostWriter(dir, false, ext == ".html", opts)
			if err != nil {
				t.Fatal(err)
			}
			initial := filepath.Join(dir, "5"+ext)
			if err := os.WriteFile(initial, []byte("old post"), 0644); err != nil {
				t.Fatal(err)
			}
			for _, complete := range []bool{false, false, true} {
				ids, err := scanExistingPosts(dir, ext, opts, false)
				if err != nil || ids[5] != complete {
					t.Fatalf("resume IDs = %v, err = %v, want completed=%t", ids, err, complete)
				}
				if complete {
					continue
				}
				if err := fetchAndWrite(context.Background(), client, "testuser", 5, false, true, writer); err != nil {
					t.Fatal(err)
				}
				available.Store(true)
			}
		})
	}
}

func TestBulkFetchLeavesFailedCommentsEligibleForResume(t *testing.T) {
	var available atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/__rpc_get_thread") || r.URL.Query().Get("view") == "flat" {
			if !available.Load() {
				http.Error(w, "unavailable", http.StatusForbidden)
				return
			}
			fmt.Fprint(w, `{"replycount":1,"comments":[{"article":"reply","dtalkid":100,"loaded":1}]}`)
			return
		}
		fmt.Fprint(w, `<div class="aentry-post__text">post</div><script>Site.page = {}</script>`)
	}))
	defer srv.Close()
	client := lj.NewClient()
	client.SetBaseURL(srv.URL + "/%s")
	dir := t.TempDir()
	opts := archiveOptionsFor(client, true)
	writer, err := makePostWriter(dir, false, false, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, complete := range []bool{false, true} {
		available.Store(complete)
		if err := fetchAndWrite(context.Background(), client, "testuser", 5, true, false, writer); err != nil {
			t.Fatal(err)
		}
		ids, err := scanExistingPosts(dir, ".json", opts, true)
		if err != nil || ids[5] != complete {
			t.Fatalf("resume IDs = %v, err = %v, want completed=%t", ids, err, complete)
		}
		if _, err := os.Stat(filepath.Join(dir, "5.json")); !complete && !os.IsNotExist(err) {
			t.Fatalf("incomplete post file was published: %v", err)
		}
	}
}
