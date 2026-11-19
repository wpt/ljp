package lj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/sync/errgroup"
)

const (
	// maxCommentPages caps page walks (threaded and flat) so a server that
	// keeps inventing new comments can't spin a fetch forever.
	maxCommentPages = 1000
	// maxThreadExpansions caps the ?thread= requests spent unfolding collapsed
	// subtrees of a single post.
	maxThreadExpansions = 5000
)

// ParseComments fetches every comment of a post and returns them as a tree
// (roots in chronological order, each with its replies in Children).
//
// The primary source is LJ's __rpc_get_thread JSON endpoint with expand_all=1
// — the same call the page's "expand" links use. It is paged by root threads,
// carries fully loaded bodies plus the parent of every comment, and needs far
// fewer requests than the flat view (15 comments per page). Subtrees LJ still
// collapses behind "N more comments" stubs are unfolded with ?thread=<id>.
//
// If that endpoint is unusable for the post (non-JSON reply or an error on the
// first page), ParseComments falls back to the ?view=flat pages. The flat view
// carries every comment body but no parent links — LJ reports parent 0 for all
// of them — so the fallback result is a flat list of roots; a warning is logged.
//
// Deleted comments are kept only as placeholders (Deleted, empty Body) when
// they still have live replies underneath, so the replies keep their place in
// the tree; deleted leaves are dropped. Level is recomputed from the final tree
// depth (1-based).
func ParseComments(ctx context.Context, client *Client, user string, id int) ([]*Comment, error) {
	raw, err := fetchThreadedComments(ctx, client, user, id)
	if err != nil {
		var unavailable *threadsUnavailableError
		if ctx.Err() != nil || !errors.As(err, &unavailable) {
			return nil, err
		}
		client.log().Warn("threaded comments unavailable, falling back to flat view (replies will not be nested)",
			"user", user, "id", id, "err", unavailable.err)
		raw, err = fetchFlatComments(ctx, client, user, id)
		if err != nil {
			return nil, err
		}
	}
	comments, err := convertComments(ctx, client, raw)
	if err != nil {
		return nil, err
	}
	tree := pruneDeleted(BuildCommentTree(comments))
	setLevels(tree, 1)
	return tree, nil
}

// threadsUnavailableError marks a failure of the first __rpc_get_thread page,
// which makes ParseComments fall back to the flat view instead of failing.
type threadsUnavailableError struct{ err error }

func (e *threadsUnavailableError) Error() string { return "threaded comments: " + e.err.Error() }
func (e *threadsUnavailableError) Unwrap() error { return e.err }

// threadPage is the __rpc_get_thread response.
type threadPage struct {
	ReplyCount int          `json:"replycount"`
	Comments   []rawComment `json:"comments"`
}

// fetchThreadedComments collects every comment of a post from __rpc_get_thread:
// the root-thread pages first, then ?thread= expansions of collapsed subtrees
// and of any comment that still came back without its body.
func fetchThreadedComments(ctx context.Context, client *Client, user string, id int) ([]rawComment, error) {
	byID := make(map[int]int) // dtalkid -> index in all
	var all []rawComment
	var expand []int // dtalkids to fetch via ?thread=
	queued := make(map[int]bool)

	enqueue := func(dtalkid int) {
		if dtalkid > 0 && !queued[dtalkid] {
			queued[dtalkid] = true
			expand = append(expand, dtalkid)
		}
	}
	// merge folds one response into all, preferring loaded copies over
	// collapsed ones, and queues collapsed subtrees. Returns how many comments
	// were new.
	merge := func(cs []rawComment) int {
		added := 0
		for _, c := range cs {
			if c.DTalkID == 0 {
				// "N more comments" stub: data lists the dtalkids of the hidden
				// subtree roots. (Asking for ?thread=<stub's parent> just returns
				// the same stub again.)
				for f := range strings.SplitSeq(c.Data, ":") {
					if n, err := strconv.Atoi(f); err == nil {
						enqueue(n)
					}
				}
				continue
			}
			i, seen := byID[c.DTalkID]
			if !seen {
				byID[c.DTalkID] = len(all)
				all = append(all, c)
				added++
				continue
			}
			if c.Loaded != 0 && all[i].Loaded == 0 {
				// Keep the parent we already have: a ?thread= response reports
				// levels relative to the expanded subtree, but parents are absolute.
				all[i] = c
			}
		}
		return added
	}

	first, err := fetchThreadPage(ctx, client, client.threadPageURL(user, id, 1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, &threadsUnavailableError{err: err}
	}
	merge(first.Comments)
	// Pages repeat the last one forever past the end, so stop at the first page
	// that adds nothing — or as soon as every reply LJ counts is in hand.
	for page := 2; page <= maxCommentPages && liveCount(all) < first.ReplyCount; page++ {
		tp, err := fetchThreadPage(ctx, client, client.threadPageURL(user, id, page))
		if err != nil {
			return nil, fmt.Errorf("comments page %d: %w", page, err)
		}
		if merge(tp.Comments) == 0 {
			break
		}
	}

	for expansions := 0; ; {
		// Comments listed without a body (collapsed in place) are unfolded the
		// same way as stubbed subtrees.
		for _, c := range all {
			if c.Loaded == 0 && c.Deleted == 0 {
				enqueue(c.DTalkID)
			}
		}
		if len(expand) == 0 {
			break
		}
		if expansions+len(expand) > maxThreadExpansions {
			client.log().Warn("comment thread expansion cap reached, some replies may be missing",
				"user", user, "id", id, "cap", maxThreadExpansions)
			break
		}
		batch := expand
		expand = nil
		expansions += len(batch)

		results := make([][]rawComment, len(batch))
		eg, ectx := errgroup.WithContext(ctx)
		eg.SetLimit(client.concurrency())
		for i, thread := range batch {
			eg.Go(func() error {
				tp, err := fetchThreadPage(ectx, client, client.threadURL(user, id, thread))
				if err != nil {
					return fmt.Errorf("comment thread %d: %w", thread, err)
				}
				results[i] = tp.Comments
				return nil
			})
		}
		if err := eg.Wait(); err != nil {
			return nil, err
		}
		for _, cs := range results { // merge in batch order: deterministic
			merge(cs)
		}
	}

	client.log().Debug("comments fetched", "user", user, "id", id, "count", len(all), "expanded", len(queued))
	return all, nil
}

// liveCount counts loaded, non-deleted comments — the ones LJ's replycount
// covers.
func liveCount(cs []rawComment) int {
	n := 0
	for _, c := range cs {
		if c.Loaded != 0 && c.Deleted == 0 {
			n++
		}
	}
	return n
}

func fetchThreadPage(ctx context.Context, client *Client, u string) (*threadPage, error) {
	resp, err := client.Get(ctx, u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var tp threadPage
	if err := json.Unmarshal(body, &tp); err != nil {
		return nil, fmt.Errorf("decode %s: %w", u, err)
	}
	return &tp, nil
}

// fetchFlatComments is the fallback: every ?view=flat page (page 1 to learn
// the page count, the rest in parallel). Flat entries carry no parent links.
func fetchFlatComments(ctx context.Context, client *Client, user string, id int) ([]rawComment, error) {
	first, maxPage, err := fetchFlatPage(ctx, client, user, id, 1, true)
	if err != nil {
		return nil, err
	}
	all := first
	if maxPage > 1 {
		eg, ectx := errgroup.WithContext(ctx)
		eg.SetLimit(client.concurrency())
		results := make([][]rawComment, maxPage-1)
		for page := 2; page <= maxPage; page++ {
			eg.Go(func() error {
				cs, _, err := fetchFlatPage(ectx, client, user, id, page, false)
				if err != nil {
					return fmt.Errorf("flat page %d: %w", page, err)
				}
				results[page-2] = cs
				return nil
			})
		}
		if err := eg.Wait(); err != nil {
			return nil, err
		}
		for _, cs := range results {
			all = append(all, cs...)
		}
	}
	for i := range all {
		all[i].Loaded = 1 // the flat view always carries full bodies
	}
	return all, nil
}

// fetchFlatPage fetches one flat-view comment page. detectPages controls
// whether the page is parsed for the pagination max — only needed for page 1,
// so callers fetching pages 2..N pass false to skip a full DOM parse.
func fetchFlatPage(ctx context.Context, client *Client, user string, id, page int, detectPages bool) ([]rawComment, int, error) {
	resp, err := client.Get(ctx, client.commentsURL(user, id, page))
	if err != nil {
		return nil, 0, fmt.Errorf("fetch comments page %d: %w", page, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("read comments page %d: %w", page, err)
	}
	maxPage := 1
	if detectPages {
		maxPage = detectMaxPage(body, client.log())
	}
	sp, err := extractSitePage(body)
	if err != nil {
		return nil, 0, fmt.Errorf("extract Site.page page=%d: %w", page, err)
	}
	return sp.Comments, maxPage, nil
}

// convertComments maps raw entries to Comments: body format, unwrapped
// away-links, and (with ImagesDir) downloaded images. Runs in parallel because
// image download is per body. Output is sorted by talkid — chronological — so
// BuildCommentTree yields roots and siblings in posting order regardless of
// the order pages and expansions arrived in.
func convertComments(ctx context.Context, client *Client, raw []rawComment) ([]*Comment, error) {
	slices.SortStableFunc(raw, func(a, b rawComment) int { return a.TalkID - b.TalkID })
	format := client.effectiveFormat()
	out := make([]*Comment, len(raw))
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(client.concurrency())
	for i, rc := range raw {
		eg.Go(func() error {
			article := unwrapAwayLinks(rc.Article)
			// Skipped for FormatText: the rewritten src would be discarded.
			if client.ImagesDir != "" && format != FormatText {
				article = downloadImages(ectx, client, article)
			}
			out[i] = &Comment{
				ID:       rc.DTalkID,
				TalkID:   rc.TalkID,
				ParentID: rc.Parent,
				Author:   rc.DName,
				Username: rc.UName,
				Date:     rc.CTime,
				DateUnix: rc.CTimeTS,
				Body:     formatBody(format, article),
				Subject:  rc.Subject,
				Userpic:  rc.Userpic,
				Deleted:  rc.Deleted != 0,
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// awayLinkRe matches LJ's outbound-link redirector, which __rpc_get_thread
// wraps around every external link in a comment (the flat view doesn't).
var awayLinkRe = regexp.MustCompile(`(?:https?:)?//www\.livejournal\.com/away\?to=([^'"\s&<>]+)`)

// unwrapAwayLinks replaces https://www.livejournal.com/away?to=<url> with the
// target URL itself, so an archive links where the author linked.
func unwrapAwayLinks(s string) string {
	if !strings.Contains(s, "/away?to=") {
		return s
	}
	return awayLinkRe.ReplaceAllStringFunc(s, func(m string) string {
		target, err := url.QueryUnescape(awayLinkRe.FindStringSubmatch(m)[1])
		if err != nil {
			return m
		}
		if u, err := url.Parse(target); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return m
		}
		return html.EscapeString(target) // it lands inside an attribute value
	})
}

// pruneDeleted drops deleted comments that have no surviving replies. A
// deleted comment with live replies stays as a placeholder so the replies
// keep their position in the tree.
func pruneDeleted(cs []*Comment) []*Comment {
	kept := cs[:0]
	for _, c := range cs {
		c.Children = pruneDeleted(c.Children)
		if c.Deleted && len(c.Children) == 0 {
			continue
		}
		kept = append(kept, c)
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// setLevels sets Level to the 1-based tree depth. ?thread= expansions report
// levels relative to the expanded subtree, so the tree itself is the source
// of truth.
func setLevels(cs []*Comment, level int) {
	for _, c := range cs {
		c.Level = level
		setLevels(c.Children, level+1)
	}
}

// detectMaxPage finds the highest pagination page number by scanning <a> hrefs
// that look like pagination links (have BOTH page=N and format=light query params).
// Returns 1 if no pagination links are found. Caps at maxCommentPages.
func detectMaxPage(body []byte, log *slog.Logger) int {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return 1
	}
	maxN := 1
	doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		href, _ := s.Attr("href")
		u, err := url.Parse(href)
		if err != nil {
			return
		}
		q := u.Query()
		if q.Get("format") != "light" {
			return
		}
		if n, err := strconv.Atoi(q.Get("page")); err == nil && n > maxN {
			maxN = n
		}
	})
	if maxN > maxCommentPages {
		log.Warn("comment pagination exceeds cap, truncating", "detected", maxN, "cap", maxCommentPages)
		maxN = maxCommentPages
	}
	return maxN
}
