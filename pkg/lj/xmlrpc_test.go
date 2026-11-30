package lj

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeXMLRPC serves LJ.XMLRPC.getevents lastn over posts the way LiveJournal
// does: newest first, at most 50 per call, beforedate exclusive, non-ASCII
// strings base64-encoded, and a fault for an unknown journal.
type fakeXMLRPC struct {
	journal       string
	posts         []PostMeta
	ascendingTies bool
	calls         atomic.Int32
}

var beforeRe = regexp.MustCompile(`<name>beforedate</name><value><string>([^<]*)</string>`)

func (f *fakeXMLRPC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	body, _ := io.ReadAll(r.Body)
	req := string(body)
	if r.Method != http.MethodPost || !strings.Contains(req, "LJ.XMLRPC.getevents") {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !strings.Contains(req, "<name>usejournal</name><value><string>"+f.journal+"</string>") {
		fmt.Fprint(w, `<?xml version="1.0"?><methodResponse><fault><value><struct>
<member><name>faultString</name><value><string>Unknown journal</string></value></member>
<member><name>faultCode</name><value><int>206</int></value></member>
</struct></value></fault></methodResponse>`)
		return
	}
	before := ""
	if m := beforeRe.FindStringSubmatch(req); m != nil {
		before = m[1]
	}
	sorted := slices.Clone(f.posts)
	slices.SortFunc(sorted, func(a, b PostMeta) int {
		if c := strings.Compare(b.Time, a.Time); c != 0 {
			return c
		}
		if f.ascendingTies {
			return a.ID - b.ID
		}
		return b.ID - a.ID
	})
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><methodResponse><params><param><value><struct><member><name>events</name><value><array><data>`)
	n := 0
	for _, p := range sorted {
		if before != "" && p.Time >= before {
			continue
		}
		if n == xmlrpcPageSize {
			break
		}
		n++
		subject := fmt.Sprintf("<string>%s</string>", p.Subject)
		if strings.ContainsFunc(p.Subject, func(r rune) bool { return r > 127 }) {
			subject = "<base64>" + base64.StdEncoding.EncodeToString([]byte(p.Subject)) + "</base64>"
		}
		fmt.Fprintf(&b, `<value><struct>
<member><name>itemid</name><value><int>%d</int></value></member>
<member><name>anum</name><value><int>%d</int></value></member>
<member><name>ditemid</name><value><int>%d</int></value></member>
<member><name>eventtime</name><value><string>%s</string></value></member>
<member><name>reply_count</name><value><int>%d</int></value></member>
<member><name>subject</name><value>%s</value></member>
<member><name>event</name><value><string>Body</string></value></member>
</struct></value>`, p.ID/256, p.ID%256, p.ID, p.Time, p.ReplyCount, subject)
	}
	b.WriteString(`</data></array></value></member></struct></value></param></params></methodResponse>`)
	fmt.Fprint(w, b.String())
}

// fakePosts makes n posts one hour apart, oldest first, IDs ascending.
func fakePosts(n int) []PostMeta {
	start := time.Date(2005, 1, 1, 0, 0, 0, 0, time.UTC)
	posts := make([]PostMeta, n)
	for i := range posts {
		posts[i] = PostMeta{
			ID:         (i + 1) * 256,
			Time:       start.Add(time.Duration(i) * time.Hour).Format(eventTimeLayout),
			ReplyCount: i % 3,
			Subject:    fmt.Sprintf("post %d", i+1),
		}
	}
	return posts
}

func newXMLRPCClient(t *testing.T, f *fakeXMLRPC) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL)
	c.baseURL = srv.URL + "/%s"
	c.xmlrpcURL = srv.URL + "/interface/xmlrpc"
	return c
}

func TestWalkPostIndexPagesWholeJournal(t *testing.T) {
	posts := fakePosts(120)
	// Three posts share the second that straddles the first page boundary
	// (newest-first positions 49-51): an exclusive beforedate would skip the
	// ones that didn't fit on page one.
	for i := 68; i <= 70; i++ {
		posts[i].Time = posts[70].Time
	}
	posts[119].Subject = "Последний пост"
	f := &fakeXMLRPC{journal: "testuser", posts: posts, ascendingTies: true}
	client := newXMLRPCClient(t, f)

	var got []PostMeta
	if err := WalkPostIndex(context.Background(), client, "testuser", func(m PostMeta) bool {
		got = append(got, m)
		return true
	}); err != nil {
		t.Fatalf("WalkPostIndex: %v", err)
	}
	if len(got) != 120 {
		t.Fatalf("got %d posts, want 120", len(got))
	}
	seen := map[int]bool{}
	for i, m := range got {
		if seen[m.ID] {
			t.Fatalf("post %d delivered twice", m.ID)
		}
		seen[m.ID] = true
		if i > 0 && comparePostDates(got[i-1], m) > 0 {
			t.Fatalf("not newest-first at %d: %+v after %+v", i, m, got[i-1])
		}
	}
	newest := got[0]
	if newest.ID != 120*256 || newest.Subject != "Последний пост" || newest.ReplyCount != 119%3 {
		t.Errorf("newest = %+v", newest)
	}
	// 120 posts / 50 per page = 3 pages, plus the two that confirm the end.
	if n := f.calls.Load(); n > 6 {
		t.Errorf("calls = %d, want <= 6", n)
	}
}

func TestWalkPostIndexStopsEarly(t *testing.T) {
	f := &fakeXMLRPC{journal: "testuser", posts: fakePosts(200)}
	client := newXMLRPCClient(t, f)

	n := 0
	if err := WalkPostIndex(context.Background(), client, "testuser", func(PostMeta) bool {
		n++
		return n < 10
	}); err != nil {
		t.Fatalf("WalkPostIndex: %v", err)
	}
	if n != 10 || f.calls.Load() != 1 {
		t.Errorf("visited %d posts in %d calls, want 10 in 1", n, f.calls.Load())
	}
}

func TestWalkPostIndexEmptyFirstPageNeedsFallback(t *testing.T) {
	f := &fakeXMLRPC{journal: "testuser"}
	client := newXMLRPCClient(t, f)
	err := WalkPostIndex(context.Background(), client, "testuser", func(PostMeta) bool {
		t.Error("fn called for an empty journal")
		return true
	})
	if !errors.Is(err, ErrIncompletePostIndex) {
		t.Fatalf("err = %v, want incomplete index error", err)
	}
}

func TestWalkPostIndexReportsSaturatedTimestamp(t *testing.T) {
	posts := fakePosts(52)
	for i := range posts[:51] {
		posts[i].Time = posts[50].Time
	}
	client := newXMLRPCClient(t, &fakeXMLRPC{journal: "testuser", posts: posts})
	var seen []int
	err := WalkPostIndex(context.Background(), client, "testuser", func(m PostMeta) bool {
		seen = append(seen, m.ID)
		return true
	})
	if !errors.Is(err, ErrIncompletePostIndex) || !slices.Equal(seen, []int{posts[51].ID}) {
		t.Fatalf("seen %v, err = %v; want only the newer post and an incomplete index error", seen, err)
	}
}

func TestWalkPostIndexFault(t *testing.T) {
	f := &fakeXMLRPC{journal: "testuser", posts: fakePosts(3)}
	client := newXMLRPCClient(t, f)
	err := WalkPostIndex(context.Background(), client, "nosuchuser", func(PostMeta) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "fault 206") {
		t.Fatalf("err = %v, want fault 206", err)
	}
}

func TestWalkPostIndexDisabled(t *testing.T) {
	client := newTestClient("http://unused")
	err := WalkPostIndex(context.Background(), client, "testuser", func(PostMeta) bool { return true })
	if !errors.Is(err, ErrNoXMLRPC) {
		t.Fatalf("err = %v, want ErrNoXMLRPC", err)
	}
}

func TestFetchFullPostIndexUsesXMLRPC(t *testing.T) {
	f := &fakeXMLRPC{journal: "testuser", posts: fakePosts(75)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/interface/xmlrpc" {
			f.ServeHTTP(w, r)
			return
		}
		t.Errorf("archive page fetched despite a working XML-RPC index: %s", r.URL)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"
	client.xmlrpcURL = srv.URL + "/interface/xmlrpc"

	ids, err := FetchFullPostIndex(context.Background(), client, "testuser")
	if err != nil {
		t.Fatalf("FetchFullPostIndex: %v", err)
	}
	if len(ids) != 75 || !slices.IsSorted(ids) || ids[0] != 256 {
		t.Errorf("ids = %d entries (first %v), want 75 ascending from 256", len(ids), ids[:min(3, len(ids))])
	}
}

func TestFetchFullPostIndexFallsBackToArchives(t *testing.T) {
	f := &fakeXMLRPC{journal: "someoneelse"} // faults for testuser
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/interface/xmlrpc" {
			f.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/testuser/2010/03/" {
			fmt.Fprint(w, `<html><body><a href="/777.html">x</a></body></html>`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := newTestClient(srv.URL)
	client.baseURL = srv.URL + "/%s"
	client.xmlrpcURL = srv.URL + "/interface/xmlrpc"

	ids, err := FetchFullPostIndex(context.Background(), client, "testuser")
	if err != nil {
		t.Fatalf("FetchFullPostIndex: %v", err)
	}
	if !slices.Equal(ids, []int{777}) {
		t.Errorf("ids = %v, want [777] from the archive walk", ids)
	}
}

func TestSetBaseURLDisablesXMLRPC(t *testing.T) {
	c := NewClient()
	if c.xmlrpcURL == "" {
		t.Fatal("NewClient: XML-RPC index disabled by default")
	}
	c.SetBaseURL("http://mirror.example/%s")
	if c.xmlrpcURL != "" {
		t.Error("SetBaseURL kept the livejournal.com XML-RPC endpoint for a mirror")
	}
	c.SetXMLRPCURL("http://mirror.example/interface/xmlrpc")
	if c.xmlrpcURL != "http://mirror.example/interface/xmlrpc" {
		t.Error("SetXMLRPCURL not applied")
	}
}
