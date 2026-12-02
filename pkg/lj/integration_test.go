package lj

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Shared helpers (testPostHTML, testCommentsHTML, newTestClient, queryPage)
// live in testhelpers_test.go.

func TestParsePostFull(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("format") == "light" {
			page := 1
			if p := query.Get("page"); p != "" {
				if n, err := strconv.Atoi(p); err == nil {
					page = n
				}
			}
			fmt.Fprint(w, testCommentsHTML(page, 2))
			return
		}
		fmt.Fprint(w, testPostHTML)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	ctx := context.Background()
	post, err := ParsePost(ctx, client, "testuser", 12345)
	if err != nil {
		t.Fatalf("ParsePost: %v", err)
	}
	if post.Title != "Test Post Title" {
		t.Errorf("title = %q", post.Title)
	}
	if post.Date != "January 15 2020, 10:30" {
		t.Errorf("date = %q", post.Date)
	}
	if !strings.Contains(post.Body, "Hello world") {
		t.Errorf("body = %q, want to contain 'Hello world'", post.Body)
	}
	if len(post.Tags) != 2 {
		t.Errorf("tags = %v", post.Tags)
	}
	if post.OG == nil || post.OG.Title != "Test Post" {
		t.Errorf("og = %v", post.OG)
	}
	if post.ID != 12345 {
		t.Errorf("id = %d", post.ID)
	}
}

func TestParsePostUsesCommunityByline(t *testing.T) {
	for _, byline := range []string{
		`<dl class="aentry-head__userpanel"><dd><span class="aentry-head__username"><span class="ljuser i-ljuser-type-C" data-ljuser="group"></span><span class="ljuser" data-ljuser="poster"></span></span></dd></dl>`,
		`<dl class="b-singlepost-author"><dd><span class="b-singlepost-author-user"><span class="ljuser" lj:user="poster"></span></span></dd></dl>`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, byline, `<div class="aentry-post__text"><span class="ljuser" data-ljuser="mentioned"></span></div>`)
		}))
		post, err := ParsePost(context.Background(), newTestClient(srv.URL+"/%s"), "group", 5)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if post.Author != "poster" || !strings.HasSuffix(post.URL, "/group/5.html") {
			t.Errorf("post author=%q url=%q", post.Author, post.URL)
		}
	}
}
func TestParseCommentsFull(t *testing.T) {
	var mu sync.Mutex
	var pagesSeen []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("thread") == "" {
			mu.Lock()
			pagesSeen = append(pagesSeen, queryPage(r))
			mu.Unlock()
		}
		if !serveThreads(w, r) {
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	tree, err := ParseComments(context.Background(), client, "testuser", 12345)
	if err != nil {
		t.Fatalf("ParseComments: %v", err)
	}

	// Roots in talkid (posting) order: 1000, the deleted placeholder 1002 (it
	// keeps a live reply), 2000. The deleted leaf 1005 is dropped.
	var rootIDs []int
	for _, c := range tree {
		rootIDs = append(rootIDs, c.ID)
	}
	if want := []int{1000, 1002, 2000}; !reflect.DeepEqual(rootIDs, want) {
		t.Fatalf("root IDs = %v, want %v", rootIDs, want)
	}
	first := tree[0]
	if first.Body != "first comment" || first.Level != 1 || first.DateUnix != 1577836800 {
		t.Errorf("root[0] = %+v", first)
	}
	if len(first.Children) != 1 || first.Children[0].ID != 1001 {
		t.Fatalf("root[0] children = %+v, want [1001]", first.Children)
	}
	reply := first.Children[0]
	if reply.Body != "reply" || reply.ParentID != 1000 || reply.Level != 2 || reply.Subject != "re" {
		t.Errorf("reply = %+v", reply)
	}
	// 1003 sat behind a "more" stub; its ?thread= response says level 1
	// (relative), but the tree puts it at depth 3.
	if len(reply.Children) != 1 || reply.Children[0].Body != "deep reply" || reply.Children[0].Level != 3 {
		t.Fatalf("stubbed subtree not expanded: %+v", reply.Children)
	}
	deleted := tree[1]
	if !deleted.Deleted || deleted.Body != "" {
		t.Errorf("placeholder = %+v, want deleted with empty body", deleted)
	}
	if len(deleted.Children) != 1 || deleted.Children[0].Body != "collapsed reply" {
		t.Fatalf("collapsed reply not loaded via ?thread=: %+v", deleted.Children)
	}
	// /away?to= wrapping is undone, and the target stays a valid attribute.
	if got, want := tree[2].Body, `see <a href='https://example.com/a?b=1&amp;c=2' rel='nofollow'>this</a>`; got != want {
		t.Errorf("away link body = %q, want %q", got, want)
	}
	if n := CountComments(tree); n != 5 {
		t.Errorf("CountComments = %d, want 5 (placeholder not counted)", n)
	}
	// After page 2 only 3 of the 5 live comments are loaded (one is behind a
	// stub, one collapsed), so page 3 is asked for; it repeats page 2 and the
	// walk stops there.
	if want := []int{1, 2, 3}; !reflect.DeepEqual(pagesSeen, want) {
		t.Errorf("pages fetched = %v, want %v", pagesSeen, want)
	}
}

// TestParseCommentsStopsOnRepeatedPage covers LJ's repeating last page and
// its replycount occasionally exceeding the number of visible comments.
func TestParseCommentsStopsOnRepeatedPage(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, threadJSON(10,
			`{"article":"a","talkid":1,"dtalkid":10,"loaded":1}`,
			`{"article":"b","talkid":2,"dtalkid":11,"parent":10,"loaded":1}`))
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	tree, err := ParseComments(context.Background(), client, "testuser", 12345)
	if err != nil {
		t.Fatalf("ParseComments: %v", err)
	}
	if len(tree) != 1 || len(tree[0].Children) != 1 {
		t.Fatalf("tree = %+v, want one root with one reply", tree)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("requests = %d, want 2 (page 2 repeats page 1, walk stops)", n)
	}
}

// An understated replycount and a page with only updated entries or more
// stubs must not hide subsequent pages. Expanded records can omit their parent.
func TestParseCommentsContinuesPastReportedCount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("thread") == "12" {
			fmt.Fprint(w, threadJSON(1, `{"article":"branch","talkid":3,"dtalkid":12,"loaded":1}`))
			return
		}
		switch queryPage(r) {
		case 1:
			fmt.Fprint(w, threadJSON(1,
				`{"article":"root","talkid":1,"dtalkid":10,"loaded":1}`,
				`{"talkid":2,"dtalkid":11,"parent":10,"loaded":0}`))
		case 2:
			fmt.Fprint(w, threadJSON(1,
				`{"article":"now loaded","talkid":2,"dtalkid":11,"loaded":1}`,
				`{"type":"more","data":"12","parent":11}`))
		default:
			fmt.Fprint(w, threadJSON(1, `{"article":"later root","talkid":4,"dtalkid":13,"loaded":1}`))
		}
	}))
	defer srv.Close()

	client := newTestClient(srv.URL + "/%s")
	tree, err := ParseComments(context.Background(), client, "testuser", 12345)
	if err != nil || CountComments(tree) != 4 || len(tree) != 2 {
		t.Fatalf("got %d comments and %d roots, err=%v", CountComments(tree), len(tree), err)
	}
	if len(tree[0].Children) != 1 || tree[1].ID != 13 {
		t.Fatalf("unexpected roots: %+v", tree)
	}
	child := tree[0].Children[0]
	if child.ID != 11 || child.ParentID != 10 || len(child.Children) != 1 {
		t.Fatalf("unexpected child: %+v", child)
	}
	branch := child.Children[0]
	if branch.ID != 12 || branch.ParentID != 11 || branch.Level != 3 {
		t.Fatalf("unexpected nested reply: %+v", branch)
	}
}

// TestParseCommentsFallsBackToFlat: when __rpc_get_thread is unusable, the
// flat view still yields every comment — as roots, since flat pages carry no
// parent links.
func TestParseCommentsFallsBackToFlat(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/__rpc_get_thread") {
			fmt.Fprint(w, `{"error":"unavailable"}`)
			return
		}
		requests.Add(1)
		if r.URL.Query().Get("view") != "flat" {
			t.Errorf("unexpected request %s", r.URL)
		}
		fmt.Fprint(w, testCommentsHTML(queryPage(r), 2))
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	tree, err := ParseComments(context.Background(), client, "testuser", 12345)
	if err != nil {
		t.Fatalf("ParseComments: %v", err)
	}
	var bodies []string
	for _, c := range tree {
		bodies = append(bodies, c.Body)
		if c.Level != 1 || len(c.Children) != 0 {
			t.Errorf("flat fallback comment %d nested: %+v", c.ID, c)
		}
	}
	if want := []string{"first comment", "reply", "page two comment"}; !reflect.DeepEqual(bodies, want) {
		t.Errorf("bodies = %q, want %q", bodies, want)
	}
	if requests.Load() != 2 {
		t.Errorf("flat requests = %d, want 2", requests.Load())
	}
}

func TestParseCommentsReportsUnresolvedThread(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("thread") != "" {
			fmt.Fprint(w, threadJSON(2))
			return
		}
		fmt.Fprint(w, threadJSON(2,
			`{"dtalkid":10,"talkid":1,"loaded":1,"article":"root"}`,
			`{"dtalkid":11,"talkid":2,"loaded":0,"parent":10}`))
	}))
	defer srv.Close()

	tree, err := ParseComments(context.Background(), newTestClient(srv.URL+"/%s"), "testuser", 1)
	if err == nil || len(tree) != 0 || !strings.Contains(err.Error(), "thread 11") {
		t.Fatalf("tree = %v, err = %v, want incomplete-thread error", tree, err)
	}
}

// TestParseCommentsLaterPageErrorIsFatal: only the first page decides the
// fallback; a failure further in must not silently return a partial tree.
func TestParseCommentsLaterPageErrorIsFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if queryPage(r) > 1 {
			http.Error(w, "gone", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, threadJSON(2, `{"article":"a","talkid":1,"dtalkid":10,"loaded":1}`))
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	if _, err := ParseComments(context.Background(), client, "testuser", 12345); err == nil {
		t.Fatal("ParseComments succeeded despite a failed page 2")
	}
}

func TestClientGet404(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	client := newTestClient(srv.URL)
	_, err := client.Get(context.Background(), srv.URL+"/nope")
	if err == nil {
		t.Error("expected error for 404")
	}
}

func TestClientGetCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := client.Get(ctx, srv.URL+"/")
	if err == nil {
		t.Fatal("expected error for canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

// --- Retry tests ---

func TestGetRetryOn500(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := count.Add(1)
		if n <= 2 {
			w.WriteHeader(500)
			return
		}
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	resp, err := client.Get(context.Background(), srv.URL+"/")
	if err != nil {
		t.Fatalf("expected success after retries, got: %v", err)
	}
	resp.Body.Close()
	if got := count.Load(); got != 3 {
		t.Errorf("requests = %d, want 3", got)
	}
}

func TestGetNoRetryOn404(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(404)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	_, err := client.Get(context.Background(), srv.URL+"/nope")
	if err == nil {
		t.Fatal("expected error")
	}
	if got := count.Load(); got != 1 {
		t.Errorf("requests = %d, want 1 (no retry on 4xx)", got)
	}
}

func TestGetRetryExhausted(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(503)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	_, err := client.Get(context.Background(), srv.URL+"/")
	if err == nil {
		t.Fatal("expected error after exhausted retries")
	}
	if got := count.Load(); got != int32(maxRetries) {
		t.Errorf("requests = %d, want %d", got, maxRetries)
	}
}

func TestGetRetryCanceledDuringBackoff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.retryBackoff = 10 * time.Second // long backoff so we can cancel during it

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := client.Get(ctx, srv.URL+"/")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error")
	}
	if elapsed > 2*time.Second {
		t.Errorf("took %v, should have been canceled quickly", elapsed)
	}
}

// --- Image download tests ---

func TestDownloadImages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(testPNG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := newTestClient(srv.URL)
	client.ImagesDir = dir

	html := fmt.Sprintf(`<p>text</p><img src="%s/photo.jpg"><img src="%s/pic.png">`, srv.URL, srv.URL)
	result := downloadImages(context.Background(), client, html)

	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("downloaded %d files, want 2", len(entries))
	}

	if strings.Contains(result, srv.URL) {
		t.Errorf("result still contains server URL: %s", result)
	}
	// HTML always uses forward slashes; on Windows TempDir gives backslashes.
	wantDir := filepath.ToSlash(dir)
	if !strings.Contains(result, wantDir) {
		t.Errorf("result missing local dir %s: %s", wantDir, result)
	}
}

func TestDownloadImagesContentTypeFixesExtension(t *testing.T) {
	// Extension-less URL: server says it's a PNG, so the file (and the rewritten
	// src) should end in .png, not the default .jpg fallback.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(testPNG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := newTestClient(srv.URL)
	client.ImagesDir = dir

	html := fmt.Sprintf(`<img src="%s/image?id=42">`, srv.URL)
	result := downloadImages(context.Background(), client, html)

	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("downloaded %d files, want 1", len(entries))
	}
	if filepath.Ext(entries[0].Name()) != ".png" {
		t.Errorf("saved as %s, want .png from Content-Type", entries[0].Name())
	}
	if !strings.Contains(result, `.png"`) {
		t.Errorf("src not rewritten to .png: %s", result)
	}
}

// TestDownloadImagesRefPrefix covers the case every other image test misses:
// a *relative* ImagesDir. Browsers resolve a relative src against the document
// URL, not the cwd of whatever wrote it, so a body destined for posts/{id}.html
// must carry "../img/x.jpg", not "img/x.jpg". ImagesRef carries that prefix;
// the file still lands under ImagesDir either way.
func TestDownloadImagesRefPrefix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(testPNG)
	}))
	defer srv.Close()

	t.Chdir(t.TempDir())
	client := newTestClient(srv.URL)
	client.ImagesDir = "img"    // where bytes are written, relative to cwd
	client.ImagesRef = "../img" // how posts/{id}.html must refer to them

	html := fmt.Sprintf(`<img src="%s/photo.jpg">`, srv.URL)
	result := downloadImages(context.Background(), client, html)

	if !strings.Contains(result, `src="../img/`) {
		t.Errorf("src not written relative to the document dir: %s", result)
	}
	if strings.Contains(result, `src="img/`) {
		t.Errorf("src still cwd-relative (the bug): %s", result)
	}
	// The prefix must not affect where bytes actually land.
	entries, err := os.ReadDir("img")
	if err != nil || len(entries) != 1 {
		t.Fatalf("ReadDir(img) = %v entries, err=%v; want 1 file under ImagesDir", len(entries), err)
	}
	// And the src must point at the file that exists, once resolved from posts/.
	name := entries[0].Name()
	if !strings.Contains(result, "../img/"+name) {
		t.Errorf("src does not name the downloaded file %s: %s", name, result)
	}
}

// TestDownloadImagesRefDefaultsToDir pins the back-compat path: library users
// who never set ImagesRef keep the old ImagesDir-relative behaviour.
func TestDownloadImagesRefDefaultsToDir(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(testPNG)
	}))
	defer srv.Close()

	t.Chdir(t.TempDir())
	client := newTestClient(srv.URL)
	client.ImagesDir = "img" // ImagesRef deliberately left empty

	result := downloadImages(context.Background(), client, fmt.Sprintf(`<img src="%s/p.jpg">`, srv.URL))
	if !strings.Contains(result, `src="img/`) {
		t.Errorf("empty ImagesRef should fall back to ImagesDir: %s", result)
	}
}

func TestDownloadImagesSkipsDataURI(t *testing.T) {
	// data: URIs would otherwise burn maxRetries x exponential backoff against
	// an unsupported scheme. Test that they're filtered out before any GET.
	var requestCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.Write(testPNG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := newTestClient(srv.URL)
	client.ImagesDir = dir

	html := `<img src="data:image/png;base64,iVBORw0KGgo=">` +
		`<img src="javascript:alert(1)">` +
		fmt.Sprintf(`<img src="%s/real.jpg">`, srv.URL)
	result := downloadImages(context.Background(), client, html)

	if got := requestCount.Load(); got != 1 {
		t.Errorf("made %d HTTP requests, want 1 (only real.jpg)", got)
	}
	// data: and javascript: URLs must remain unchanged (we don't touch them).
	if !strings.Contains(result, "data:image/png;base64") {
		t.Errorf("data: URI was unexpectedly stripped: %s", result)
	}
	if !strings.Contains(result, "javascript:alert(1)") {
		t.Errorf("javascript: URL was unexpectedly stripped: %s", result)
	}
}

func TestDownloadImagesDedupsDuplicateSrc(t *testing.T) {
	// Two <img src="X"> in one post must fetch X once, not race on the same
	// temp file. Both <img> tags must end up rewritten to the same local path.
	var requestCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(testPNG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := newTestClient(srv.URL)
	client.ImagesDir = dir

	html := fmt.Sprintf(`<img src="%s/dup.jpg"><p>x</p><img src="%s/dup.jpg">`, srv.URL, srv.URL)
	result := downloadImages(context.Background(), client, html)

	if got := requestCount.Load(); got != 1 {
		t.Errorf("made %d HTTP requests, want 1 (duplicate src deduped)", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("downloaded %d files, want 1", len(entries))
	}
	// Both <img> tags should have been rewritten — count occurrences of the
	// local path; the original server URL must be gone.
	if strings.Contains(result, srv.URL) {
		t.Errorf("server URL still present after rewrite: %s", result)
	}
	if c := strings.Count(result, `src="`+client.imageReference(entries[0].Name())+`"`); c != 2 {
		t.Errorf("expected both <img> rewritten to local path, found %d (result: %s)", c, result)
	}
}

func TestDownloadImagesSkipsOnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing.jpg":
			http.NotFound(w, r)
		case "/error.jpg":
			fmt.Fprint(w, "<html>image host error</html>")
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := newTestClient(srv.URL)
	client.ImagesDir = dir

	html := fmt.Sprintf(`<img src="%s/missing.jpg"><img src="%s/error.jpg"><img src="%s/empty.jpg">`, srv.URL, srv.URL, srv.URL)
	archive := newImageArchive(client, "")
	defer archive.close()
	result, failed := archive.rewriteBody(context.Background(), html)
	if !failed || strings.Count(result, srv.URL) != 3 {
		t.Errorf("expected three remote links and a failure flag, got %s (failed=%t)", result, failed)
	}
	if files, err := os.ReadDir(dir); len(files) != 0 || err != nil {
		t.Fatalf("saved files = %v, err = %v", files, err)
	}
}

func TestParsePostArchivesAlternateBodyAndResponsiveImages(t *testing.T) {
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/photo.png":
			downloads.Add(1)
			w.Write(testPNG)
		case "/large.jpg":
			downloads.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			fmt.Fprint(w, `<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"/>`)
		default:
			fmt.Fprint(w, `<h1>test</h1><div class="b-singlepost-body entry-content">
				<picture><source srcset="/photo.png 640w, /large.jpg 960w">
				<img data-src="../photo.png" srcset="data:image/png;base64,AAAA 1x, /large.jpg 2x"></picture>
				</div>`)
		}
	}))
	defer srv.Close()
	client := newTestClient(srv.URL + "/%s")
	client.ImagesDir = t.TempDir()
	client.ImagesRef = "../img #100%"
	post, err := ParsePost(context.Background(), client, "testuser", 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`src="../img%20%23100%25/`, `.svg 960w`, `.svg 2x`, `data:image/png;base64,AAAA 1x`} {
		if !strings.Contains(post.Body, want) {
			t.Errorf("body missing %q: %s", want, post.Body)
		}
	}
	if post.HasMissingImages() || downloads.Load() != 2 {
		t.Fatalf("missing=%t downloads=%d, want complete after two downloads", post.HasMissingImages(), downloads.Load())
	}
}

func TestDownloadImagesProtocolRelative(t *testing.T) {
	// //host/pic.jpg must be fetched over https, not silently skipped. Needs a
	// TLS server because the URL is normalized to https://.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(testPNG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := &Client{http: srv.Client(), baseURL: srv.URL, retryBackoff: time.Millisecond, HTTPConcurrency: 4, ImagesDir: dir}

	host := strings.TrimPrefix(srv.URL, "https://")
	html := fmt.Sprintf(`<img src="//%s/pic.jpg">`, host)
	result := downloadImages(context.Background(), client, html)

	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("downloaded %d files, want 1 (protocol-relative URL must be fetched)", len(entries))
	}
	if strings.Contains(result, "//"+host) {
		t.Errorf("protocol-relative src was not rewritten: %s", result)
	}
}

func TestDownloadImagesReusesRenamedExtension(t *testing.T) {
	// Extension-less URL saved as its real (PNG) extension on the first run. A
	// second run must reuse that file, not re-download because the skip-check
	// only stats the guessed .jpg name.
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(testPNG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := newTestClient(srv.URL)
	client.ImagesDir = dir

	html := fmt.Sprintf(`<img src="%s/image?id=42">`, srv.URL)
	downloadImages(context.Background(), client, html) // downloads, renames .jpg -> .png
	downloadImages(context.Background(), client, html) // must reuse the .png

	if got := n.Load(); got != 1 {
		t.Errorf("downloads = %d, want 1 (second run must reuse the renamed file)", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("files on disk = %d, want 1", len(entries))
	}
}

func TestParsePostBodyFormats(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, testPostHTML)
	}))
	defer srv.Close()

	cases := []struct {
		format       string
		wantContains string
	}{
		{FormatText, "Hello world"},
		{FormatMarkdown, "Hello world"},
		{FormatHTML, "<p>Hello world</p>"},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			client := newTestClient(srv.URL)
			client.baseURL = srv.URL + "/%s"
			client.BodyFormat = tc.format
			post, err := ParsePost(context.Background(), client, "testuser", 1)
			if err != nil {
				t.Fatalf("ParsePost: %v", err)
			}
			if !strings.Contains(post.Body, tc.wantContains) {
				t.Errorf("format %s: body = %q, want to contain %q", tc.format, post.Body, tc.wantContains)
			}
		})
	}
}

func TestParseCommentsBodyFormat(t *testing.T) {
	// Comment bodies must honour BodyFormat too, not stay raw HTML.
	comment := `{"article":"<b>bold</b> reply","uname":"u","dname":"U","talkid":1,"dtalkid":10,"level":1,"loaded":1,"ctime":"","ctime_ts":0,"deleted":0}`
	page := threadJSON(1, comment)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, page)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"
	client.BodyFormat = FormatMarkdown

	tree, err := ParseComments(context.Background(), client, "u", 1)
	if err != nil {
		t.Fatalf("ParseComments: %v", err)
	}
	if len(tree) != 1 {
		t.Fatalf("roots = %d, want 1", len(tree))
	}
	if tree[0].Body != "**bold** reply" {
		t.Errorf("comment body = %q, want %q", tree[0].Body, "**bold** reply")
	}
}

// --- FindFirstPostID tests ---

func TestFindFirstPostID(t *testing.T) {
	// Simulate journal where posts exist at IDs >= 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "HEAD" {
			http.NotFound(w, r)
			return
		}
		// Extract ID from path like /testuser/NNN.html
		base := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/testuser/"), ".html")
		id, _ := strconv.Atoi(base)
		if id >= 200 {
			w.WriteHeader(200)
		} else {
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	id, err := FindFirstPostID(context.Background(), client, "testuser")
	if err != nil {
		t.Fatalf("FindFirstPostID: %v", err)
	}
	// Should find 200 via binary search between 128 and 256
	if id != 200 {
		t.Errorf("first post = %d, want 200", id)
	}
}

func TestFindFirstPostIDNoPosts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	_, err := FindFirstPostID(context.Background(), client, "testuser")
	if err == nil {
		t.Error("expected error for empty journal")
	}
}

// --- Journal tests ---

func TestParseJournal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()

		// Index pages (have skip param, no .html in path)
		if query.Get("skip") != "" {
			skip := query.Get("skip")
			if skip == "0" {
				fmt.Fprint(w, `<html><body>
					<a href="/111.html">Post 1</a>
					<a href="/222.html">Post 2</a>
				</body></html>`)
				return
			}
			fmt.Fprint(w, `<html><body></body></html>`)
			return
		}

		// Comment pages
		if query.Get("format") == "light" {
			fmt.Fprint(w, testCommentsHTML(1, 1))
			return
		}

		// Post pages
		fmt.Fprint(w, testPostHTML)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	var posts []*Post
	err := ParseJournal(context.Background(), client, "testuser", false, func(p *Post) error {
		posts = append(posts, p)
		return nil
	})
	if err != nil {
		t.Fatalf("ParseJournal: %v", err)
	}
	if len(posts) != 2 {
		t.Fatalf("posts = %d, want 2", len(posts))
	}
	if posts[0].ID != 111 {
		t.Errorf("posts[0].ID = %d, want 111", posts[0].ID)
	}
	if posts[1].ID != 222 {
		t.Errorf("posts[1].ID = %d, want 222", posts[1].ID)
	}
	if posts[0].Title != "Test Post Title" {
		t.Errorf("posts[0].Title = %q", posts[0].Title)
	}
}

func TestParseJournalWithComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()

		if query.Get("skip") != "" {
			if query.Get("skip") == "0" {
				fmt.Fprint(w, `<html><body><a href="/111.html">Post</a></body></html>`)
				return
			}
			fmt.Fprint(w, `<html><body></body></html>`)
			return
		}

		if serveThreads(w, r) {
			return
		}

		fmt.Fprint(w, testPostHTML)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	var posts []*Post
	err := ParseJournal(context.Background(), client, "testuser", true, func(p *Post) error {
		posts = append(posts, p)
		return nil
	})
	if err != nil {
		t.Fatalf("ParseJournal: %v", err)
	}
	if len(posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(posts))
	}
	if n := CountComments(posts[0].Comments); n != 5 {
		t.Errorf("comments = %d, want 5", n)
	}
}

func TestFetchPostIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("skip") != "" {
			skip := query.Get("skip")
			if skip == "0" {
				// Newest first (LJ order)
				fmt.Fprint(w, `<html><body>
					<a href="/333.html">Post 3</a>
					<a href="/222.html">Post 2</a>
					<a href="/111.html">Post 1</a>
				</body></html>`)
				return
			}
			fmt.Fprint(w, `<html><body></body></html>`)
			return
		}
		fmt.Fprint(w, testPostHTML)
	}))
	defer srv.Close()

	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"

	index, err := FetchPostIndex(context.Background(), client, "testuser")
	if err != nil {
		t.Fatalf("FetchPostIndex: %v", err)
	}
	// Should be reversed to chronological: 111, 222, 333
	if len(index) != 3 {
		t.Fatalf("index = %v, want 3 elements", index)
	}
	if index[0] != 111 || index[1] != 222 || index[2] != 333 {
		t.Errorf("index = %v, want [111 222 333]", index)
	}
}

// TestParseCommentsDownloadsImages: with ImagesDir set, images embedded in
// comment bodies are downloaded and their src rewritten, same as post bodies.
func TestParseCommentsDownloadsImages(t *testing.T) {
	var images atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pic.png" {
			images.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Write(testPNG)
			return
		}
		// __rpc_get_thread page: one comment whose article embeds an image.
		// The image URL is built from r.Host so the handler needs no closure
		// over the server URL.
		imgURL := "http://" + r.Host + "/pic.png"
		fmt.Fprint(w, threadJSON(1, fmt.Sprintf(`{"article":"look: <img src='%s'>","userpic":"/pic.png","uname":"u1","dname":"User One","talkid":100,"dtalkid":1000,"level":1,"loaded":1,"ctime":"January 1 2020, 12:00:00 UTC","ctime_ts":1577836800,"deleted":0}`, imgURL)))
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"
	client.ImagesDir = dir

	comments, err := ParseComments(context.Background(), client, "testuser", 1)
	if err != nil {
		t.Fatalf("ParseComments: %v", err)
	}
	if len(comments) != 1 {
		t.Fatalf("got %d comments, want 1", len(comments))
	}
	body := comments[0].Body
	if strings.Contains(body, srv.URL) {
		t.Errorf("comment body still points at the remote URL: %s", body)
	}
	if !strings.Contains(body, filepath.ToSlash(dir)) {
		t.Errorf("comment body missing local dir %s: %s", filepath.ToSlash(dir), body)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("downloaded %d files, want 1", len(entries))
	}
	if filepath.Ext(entries[0].Name()) != ".png" {
		t.Errorf("downloaded file = %s, want .png extension", entries[0].Name())
	}
	if got, want := comments[0].Userpic, client.imageReference(entries[0].Name()); got != want {
		t.Errorf("avatar = %q, want %q", got, want)
	}
	if images.Load() != 1 {
		t.Errorf("image requests = %d, want 1 for inline image and avatar", images.Load())
	}
}

// TestParseCommentsTextSkipsImageDownload: FormatText discards markup, so
// comment images must not be fetched at all.
func TestParseCommentsTextSkipsImageDownload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pic.png" {
			t.Error("image fetched despite FormatText")
			return
		}
		imgURL := "http://" + r.Host + "/pic.png"
		fmt.Fprint(w, threadJSON(1, fmt.Sprintf(`{"article":"look: <img src='%s'>","uname":"u1","dname":"User One","talkid":100,"dtalkid":1000,"level":1,"loaded":1,"ctime":"January 1 2020, 12:00:00 UTC","ctime_ts":1577836800,"deleted":0}`, imgURL)))
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"
	client.ImagesDir = dir
	client.BodyFormat = FormatText

	comments, err := ParseComments(context.Background(), client, "testuser", 1)
	if err != nil {
		t.Fatalf("ParseComments: %v", err)
	}
	if len(comments) != 1 {
		t.Fatalf("got %d comments, want 1", len(comments))
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("no files should be downloaded for FormatText, got %d", len(entries))
	}
}
