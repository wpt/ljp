package lj

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var testPNG = func() []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		panic(err)
	}
	return buf.Bytes()
}()

func downloadImages(ctx context.Context, client *Client, body string) string {
	archive := newImageArchive(client, "")
	defer archive.close()
	result, _ := archive.rewriteBody(ctx, body)
	return result
}

// Shared test helpers, fixtures, and clients. Lives in its own file so edits
// to integration_test.go (which is the largest test file) don't accidentally
// break unrelated tests in client_test.go, journal_test.go, parser_test.go.

const testPostHTML = `<!DOCTYPE html>
<html><head>
<meta property="og:title" content="Test Post"/>
<meta property="og:description" content="A test"/>
<meta property="og:image" content="http://example.com/img.jpg"/>
</head><body>
<article class="aentry-post">
<h1 class="aentry-post__title">Test Post Title</h1>
<time>January 15 2020, 10:30</time>
<div class="aentry-post__text aentry-post__text--view">
<p>Hello world</p>
</div>
<div class="aentry-post__tags">
<a href="/tag/test">test</a>
<a href="/tag/go">go</a>
</div>
</article>
<!-- sidebar tagcloud — must NOT bleed into Post.Tags -->
<aside class="sidebar"><a href="/tag/sidebar-noise">sidebar-noise</a></aside>
</body></html>`

// testCommentsHTML returns an LJ-style ?view=flat page. Like the real flat
// view, every comment says parent 0 / level 1 — flat pages carry bodies but no
// thread structure, which is why ParseComments only uses them as a fallback.
func testCommentsHTML(page, maxPage int) string {
	var comments string
	switch page {
	case 1:
		comments = `{"article":"first comment","uname":"user1","dname":"User One","talkid":100,"dtalkid":1000,"parent":0,"level":1,"ctime":"January 1 2020, 12:00:00 UTC","ctime_ts":1577836800,"subject":"","userpic":"","deleted":0,"loaded":1,"thread":1000},{"article":"reply","uname":"user2","dname":"User Two","talkid":101,"dtalkid":1001,"parent":0,"level":1,"ctime":"January 1 2020, 13:00:00 UTC","ctime_ts":1577840400,"subject":"re","userpic":"","deleted":0,"loaded":1,"thread":1001}`
	case 2:
		comments = `{"article":"page two comment","uname":"user3","dname":"User Three","talkid":200,"dtalkid":2000,"parent":0,"level":1,"ctime":"January 2 2020, 10:00:00 UTC","ctime_ts":1577959200,"subject":"","userpic":"","deleted":0,"loaded":1,"thread":2000}`
	default:
		comments = ""
	}

	var pageLinks string
	for i := 1; i <= maxPage; i++ {
		pageLinks += fmt.Sprintf(`<a href="?page=%d&format=light">%d</a> `, i, i)
	}

	return fmt.Sprintf(`<html><body>%s<script>Site.page = {"replycount":3,"comments":[%s]};</script></body></html>`, pageLinks, comments)
}

// threadFixture mimics the structure of a LiveJournal __rpc_get_thread reply.
//
//	1000 "first comment"            page 1
//	  1001 "reply"                  page 1
//	    1003 "deep reply"           hidden behind a "more" stub (data "1003")
//	1002 deleted, loaded 0          page 1 — kept: it has a live reply
//	  1004 "collapsed reply"        page 1 with loaded 0, body via ?thread=1004
//	1005 deleted leaf               page 1 — dropped
//	2000 "page two comment"         page 2, links through /away?to=
//
// Roots omit the "parent" key, as LJ does; ?thread= responses report levels
// relative to the expanded subtree. Pages past the last repeat it, as LJ's do.
var threadFixture = struct {
	pages   []string
	threads map[string]string
}{
	pages: []string{
		`[{"article":"first comment","uname":"user1","dname":"User One","talkid":100,"dtalkid":1000,"level":1,"loaded":1,"deleted":0,"ctime":"January 1 2020, 12:00:00 UTC","ctime_ts":1577836800},
		  {"article":"reply","uname":"user2","dname":"User Two","talkid":101,"dtalkid":1001,"parent":1000,"level":2,"loaded":1,"deleted":0,"subject":"re","ctime":"January 1 2020, 13:00:00 UTC","ctime_ts":1577840400},
		  {"type":"more","more":1,"level":3,"parent":1001,"data":"1003","ljusers":[{"username":"user4"}]},
		  {"article":"","uname":"","dname":"","talkid":102,"dtalkid":1002,"level":1,"loaded":0,"deleted":1,"ctime":null},
		  {"article":"","uname":"user5","dname":"User Five","talkid":104,"dtalkid":1004,"parent":1002,"level":2,"loaded":0,"deleted":0,"ctime":null},
		  {"article":"","uname":"","dname":"","talkid":105,"dtalkid":1005,"level":1,"loaded":0,"deleted":1}]`,
		`[{"article":"see <a href='https://www.livejournal.com/away?to=https%3A%2F%2Fexample.com%2Fa%3Fb%3D1%26c%3D2' rel='nofollow'>this</a>","uname":"user3","dname":"User Three","talkid":200,"dtalkid":2000,"level":1,"loaded":1,"deleted":0,"ctime":"January 2 2020, 10:00:00 UTC","ctime_ts":1577959200}]`,
	},
	threads: map[string]string{
		"1003": `[{"article":"deep reply","uname":"user4","dname":"User Four","talkid":103,"dtalkid":1003,"parent":1001,"level":1,"loaded":1,"deleted":0,"ctime_ts":1577844000}]`,
		"1004": `[{"article":"collapsed reply","uname":"user5","dname":"User Five","talkid":104,"dtalkid":1004,"parent":1002,"level":1,"loaded":1,"deleted":0,"ctime_ts":1577847600}]`,
	},
}

// serveThreads answers an __rpc_get_thread request from threadFixture and
// reports whether r was one. replycount counts the live comments (5).
func serveThreads(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/__rpc_get_thread") {
		return false
	}
	q := r.URL.Query()
	comments := "[]"
	if t := q.Get("thread"); t != "" {
		if c, ok := threadFixture.threads[t]; ok {
			comments = c
		}
	} else {
		page := min(queryPage(r), len(threadFixture.pages))
		comments = threadFixture.pages[page-1]
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"replycount":5,"comments":%s}`, comments)
	return true
}

// threadJSON wraps raw comment objects as a one-page __rpc_get_thread reply.
func threadJSON(replyCount int, comments ...string) string {
	return fmt.Sprintf(`{"replycount":%d,"comments":[%s]}`, replyCount, strings.Join(comments, ","))
}

// newTestClient creates a client pointing at the test server with a 1ms
// retryBackoff so retry-path tests finish instantly.
func newTestClient(serverURL string) *Client {
	return &Client{
		http:            http.DefaultClient,
		baseURL:         serverURL,
		retryBackoff:    time.Millisecond,
		HTTPConcurrency: 4,
	}
}

// queryPage extracts the ?page=N query parameter; returns 1 if missing or invalid.
func queryPage(r *http.Request) int {
	if p := r.URL.Query().Get("page"); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			return n
		}
	}
	return 1
}
