package lj

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/sync/errgroup"
)

var (
	// postLinkRe matches a post-id .html segment, anchored on .html$ (with
	// optional ? query) so /tag/foo.html and bare /N stop matching. Cross-journal
	// and /tag/ hrefs are filtered inline in ParseJournalIndex before this is applied.
	postLinkRe     = regexp.MustCompile(`/(\d+)\.html(?:\?|$)`)
	sitePageMarker = []byte("Site.page = ")
)

// ParsePost fetches one LiveJournal post by (user, id) and returns the parsed
// [Post]. Populates Title, Author, Date, Body, Tags, ReplyCount, and OG. Comments are
// NOT populated — call ParseComments separately and stitch the result into
// post.Comments. Body format follows client.BodyFormat (default HTML); when
// client.ImagesDir is non-empty, inline <img> URLs are downloaded into that
// directory and src attributes rewritten to local paths. Image download is
// skipped for FormatText (the rewritten src would be discarded by the
// plain-text conversion anyway).
func ParsePost(ctx context.Context, client *Client, user string, id int) (*Post, error) {
	resp, err := client.Get(ctx, client.postURL(user, id))
	if err != nil {
		return nil, fmt.Errorf("fetch post: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read post: %w", err)
	}

	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("parse HTML: %w", err)
	}

	post := &Post{
		ID:     id,
		URL:    client.postURL(user, id),
		Author: user,
	}

	// The byline can contain both the poster and the destination community.
	// Scope the lookup to the entry header so names in the body or replies
	// cannot override the author.
	byline := doc.Find(".aentry-head__userpanel .aentry-head__username .ljuser, .b-singlepost-author .b-singlepost-author-user .ljuser").
		Not(".i-ljuser-type-C").First()
	if author := strings.TrimSpace(byline.AttrOr("data-ljuser", byline.AttrOr("lj:user", ""))); author != "" {
		post.Author = author
	}

	if sp, err := extractSitePage(body); err != nil {
		client.log().Warn("extract Site.page failed", "user", user, "id", id, "err", err)
	} else if sp.ReplyCount != nil && *sp.ReplyCount >= 0 {
		post.ReplyCount = *sp.ReplyCount
		post.replyCountKnown = true
	}

	post.Title = strings.TrimSpace(doc.Find("h1.aentry-post__title").Text())
	if post.Title == "" {
		post.Title = strings.TrimSpace(doc.Find("h1").First().Text())
	}

	timeEl := doc.Find("time").First()
	post.Date = strings.TrimSpace(timeEl.Text())
	if t := ParseDate(post.Date); !t.IsZero() {
		post.DateUnix = t.Unix()
	}

	bodyEl := doc.Find("div.aentry-post__text").First()
	if bodyEl.Length() == 0 {
		bodyEl = doc.Find(".b-singlepost-body.entry-content").First()
	}
	if bodyEl.Length() > 0 {
		format := client.effectiveFormat()
		bodyHTML, _ := bodyEl.Html()
		// Skip image download for text output — the rewritten <img src> would be
		// thrown away by the plain-text conversion anyway.
		if client.ImagesDir != "" && format != FormatText {
			bodyHTML = downloadImages(ctx, client, bodyHTML)
		}
		post.Body = formatBody(format, bodyHTML)
	} else {
		// No body container on a 200 page (adult-content interstitial for logged-
		// out visitors, suspended-journal notice, or a markup change). Warn so a
		// --resume user can tell which IDs came back gutted and re-fetch them.
		client.log().Warn("post body container not found", "user", user, "id", id)
	}

	// Scope tag extraction to the dedicated tags block. The whole .aentry-post
	// article also contains the body, so a /tag/ link written inside the post
	// text ("see my posts tagged X") must NOT leak into Post.Tags. .aentry-tags
	// is current LJ markup; .aentry-post__tags covers older/styled pages.
	var tags []string
	doc.Find(".aentry-tags a[href*='/tag/'], .aentry-post__tags a[href*='/tag/']").Each(func(_ int, s *goquery.Selection) {
		if tag := strings.TrimSpace(s.Text()); tag != "" {
			tags = append(tags, tag)
		}
	})
	post.Tags = tags

	og := &OGMeta{}
	og.Title, _ = doc.Find(`meta[property="og:title"]`).Attr("content")
	og.Description, _ = doc.Find(`meta[property="og:description"]`).Attr("content")
	og.Image, _ = doc.Find(`meta[property="og:image"]`).Attr("content")
	if og.Title != "" || og.Description != "" || og.Image != "" {
		post.OG = og
	}

	return post, nil
}

// extractSitePage finds the real Site.page object. The literal "Site.page = "
// can appear earlier in the document inside the rendered post body (e.g. a post
// quoting LJ's own JS), so we can't just take the first occurrence. We brace-
// match every occurrence, JSON-decode the candidates, and keep the one with the
// most comments — the genuine comments script — breaking ties toward the later
// occurrence (it follows the body).
func extractSitePage(html []byte) (*sitePage, error) {
	var best *sitePage
	var lastErr error
	for off := 0; ; {
		jsonBytes, next, err := extractJSONFrom(html, off)
		if err != nil {
			break // no more markers
		}
		off = next
		var sp sitePage
		if uerr := json.Unmarshal(jsonBytes, &sp); uerr != nil {
			lastErr = fmt.Errorf("parse Site.page JSON: %w", uerr)
			continue
		}
		if best == nil || len(sp.Comments) >= len(best.Comments) {
			spCopy := sp
			best = &spCopy
		}
	}
	if best != nil {
		return best, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("site.page marker not found")
}

// extractJSON returns the first Site.page object (brace-matched). Retained for
// the brace-matcher unit tests; extractSitePage uses extractJSONFrom to scan
// all occurrences.
func extractJSON(html []byte) ([]byte, error) {
	js, _, err := extractJSONFrom(html, 0)
	return js, err
}

// extractJSONFrom brace-matches the Site.page object at the first marker at or
// after `from`, returning the JSON bytes and the offset just past that marker
// (so the caller can resume scanning for later occurrences).
func extractJSONFrom(html []byte, from int) (js []byte, next int, err error) {
	rel := bytes.Index(html[from:], sitePageMarker)
	if rel == -1 {
		return nil, 0, fmt.Errorf("site.page marker not found")
	}
	idx := from + rel
	next = idx + len(sitePageMarker)
	start := bytes.IndexByte(html[idx:], '{')
	if start == -1 {
		return nil, next, fmt.Errorf("no opening brace after Site.page")
	}
	start += idx

	depth := 0
	inString := false
	escape := false
	for i := start; i < len(html); i++ {
		ch := html[i]
		if escape {
			escape = false
			continue
		}
		if ch == '\\' && inString {
			escape = true
			continue
		}
		if ch == '"' {
			inString = !inString
			continue
		}
		if inString {
			continue
		}
		switch ch {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return html[start : i+1], next, nil
			}
		}
	}
	return nil, next, fmt.Errorf("unmatched braces in Site.page")
}

// imageExts is the set of image file extensions we recognise, in the order
// findExistingImage probes them (.jpg first — it's the default guess).
var imageExts = []string{".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif", ".bmp"}

// imageExtAllowlist is imageExts as a set: extensions accepted verbatim from
// the URL path. Anything outside is treated as missing-extension (guessed) so
// the Content-Type fallback can correct it. Also caps weird URLs like
// /foo.<1MB-of-junk> from producing pathological filenames.
var imageExtAllowlist = func() map[string]bool {
	m := make(map[string]bool, len(imageExts))
	for _, e := range imageExts {
		m[e] = true
	}
	return m
}()

// downloadImages finds all <img src> in HTML, downloads images concurrently
// into client.ImagesDir, and rewrites src to client.imagesRef()/{name} so the
// resulting HTML resolves to the downloaded copy when opened in a browser.
// Skips data:/javascript:/vbscript: URIs and non-http(s) URLs so they don't
// burn retries against an unsupported scheme.
func downloadImages(ctx context.Context, client *Client, html string) string {
	// Fast path: most comment bodies (and many posts) carry no images at all —
	// skip the DOM parse and image-dir setup entirely.
	if !strings.Contains(strings.ToLower(html), "<img") {
		return html
	}
	log := client.log()
	if err := os.MkdirAll(client.ImagesDir, 0755); err != nil {
		log.Warn("mkdir failed", "dir", client.ImagesDir, "err", err)
		return html
	}

	root, err := os.OpenRoot(client.ImagesDir)
	if err != nil {
		log.Warn("open root failed", "dir", client.ImagesDir, "err", err)
		return html
	}
	defer root.Close()

	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<div>" + html + "</div>"))
	if err != nil {
		return html
	}

	type job struct {
		sels       []*goquery.Selection // all <img> with this src — share one download
		fetchURL   string               // URL to GET (// normalized to https:)
		filename   string
		hash       string
		extGuessed bool // true when URL had no extension; name comes from Content-Type
		resolved   bool // already on disk from a prior run — skip download, just rewrite
	}
	var jobs []job
	bySrc := map[string]int{} // cleaned src → jobs index (dedup so duplicate <img> don't race)
	doc.Find("img[src]").Each(func(_ int, s *goquery.Selection) {
		// Browsers tolerate leading/trailing whitespace in src; hand-written old
		// posts contain it. Trim before parsing or url.Parse rejects it.
		rawSrc, _ := s.Attr("src")
		src := strings.TrimSpace(rawSrc)
		if src == "" {
			return
		}
		// Dedup: multiple <img src=X> in the same post download once.
		if idx, ok := bySrc[src]; ok {
			jobs[idx].sels = append(jobs[idx].sels, s)
			return
		}
		// Hard-block embedded/dangerous schemes before any network work.
		lower := strings.ToLower(src)
		if strings.HasPrefix(lower, "data:") ||
			strings.HasPrefix(lower, "javascript:") ||
			strings.HasPrefix(lower, "vbscript:") {
			return
		}
		// Protocol-relative URLs (//host/pic.jpg) were a common embedding style
		// in 2010s posts and carry their host — fetch them over https rather than
		// silently dropping the image and leaving a file:// -breaking src.
		fetchURL := src
		if strings.HasPrefix(src, "//") {
			fetchURL = "https:" + src
		}
		u, err := url.Parse(fetchURL)
		if err != nil {
			return
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return // skip bare-relative or unsupported-scheme URLs
		}
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(src)))[:16]
		ext := strings.ToLower(path.Ext(u.Path))
		guessed := false
		// Apply an allowlist — anything weird gets its name from the response
		// Content-Type instead, so we never end up with {hash}.html /
		// {hash}.<1MB-of-junk> / {hash}.exe on disk. Allowlist also caps
		// length implicitly (longest entry is ".jpeg").
		if !imageExtAllowlist[ext] {
			ext = ".jpg"
			guessed = true
		}
		filename := hash + ext
		resolved := false
		// A prior run (or another body processed earlier in this run) may have
		// saved this extension-less image under its real extension. Probe known
		// siblings so it isn't re-downloaded forever.
		if guessed {
			if existing := findExistingImage(root, hash); existing != "" {
				filename = existing
				resolved = true
			}
		}
		bySrc[src] = len(jobs)
		jobs = append(jobs, job{
			sels:       []*goquery.Selection{s},
			fetchURL:   fetchURL,
			filename:   filename,
			hash:       hash,
			extGuessed: guessed && !resolved,
			resolved:   resolved,
		})
	})

	// Download concurrently — bounded by client.HTTPConcurrency, which matches
	// the Transport's MaxConnsPerHost so we don't queue more sockets than exist.
	// Each goroutine writes only to its own index in ok[]/jobs[], so no mutex
	// is needed.
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(client.concurrency())
	ok := make([]bool, len(jobs))
	for i, j := range jobs {
		if j.resolved {
			ok[i] = true // already on disk from a prior run; just rewrite the src
			continue
		}
		eg.Go(func() error {
			if !j.extGuessed {
				if _, err := client.downloadInto(ectx, root, j.fetchURL, j.filename); err != nil {
					log.Warn("image download failed", "url", j.fetchURL, "err", err)
					return nil
				}
				ok[i] = true
				return nil
			}
			// Extension-less URL: pick the final name from the response
			// Content-Type BEFORE the tmp file is promoted, so the image never
			// exists on disk under a wrong name. Concurrent downloads of the
			// same URL (e.g. from comment pages fetched in parallel) then
			// converge on the same final name instead of racing a rename.
			reuse := ""
			final, err := client.downloadIntoAs(ectx, root, j.fetchURL,
				func() (int64, bool) {
					// Another concurrently-processed body may have completed
					// this image under any known extension — reuse it.
					if name := findExistingImage(root, j.hash); name != "" {
						reuse = name
						return 1, true
					}
					return 0, false
				},
				func(ct string) string {
					if ext := extFromContentType(ct); ext != "" {
						return j.hash + ext
					}
					return j.filename // default {hash}.jpg guess
				},
			)
			if err != nil {
				log.Warn("image download failed", "url", j.fetchURL, "err", err)
				return nil
			}
			switch {
			case final != "":
				jobs[i].filename = final
			case reuse != "":
				jobs[i].filename = reuse
			}
			ok[i] = true
			return nil
		})
	}
	_ = eg.Wait()

	// Rewrite src after all downloads settle (goquery mutation isn't goroutine-safe).
	okCount := 0
	for i := range jobs {
		if !ok[i] {
			continue
		}
		okCount++
		// imagesRef, not ImagesDir: the src has to resolve relative to wherever
		// this body gets saved, which only the caller knows (see Client.ImagesRef).
		newSrc := filepath.ToSlash(filepath.Join(client.imagesRef(), jobs[i].filename))
		for _, sel := range jobs[i].sels {
			sel.SetAttr("src", newSrc)
		}
	}
	if len(jobs) > 0 {
		log.Debug("image download summary", "total", len(jobs), "ok", okCount, "failed", len(jobs)-okCount)
	}

	result, _ := doc.Find("div").First().Html()
	return result
}

// findExistingImage returns the name of an already-downloaded image for hash,
// if any sibling {hash}.<ext> exists with non-zero size. Lets a run reuse a
// file that a prior run (or another body in this run) saved under its real
// Content-Type-derived extension instead of re-downloading it.
func findExistingImage(root *os.Root, hash string) string {
	for _, ext := range imageExts {
		name := hash + ext
		if st, err := root.Stat(name); err == nil && st.Size() > 0 {
			return name
		}
	}
	return ""
}

// extFromContentType maps a Content-Type header to a file extension.
// Returns "" when the type isn't a known image. SVG is intentionally
// excluded because RenderPost's sanitizer rejects data:image/svg URLs;
// keeping .svg files would invite confusion.
func extFromContentType(ct string) string {
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = ct[:i]
	}
	switch strings.TrimSpace(strings.ToLower(ct)) {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/avif":
		return ".avif"
	case "image/bmp", "image/x-ms-bmp":
		return ".bmp"
	}
	return ""
}

// ParsePostURL extracts (user, id) from a LiveJournal post URL. Accepts
// http:// or https:// schemes, requires a <user>.livejournal.com host (no
// lookalikes), and a numeric post ID with an optional ".html" suffix. Returns
// an error on malformed input, non-LJ hosts, or non-numeric post IDs.
func ParsePostURL(rawURL string) (user string, id int, err error) {
	rawURL = strings.TrimSpace(rawURL)
	rawURL = strings.TrimSuffix(rawURL, "/")

	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", 0, fmt.Errorf("invalid LJ URL: %s", rawURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", 0, fmt.Errorf("unsupported URL scheme %q (want http/https)", u.Scheme)
	}

	host := strings.ToLower(u.Hostname())
	const suffix = ".livejournal.com"

	// users.livejournal.com serves underscore-username journals (which can't be
	// subdomains) at the path form /<user>/<id>.html. Parse user+id from path.
	if host == "users.livejournal.com" {
		segs := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(segs) < 2 || segs[0] == "" {
			return "", 0, fmt.Errorf("invalid users.livejournal.com URL: %s", rawURL)
		}
		id, err = parsePostID(segs[len(segs)-1])
		if err != nil {
			return "", 0, err
		}
		return segs[0], id, nil
	}

	if !strings.HasSuffix(host, suffix) {
		return "", 0, fmt.Errorf("not a livejournal URL: %s", rawURL)
	}
	user = strings.TrimSuffix(host, suffix)
	if user == "" || strings.Contains(user, ".") {
		return "", 0, fmt.Errorf("not a livejournal URL: %s", rawURL)
	}
	// Reserved subdomains aren't journals — don't silently treat them as one.
	switch user {
	case "www", "users", "m", "l", "community":
		return "", 0, fmt.Errorf("not a journal subdomain: %s", host)
	}

	id, err = parsePostID(path.Base(u.Path))
	if err != nil {
		return "", 0, err
	}
	return user, id, nil
}

// parsePostID parses a trailing post-ID segment (optionally with .html) and
// rejects non-numeric or non-positive IDs.
func parsePostID(seg string) (int, error) {
	seg = strings.TrimSuffix(seg, ".html")
	id, err := strconv.Atoi(seg)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid post ID in URL: %s", seg)
	}
	return id, nil
}

// ParseJournalIndex extracts post IDs from a journal index page HTML. It keeps
// only this journal's post links: relative hrefs and absolute hrefs whose host
// equals journalHost (the form real LiveJournal actually emits —
// https://<user>.livejournal.com/<id>.html). Cross-journal sidebar links,
// /tag/ pages, and "recent comments" (?thread=) links are rejected; the latter
// point at posts from arbitrary dates and would corrupt chronological ordering.
// Pass the journal's host (see Client.journalHost); an empty journalHost falls
// back to relative-only matching.
func ParseJournalIndex(body io.Reader, journalHost string) ([]int, error) {
	doc, err := goquery.NewDocumentFromReader(body)
	if err != nil {
		return nil, fmt.Errorf("parse journal index: %w", err)
	}
	seen := make(map[int]bool)
	var ids []int
	doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		href, _ := s.Attr("href")
		u, err := url.Parse(href)
		if err != nil {
			return
		}
		// Same-journal only: relative (no host) or absolute pointing at this
		// journal's host. Foreign hosts are sidebar/cross-journal links.
		if u.Host != "" && !strings.EqualFold(u.Host, journalHost) {
			return
		}
		// Reject /tag/ pages and ?thread= "recent comments" links.
		if strings.Contains(u.Path, "/tag/") || u.Query().Has("thread") {
			return
		}
		if m := postLinkRe.FindStringSubmatch(u.Path); m != nil {
			id, _ := strconv.Atoi(m[1])
			if id > 0 && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	})
	return ids, nil
}
