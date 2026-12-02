package lj

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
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
			pageURL := post.URL
			if resp.Request != nil && resp.Request.URL != nil {
				pageURL = resp.Request.URL.String()
			}
			images := newImageArchive(client, pageURL)
			defer images.close()
			bodyHTML, post.imageDownloadFailed = images.rewriteBody(ctx, bodyHTML)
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

	if err := ctx.Err(); err != nil {
		return nil, err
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
