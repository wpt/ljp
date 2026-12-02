package lj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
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
	comments, err := convertComments(ctx, client, client.postURL(user, id), raw)
	if err != nil {
		return nil, err
	}
	tree := pruneDeleted(BuildCommentTree(comments))
	setLevels(tree, 0, 1)
	return tree, nil
}

// threadsUnavailableError marks a failure of the first __rpc_get_thread page,
// which makes ParseComments fall back to the flat view instead of failing.
type threadsUnavailableError struct{ err error }

func (e *threadsUnavailableError) Error() string { return "threaded comments: " + e.err.Error() }
func (e *threadsUnavailableError) Unwrap() error { return e.err }

// threadPage is the __rpc_get_thread response. The count is a hint: LJ can
// report a different number from the comments it actually makes visible.
type threadPage struct {
	ReplyCount int          `json:"replycount"`
	Comments   []rawComment `json:"comments"`
}

func fetchThreadedComments(ctx context.Context, client *Client, user string, id int) ([]rawComment, error) {
	byID := make(map[int]int)
	stubParents := make(map[int]int)
	var all []rawComment
	var pending []int
	queued := make(map[int]bool)

	resolved := func(id int) bool {
		i, seen := byID[id]
		return seen && (all[i].Loaded != 0 || all[i].Deleted != 0)
	}
	enqueue := func(id int) bool {
		if id <= 0 || queued[id] || resolved(id) {
			return false
		}
		queued[id] = true
		pending = append(pending, id)
		return true
	}
	merge := func(rows []rawComment) bool {
		progress := false
		for _, c := range rows {
			if c.DTalkID == 0 {
				// LJ lists hidden subtree root IDs in a stub's data field.
				for field := range strings.SplitSeq(c.Data, ":") {
					target, err := strconv.Atoi(field)
					if err != nil || target <= 0 {
						continue
					}
					if c.Parent != 0 && stubParents[target] == 0 {
						stubParents[target] = c.Parent
						if i, seen := byID[target]; seen && all[i].Parent == 0 {
							all[i].Parent = c.Parent
							progress = true
						}
					}
					if enqueue(target) {
						progress = true
					}
				}
				continue
			}

			i, seen := byID[c.DTalkID]
			if !seen {
				if c.Parent == 0 {
					c.Parent = stubParents[c.DTalkID]
				}
				byID[c.DTalkID] = len(all)
				all = append(all, c)
				progress = true
			} else {
				previous := &all[i]
				if previous.Parent == 0 && c.Parent != 0 {
					previous.Parent = c.Parent
					progress = true
				}
				if previous.Deleted == 0 && (c.Deleted != 0 || previous.Loaded == 0 && c.Loaded != 0) {
					if c.Parent == 0 {
						c.Parent = previous.Parent
					}
					*previous = c
					progress = true
				}
			}
			if c.Loaded == 0 && c.Deleted == 0 {
				enqueue(c.DTalkID)
			}
		}
		return progress
	}

	first, err := fetchThreadPage(ctx, client, client.threadPageURL(user, id, 1))
	if err == nil && !merge(first.Comments) {
		if len(first.Comments) == 0 && first.ReplyCount == 0 {
			return nil, nil
		}
		err = errors.New("first thread page contains no usable comments")
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &threadsUnavailableError{err: err}
	}

	// LJ repeats the last page. New stub targets and newly loaded copies count
	// as progress too. The advertised count can be low or include hidden rows.
	for page := 2; ; page++ {
		if page > maxCommentPages {
			return nil, fmt.Errorf("comment pagination exceeded %d pages", maxCommentPages)
		}
		tp, err := fetchThreadPage(ctx, client, client.threadPageURL(user, id, page))
		if err != nil {
			return nil, fmt.Errorf("comments page %d: %w", page, err)
		}
		if !merge(tp.Comments) {
			break
		}
	}

	expansions := 0
	for len(pending) > 0 {
		batch := slices.DeleteFunc(pending, resolved)
		pending = nil
		if expansions+len(batch) > maxThreadExpansions {
			return nil, fmt.Errorf("comment thread expansion exceeded %d requests", maxThreadExpansions)
		}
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
		for _, rows := range results {
			merge(rows)
		}
	}
	for target := range queued {
		if !resolved(target) {
			return nil, fmt.Errorf("comment thread %d: reply remained unavailable after expansion", target)
		}
	}

	client.log().Debug("comments fetched", "user", user, "id", id, "count", len(all), "expanded", expansions)
	return all, nil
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
	if tp.Comments == nil {
		return nil, fmt.Errorf("decode %s: missing comments array", u)
	}
	for _, row := range tp.Comments {
		if row.DTalkID <= 0 && row.Data == "" {
			return nil, fmt.Errorf("decode %s: invalid comment entry", u)
		}
	}
	return &tp, nil
}

// Flat pages expose navigation links, which can move as the current page
// changes. Follow newly discovered ranges until no more links appear.
func fetchFlatComments(ctx context.Context, client *Client, user string, id int) ([]rawComment, error) {
	first, err := fetchFlatPage(ctx, client, user, id, 1)
	if err != nil {
		return nil, err
	}
	all, last := first.comments, first.last
	for start := 2; start <= last; {
		if last > maxCommentPages {
			return nil, fmt.Errorf("flat comment pagination exceeded %d pages", maxCommentPages)
		}
		results := make([]flatPage, last-start+1)
		eg, ectx := errgroup.WithContext(ctx)
		eg.SetLimit(client.concurrency())
		for page := start; page <= last; page++ {
			eg.Go(func() error {
				result, err := fetchFlatPage(ectx, client, user, id, page)
				results[page-start] = result
				return err
			})
		}
		if err := eg.Wait(); err != nil {
			return nil, err
		}
		start = last + 1
		for _, result := range results {
			all = append(all, result.comments...)
			last = max(last, result.last)
		}
	}
	return all, nil
}

type flatPage struct {
	comments []rawComment
	last     int
}

func fetchFlatPage(ctx context.Context, client *Client, user string, id, page int) (flatPage, error) {
	resp, err := client.Get(ctx, client.commentsURL(user, id, page))
	if err != nil {
		return flatPage{}, fmt.Errorf("fetch comments page %d: %w", page, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return flatPage{}, fmt.Errorf("read comments page %d: %w", page, err)
	}
	sp, err := extractSitePage(body)
	if err != nil {
		return flatPage{}, fmt.Errorf("extract Site.page page=%d: %w", page, err)
	}
	if len(sp.Comments) == 0 && (sp.ReplyCount == nil || *sp.ReplyCount != 0) {
		return flatPage{}, fmt.Errorf("flat comments page %d contains no comments", page)
	}
	for i := range sp.Comments {
		sp.Comments[i].Parent = 0
	}
	return flatPage{comments: sp.Comments, last: detectMaxPage(body)}, nil
}

// convertComments maps raw entries to Comments: body format, unwrapped
// away-links, and (with ImagesDir) downloaded images. Runs in parallel because
// image download is per body. Output is sorted by talkid — chronological — so
// BuildCommentTree yields roots and siblings in posting order regardless of
// the order pages and expansions arrived in.
func convertComments(ctx context.Context, client *Client, pageURL string, raw []rawComment) ([]*Comment, error) {
	slices.SortStableFunc(raw, func(a, b rawComment) int { return a.TalkID - b.TalkID })
	format := client.effectiveFormat()
	var images *imageArchive
	if client.ImagesDir != "" && format != FormatText {
		images = newImageArchive(client, pageURL)
		defer images.close()
	}
	out := make([]*Comment, len(raw))
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(client.concurrency())
	for i, rc := range raw {
		eg.Go(func() error {
			article, userpic := unwrapAwayLinks(rc.Article), rc.Userpic
			var bodyFailed, avatarFailed bool
			if rc.Deleted != 0 {
				article, userpic = "", ""
			} else if images != nil {
				article, bodyFailed = images.rewriteBody(ectx, article)
				userpic, avatarFailed = images.localize(ectx, userpic)
			}
			out[i] = &Comment{
				ID:                  rc.DTalkID,
				TalkID:              rc.TalkID,
				ParentID:            rc.Parent,
				Author:              rc.DName,
				Username:            rc.UName,
				Date:                rc.CTime,
				DateUnix:            rc.CTimeTS,
				Body:                formatBody(format, article),
				Subject:             rc.Subject,
				Userpic:             userpic,
				Deleted:             rc.Deleted != 0,
				imageDownloadFailed: bodyFailed || avatarFailed,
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
func setLevels(cs []*Comment, parent, level int) {
	for _, c := range cs {
		c.ParentID = parent
		c.Level = level
		setLevels(c.Children, c.ID, level+1)
	}
}

// detectMaxPage finds the highest pagination page number by scanning <a> hrefs
// that look like pagination links (have BOTH page=N and format=light query params).
// Returns 1 if no pagination links are found.
func detectMaxPage(body []byte) int {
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
	return maxN
}
