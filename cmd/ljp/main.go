package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/wpt/ljp/pkg/lj"
	"golang.org/x/sync/errgroup"
)

// version is stamped by the release build (goreleaser -X main.version=...);
// "dev" for plain `go build`/`go install`.
var version = "dev"

// fatalf prints a usage-style error to stderr and exits 1. Used for flag
// validation that happens before the signal context exists.
func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "Error: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	comments := flag.Bool("comments", false, "include comments")
	count := flag.Bool("count", false, "show post count and exit")
	first := flag.Bool("first", false, "fetch the oldest post")
	last := flag.Bool("last", false, "fetch the newest post")
	latest := flag.Int("latest", 0, "fetch the N newest posts")
	latestWithComments := flag.Int("latest-with-comments", 0, "fetch N newest posts that have comments")
	concurrency := flag.Int("concurrency", lj.HTTPConcurrency, "max concurrent HTTP connections / fan-out width")
	format := flag.String("format", "html", "body format: html, markdown, text")
	images := flag.String("images", "", "download images to this directory")
	resume := flag.Bool("resume", false, "skip already downloaded posts (with --dir)")
	render := flag.Bool("render", false, "output as HTML instead of JSON")
	output := flag.String("o", "", "output file (default: stdout)")
	dir := flag.String("dir", "", "output directory (one file per post)")
	pretty := flag.Bool("pretty", true, "pretty-print JSON")
	verbose := flag.Bool("v", false, "verbose (debug-level) logging")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: ljp [flags] <username> [selector]\n\n")
		fmt.Fprintf(os.Stderr, "Selectors:\n")
		fmt.Fprintf(os.Stderr, "  (none)          all posts\n")
		fmt.Fprintf(os.Stderr, "  1-222           ordinal range (1 = oldest)\n")
		fmt.Fprintf(os.Stderr, "  1,33,444        ordinal list\n")
		fmt.Fprintf(os.Stderr, "  @166511          LJ post ID\n")
		fmt.Fprintf(os.Stderr, "  @256,@166511     LJ ID list\n")
		fmt.Fprintf(os.Stderr, "  @256-@100000    LJ ID range\n")
		fmt.Fprintf(os.Stderr, "  2019/05         one month (archive pages)\n")
		fmt.Fprintf(os.Stderr, "  2019/01-2020/06 month range\n\n")
		fmt.Fprintf(os.Stderr, "Examples:\n")
		fmt.Fprintf(os.Stderr, "  ljp news                          (all posts, JSONL)\n")
		fmt.Fprintf(os.Stderr, "  ljp --comments news 1-10          (first 10 with comments)\n")
		fmt.Fprintf(os.Stderr, "  ljp news @166511                   (single post by LJ ID)\n")
		fmt.Fprintf(os.Stderr, "  ljp news/166511                    (same, old syntax)\n")
		fmt.Fprintf(os.Stderr, "  ljp --count news                  (number of posts)\n")
		fmt.Fprintf(os.Stderr, "  ljp --first news                  (oldest post)\n")
		fmt.Fprintf(os.Stderr, "  ljp --last news                   (newest post)\n")
		fmt.Fprintf(os.Stderr, "  ljp --latest 5 --dir ./posts news (5 newest posts)\n")
		fmt.Fprintf(os.Stderr, "  ljp --latest-with-comments 5 --dir ./posts news (5 newest with replies)\n")
		fmt.Fprintf(os.Stderr, "  ljp --comments --dir ./posts news (all to dir)\n")
		fmt.Fprintf(os.Stderr, "  ljp --format markdown news/166511  (body as markdown)\n")
		fmt.Fprintf(os.Stderr, "  ljp --images ./img news/166511     (download images)\n")
		fmt.Fprintf(os.Stderr, "  ljp --resume --dir ./posts news   (skip existing)\n")
		fmt.Fprintf(os.Stderr, "  ljp --render --comments news/166511 (view as HTML)\n")
		fmt.Fprintf(os.Stderr, "  ljp --concurrency 10 --dir ./posts news (tune parallelism)\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVersion {
		fmt.Println("ljp", version)
		return
	}

	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(1)
	}

	user, id, err := parseArg(flag.Arg(0))
	if err != nil {
		fatalf("%v", err)
	}

	switch *format {
	case lj.FormatHTML, lj.FormatMarkdown, lj.FormatText:
		// ok
	default:
		fatalf("--format must be html, markdown, or text (got %q)", *format)
	}
	if *concurrency < 1 {
		fatalf("--concurrency must be >= 1 (got %d)", *concurrency)
	}
	if *latest < 0 {
		fatalf("--latest must be >= 0 (got %d)", *latest)
	}
	if *latestWithComments < 0 {
		fatalf("--latest-with-comments must be >= 0 (got %d)", *latestWithComments)
	}
	modeCount := 0
	for _, b := range []bool{*count, *first, *last, *latest > 0, *latestWithComments > 0} {
		if b {
			modeCount++
		}
	}
	if modeCount > 1 {
		fatalf("--count, --first, --last, --latest, and --latest-with-comments are mutually exclusive")
	}

	selectorArg := flag.NArg() > 1
	// These modes take just a username; a selector or explicit post ID
	// alongside them is contradictory (and was previously ignored silently).
	if (*count || *first || *last || *latest > 0 || *latestWithComments > 0) && (selectorArg || id != 0) {
		fatalf("--count/--first/--last/--latest/--latest-with-comments take only a username, no selector or post ID")
	}

	// singlePostMode is the one path that writes a single post via -o/stdout. All
	// other modes fan out through --dir or a stdout stream.
	singlePostMode := !*count && *latest == 0 && *latestWithComments == 0 && !selectorArg && (id != 0 || *first || *last)

	if *output != "" && *dir != "" {
		fatalf("use either -o or --dir, not both")
	}
	if *output != "" && !singlePostMode {
		fatalf("-o writes a single file; use --dir for multiple posts")
	}
	if *resume && *dir == "" {
		fatalf("--resume requires --dir (it skips posts already saved there)")
	}
	if *render && *dir == "" && !singlePostMode {
		fatalf("--render with multiple posts needs --dir (one HTML file per post)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := lj.NewClient()
	client.SetConcurrency(*concurrency)
	client.Logger = newCLILogger(*verbose)
	client.BodyFormat = *format
	client.ImagesDir = *images
	client.ImagesRef = imagesRefFor(*images, *dir, *output)

	if *resume && *dir != "" {
		// Only files in the CURRENT output format count as already done:
		// {id}.json from an earlier JSON run must not suppress rendering the
		// same post to HTML (and vice versa).
		resumeExt := ".json"
		if *render {
			resumeExt = ".html"
		}
		ids, err := scanExistingPosts(*dir, resumeExt)
		if err != nil {
			exit(ctx, fmt.Errorf("scanning resume dir %s: %w", *dir, err))
		}
		client.SkipIDs = ids
		if len(ids) > 0 {
			fmt.Fprintf(os.Stderr, "Resume: found %d existing posts in %s\n", len(ids), *dir)
		}
	}

	if *count {
		index, complete, err := postIndex(ctx, client, user)
		if err != nil {
			exit(ctx, err)
		}
		if !complete {
			fmt.Fprintf(os.Stderr, "Note: counted from the journal's index pages, which LJ truncates on large journals\n")
		}
		fmt.Println(len(index))
		return
	}

	if *latest > 0 {
		runLatest(ctx, client, user, *latest, *comments, *dir, *pretty, *render)
		maybeWriteArchiveIndex(*render, *dir, user)
		return
	}

	if *latestWithComments > 0 {
		runLatestWithComments(ctx, client, user, *latestWithComments, *dir, *pretty, *render)
		maybeWriteArchiveIndex(*render, *dir, user)
		return
	}

	if *first && id == 0 {
		fmt.Fprintf(os.Stderr, "Finding oldest post...\n")
		id, err = lj.FindFirstPostID(ctx, client, user)
		if err != nil {
			exit(ctx, err)
		}
		fmt.Fprintf(os.Stderr, "Oldest post: %s/%d\n", user, id)
	}

	if *last && id == 0 {
		fmt.Fprintf(os.Stderr, "Finding newest post...\n")
		ids, err := latestPostIDs(ctx, client, user, 1)
		if err != nil {
			exit(ctx, err)
		}
		if len(ids) == 0 {
			exit(ctx, fmt.Errorf("no posts found for %s", user))
		}
		id = ids[0]
		fmt.Fprintf(os.Stderr, "Newest post: %s/%d\n", user, id)
	}

	if id == 0 && flag.NArg() > 1 {
		sel, err := parseSelector(flag.Arg(1))
		if err != nil {
			exit(ctx, err)
		}
		runSelectionMode(ctx, client, user, sel, *comments, *dir, *pretty, *render)
		maybeWriteArchiveIndex(*render, *dir, user)
		return
	}

	if id == 0 {
		runJournalMode(ctx, client, user, *comments, *dir, *pretty, *render)
		maybeWriteArchiveIndex(*render, *dir, user)
		return
	}

	fmt.Fprintf(os.Stderr, "Fetching post %s/%d...\n", user, id)
	post, err := lj.ParsePost(ctx, client, user, id)
	if err != nil {
		exit(ctx, fmt.Errorf("fetching post: %w", err))
	}

	if *comments && !post.NoReplies() {
		fmt.Fprintf(os.Stderr, "Fetching comments...\n")
		post.Comments, err = lj.ParseComments(ctx, client, user, id)
		if err != nil {
			exit(ctx, fmt.Errorf("fetching comments: %w", err))
		}
		fmt.Fprintf(os.Stderr, "Got %d comments\n", lj.CountComments(post.Comments))
	}

	if *dir != "" {
		// Honour --dir for a single post too: write {dir}/{id}.json|.html.
		onPost, err := makePostWriter(*dir, *pretty, *render)
		if err != nil {
			exit(ctx, err)
		}
		if err := onPost(post); err != nil {
			exit(ctx, err)
		}
		maybeWriteArchiveIndex(*render, *dir, user)
	} else if err := writePost(post, *output, *pretty, *render); err != nil {
		exit(ctx, err)
	}
}

// imagesRefFor computes the prefix for rewritten <img src> values so they
// resolve against the saved post file rather than the working directory.
// Posts land in --dir, or next to -o, or (streaming to stdout) nowhere in
// particular — in that last case cwd-relative is the only meaningful answer
// and we leave the prefix at ImagesDir by returning "".
//
// Both paths go through filepath.Abs before filepath.Rel, which refuses a mixed
// absolute/relative pair. Either mix is reachable: --images /srv/img --dir
// ./posts and --images ./img --dir /srv/posts. Rel'ing them is not cosmetic —
// keeping ImagesDir verbatim would emit a cwd-relative src into a file that
// isn't in the cwd (the exact bug ImagesRef exists to fix), and on Windows an
// absolute ImagesDir emits "C:/img/x.jpg", whose "C:" a browser reads as a URL
// scheme. Only paths on different Windows volumes have no relative form; there
// "" (keep ImagesDir) is the least-wrong answer left.
func imagesRefFor(images, dir, output string) string {
	if images == "" {
		return ""
	}
	docDir := dir
	if docDir == "" && output != "" {
		docDir = filepath.Dir(output)
	}
	if docDir == "" {
		return ""
	}
	absDoc, docErr := filepath.Abs(docDir)
	absImages, imgErr := filepath.Abs(images)
	if docErr != nil || imgErr != nil {
		return ""
	}
	rel, err := filepath.Rel(absDoc, absImages)
	if err != nil {
		return ""
	}
	return rel
}

// postIndex returns the journal's post IDs, ascending, and whether the list
// is known to be complete. An incomplete XML-RPC response is checked against
// the full monthly archive. When XML-RPC is unavailable, use the fast index.
func postIndex(ctx context.Context, client *lj.Client, user string) (ids []int, complete bool, err error) {
	err = lj.WalkPostIndex(ctx, client, user, func(m lj.PostMeta) bool {
		ids = append(ids, m.ID)
		return true
	})
	if err == nil {
		slices.Sort(ids)
		return ids, true, nil
	}
	return fallbackPostIndex(ctx, client, user, err)
}

func fallbackPostIndex(ctx context.Context, client *lj.Client, user string, cause error) ([]int, bool, error) {
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if errors.Is(cause, lj.ErrIncompletePostIndex) {
		fmt.Fprintf(os.Stderr, "Warning: %v; walking monthly archives\n", cause)
		ids, err := lj.FetchArchivedPostIndex(ctx, client, user)
		return ids, err == nil, err
	}
	warnNoXMLRPC(cause)
	ids, err := lj.FetchPostIndex(ctx, client, user)
	return ids, false, err
}

// warnNoXMLRPC reports a failed XML-RPC index before a fallback. Silent when
// XML-RPC was disabled on purpose (lj.ErrNoXMLRPC).
func warnNoXMLRPC(err error) {
	if !errors.Is(err, lj.ErrNoXMLRPC) {
		fmt.Fprintf(os.Stderr, "Warning: XML-RPC index unavailable (%v); falling back to journal pages\n", err)
	}
}

// indexIsComplete reports whether the fast ?skip= index already reaches the
// journal's oldest surviving post, verified with FindFirstPostID's HEAD
// probes (a few dozen requests — far cheaper than the 300+-page monthly
// walk). Errors count as "incomplete" so callers fall back conservatively.
func indexIsComplete(ctx context.Context, client *lj.Client, user string, index []int) bool {
	if len(index) == 0 {
		return false
	}
	first, err := lj.FindFirstPostID(ctx, client, user)
	return err == nil && index[0] <= first // index is ascending; index[0] is its oldest
}

// runLatest fetches the N newest posts (no has-comments filter — cf.
// runLatestWithComments) and writes them via the standard parallel fan-out.
// With --resume, posts among the N already on disk count toward the target
// rather than pulling older posts in to replace them.
func runLatest(ctx context.Context, client *lj.Client, user string, n int, comments bool, dir string, pretty bool, render bool) {
	fmt.Fprintf(os.Stderr, "Building post index...\n")
	ids, err := latestPostIDs(ctx, client, user, n)
	if err != nil {
		exit(ctx, err)
	}
	if len(ids) == 0 {
		fmt.Fprintf(os.Stderr, "No posts found\n")
		return
	}
	if len(ids) < n {
		fmt.Fprintf(os.Stderr, "Journal has only %d posts (requested %d)\n", len(ids), n)
	}
	ids = filterSkipped(ids, client.SkipIDs)
	if len(ids) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "Fetching %d posts...\n", len(ids))
	runParallel(ctx, client, user, ids, comments, dir, pretty, render)
}

// latestPostIDs is shared by --last and --latest. The XML-RPC order uses
// event dates. HTML fallbacks order by ID because they only supply IDs.
func latestPostIDs(ctx context.Context, client *lj.Client, user string, n int) ([]int, error) {
	var ids []int
	xmlErr := lj.WalkPostIndex(ctx, client, user, func(m lj.PostMeta) bool {
		ids = append(ids, m.ID)
		return len(ids) < n
	})
	if xmlErr == nil {
		return ids, nil
	}
	index, complete, err := fallbackPostIndex(ctx, client, user, xmlErr)
	if err != nil {
		return nil, err
	}
	if n > len(index) && !complete && !indexIsComplete(ctx, client, user, index) {
		fmt.Fprintf(os.Stderr, "Index holds only %d posts and may be truncated; building full index...\n", len(index))
		index, err = lj.FetchArchivedPostIndex(ctx, client, user)
		if err != nil {
			return nil, err
		}
	}
	index = index[len(index)-min(n, len(index)):]
	slices.Reverse(index)
	return index, nil
}

func runSelectionMode(ctx context.Context, client *lj.Client, user string, sel *selector, comments bool, dir string, pretty bool, render bool) {
	ids, err := resolveLJIDs(ctx, client, user, sel)
	if err != nil {
		exit(ctx, err)
	}

	if len(ids) == 0 {
		fmt.Fprintf(os.Stderr, "No posts matched selector\n")
		return
	}

	filtered := filterSkipped(ids, client.SkipIDs)
	if len(filtered) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "Fetching %d posts...\n", len(filtered))

	if len(filtered) > 1 {
		runParallel(ctx, client, user, filtered, comments, dir, pretty, render)
	} else {
		onPost, err := makePostWriter(dir, pretty, render)
		if err != nil {
			exit(ctx, err)
		}
		// A fetch failure is fatal only for a post the user named explicitly
		// (a one-element @ID or ordinal list), so `ljp news @missing` exits
		// non-zero like `ljp news/missing` does. Ranges and date selectors
		// that happen to resolve to a single post keep the bulk
		// warn-and-continue semantics of their multi-post form.
		explicitSingle := (sel.kind == selLJIDList && len(sel.ljIDs) == 1) ||
			(sel.kind == selOrdinalList && len(sel.ordinals) == 1)
		for _, id := range filtered {
			if err := fetchAndWrite(ctx, client, user, id, comments, explicitSingle, onPost); err != nil {
				exit(ctx, err)
			}
		}
	}
}

func runLatestWithComments(ctx context.Context, client *lj.Client, user string, n int, dir string, pretty bool, render bool) {
	onPost, err := makeSyncPostWriter(dir, pretty, render)
	if err != nil {
		exit(ctx, err)
	}
	h := &commentHunter{ctx: ctx, client: client, user: user, n: n, onPost: onPost}

	// Use the index's explicit zero counts to avoid fetching posts without
	// replies. Check candidates with an unknown count as well.
	fmt.Fprintf(os.Stderr, "Walking post index...\n")
	listed := make(map[int]bool)
	err = lj.WalkPostIndex(ctx, client, user, func(m lj.PostMeta) bool {
		listed[m.ID] = true
		return m.NoReplies() || h.offer(m.ID, m.ReplyCount > 0)
	})
	switch {
	case err == nil:
		h.flush()
	case ctx.Err() != nil:
		exit(ctx, ctx.Err())
	case errors.Is(err, lj.ErrIncompletePostIndex):
		h.flush()
		if h.found < h.n {
			index, _, err := fallbackPostIndex(ctx, client, user, err)
			if err != nil {
				exit(ctx, err)
			}
			h.offerNewestFirst(filterSkipped(index, listed))
		}
	case len(listed) > 0:
		exit(ctx, err) // failed mid-walk, after posts may already be written
	default:
		warnNoXMLRPC(err)
		latestWithCommentsFromIndexPages(h)
	}

	// Distinguish "walked the whole journal, came up short" from "interrupted":
	// a signal-cancelled context must exit 130, not report a benign shortfall.
	if ctx.Err() != nil {
		exit(ctx, ctx.Err())
	}
	if h.found < n {
		fmt.Fprintf(os.Stderr, "Only found %d posts with comments (requested %d)\n", h.found, n)
	}
}

// latestWithCommentsFromIndexPages is the no-XML-RPC path: walk the ?skip=
// index newest→oldest, and if it runs dry short of the target while being
// truncated (indexIsComplete), continue over the older tail from the monthly
// archives — the same depth runLatest reaches.
func latestWithCommentsFromIndexPages(h *commentHunter) {
	ctx, client, user := h.ctx, h.client, h.user
	fmt.Fprintf(os.Stderr, "Building post index...\n")
	index, err := lj.FetchPostIndex(ctx, client, user)
	if err != nil {
		exit(ctx, err)
	}
	if len(index) == 0 {
		return
	}
	h.offerNewestFirst(index)
	if h.found < h.n && ctx.Err() == nil && !indexIsComplete(ctx, client, user, index) {
		fmt.Fprintf(os.Stderr, "Fast index exhausted at %d posts; walking monthly archives for older posts...\n", len(index))
		full, err := lj.FetchArchivedPostIndex(ctx, client, user)
		if err != nil {
			exit(ctx, err)
		}
		var older []int
		for _, id := range full {
			if id < index[0] {
				older = append(older, id)
			}
		}
		h.offerNewestFirst(older)
	}
}

// commentHunter collects the N newest posts that have comments. Candidates
// are offered newest first and fetched (post + comments) in parallel batches
// of HTTPConcurrency; each batch is then processed in offer order, so the
// "stop at N" cutoff and --resume counting stay deterministic despite the
// fan-out. A batch overfetches on purpose so small N still runs in parallel;
// with the XML-RPC index the candidates are already known to have replies, so
// the overfetch is at most one batch past the target. Known cost: with
// --images, images of fetched-but-unused posts stay in the images dir.
type commentHunter struct {
	ctx    context.Context
	client *lj.Client
	user   string
	n      int
	found  int
	onPost func(*lj.Post) error
	batch  []commentCandidate
}

type commentCandidate struct {
	id           int
	indexReplies bool
}

// offer queues a candidate and reports whether more are wanted. A post
// already on disk (--resume) counts toward the target without a refetch.
func (h *commentHunter) offer(id int, indexReplies bool) bool {
	if h.found >= h.n || h.ctx.Err() != nil {
		return false
	}
	h.batch = append(h.batch, commentCandidate{id, indexReplies})
	if len(h.batch) >= max(1, h.client.HTTPConcurrency) {
		h.flush()
	}
	return h.found < h.n && h.ctx.Err() == nil
}

// offerNewestFirst offers an ascending index from its newest end, then
// flushes the last partial batch.
func (h *commentHunter) offerNewestFirst(index []int) {
	for i := len(index) - 1; i >= 0; i-- {
		if !h.offer(index[i], false) {
			break
		}
	}
	h.flush()
}

// flush fetches the queued batch and writes, in queue order, each post that
// has at least one comment, until the target is met.
func (h *commentHunter) flush() {
	batch := h.batch
	h.batch = nil
	if len(batch) == 0 || h.ctx.Err() != nil {
		return
	}
	posts := make([]*lj.Post, len(batch)) // nil: failed, or no comments
	eg, ectx := errgroup.WithContext(h.ctx)
	eg.SetLimit(max(1, h.client.HTTPConcurrency))
	for j, candidate := range batch {
		id := candidate.id
		if h.client.SkipIDs[id] {
			continue
		}
		eg.Go(func() error {
			post, err := lj.ParsePost(ectx, h.client, h.user, id)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: post %d: %v\n", id, err)
				return nil
			}
			if post.NoReplies() && !candidate.indexReplies {
				return nil
			}
			post.Comments, err = lj.ParseComments(ectx, h.client, h.user, id)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: comments for %d: %v\n", id, err)
				return nil
			}
			posts[j] = post
			return nil
		})
	}
	_ = eg.Wait()

	for j, post := range posts {
		if h.found >= h.n {
			break
		}
		if h.client.SkipIDs[batch[j].id] {
			h.found++
			continue
		}
		if post == nil || len(post.Comments) == 0 {
			continue
		}
		if err := h.onPost(post); err != nil {
			exit(h.ctx, fmt.Errorf("writing post %d: %w", post.ID, err))
		}
		h.found++
		fmt.Fprintf(os.Stderr, "Progress: %d/%d (post %d, %d comments)\n", h.found, h.n, post.ID, lj.CountComments(post.Comments))
	}
}

func runJournalMode(ctx context.Context, client *lj.Client, user string, comments bool, dir string, pretty bool, render bool) {
	fmt.Fprintf(os.Stderr, "Fetching journal %s...\n", user)

	// Full index via calendar pages, then parallel fetch with HTTPConcurrency.
	ids, err := lj.FetchFullPostIndex(ctx, client, user)
	if err != nil {
		exit(ctx, err)
	}
	filtered := filterSkipped(ids, client.SkipIDs)
	fmt.Fprintf(os.Stderr, "Fetching %d posts (concurrency=%d)...\n", len(filtered), client.HTTPConcurrency)
	runParallel(ctx, client, user, filtered, comments, dir, pretty, render)
}

// fetchAndWrite fetches a post (and optionally comments) and writes it. A fetch
// failure is normally a per-post warning (skip and continue the bulk run), but
// context cancellation is always propagated (so SIGINT exits 130, not 0), and
// fatalOnError makes any fetch failure fatal — used when the user named one
// specific post, so a 404 is an error rather than a silently empty success.
func fetchAndWrite(ctx context.Context, client *lj.Client, user string, id int, comments, fatalOnError bool, onPost func(*lj.Post) error) error {
	fmt.Fprintf(os.Stderr, "Fetching post %s/%d...\n", user, id)
	post, err := lj.ParsePost(ctx, client, user, id)
	if err != nil {
		if fatalOnError || ctx.Err() != nil {
			return fmt.Errorf("post %d: %w", id, err)
		}
		fmt.Fprintf(os.Stderr, "Warning: post %d: %v\n", id, err)
		return nil // skip post, not fatal
	}

	if comments && !post.NoReplies() {
		post.Comments, err = lj.ParseComments(ctx, client, user, id)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("comments for %d: %w", id, err)
			}
			fmt.Fprintf(os.Stderr, "Warning: comments for %d: %v\n", id, err)
		}
	}

	if err := onPost(post); err != nil {
		return fmt.Errorf("writing post %d: %w", id, err)
	}
	return nil
}

func runParallel(ctx context.Context, client *lj.Client, user string, ids []int, comments bool, dir string, pretty bool, render bool) {
	workers := max(1, min(client.HTTPConcurrency, len(ids)))
	onPost, err := makeSyncPostWriter(dir, pretty, render)
	if err != nil {
		exit(ctx, err)
	}

	var done atomic.Int64
	total := len(ids)

	// Don't shadow ctx — we still need the original signal-cancellable parent
	// for exit() so a worker error doesn't look like a signal cancellation.
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(workers)
	for _, id := range ids {
		if ectx.Err() != nil {
			break
		}
		eg.Go(func() error {
			if err := fetchAndWrite(ectx, client, user, id, comments, false, onPost); err != nil {
				return err
			}
			n := done.Add(1)
			fmt.Fprintf(os.Stderr, "Progress: %d/%d\n", n, total)
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		exit(ctx, err)
	}
}

func parseArg(arg string) (string, int, error) {
	if strings.Contains(arg, "livejournal.com") {
		return lj.ParsePostURL(arg)
	}
	parts := strings.SplitN(arg, "/", 2)
	if len(parts) == 1 {
		return parts[0], 0, nil
	}
	id, err := strconv.Atoi(parts[1])
	if err != nil {
		return "", 0, fmt.Errorf("invalid post ID: %s", parts[1])
	}
	// id 0 is the "whole journal" sentinel (user with no /id); an explicit
	// user/0 or user/-5 is a malformed ID, not a request to archive everything.
	if id <= 0 {
		return "", 0, fmt.Errorf("invalid post ID: %s", parts[1])
	}
	return parts[0], id, nil
}

func filterSkipped(ids []int, skipIDs map[int]bool) []int {
	if len(skipIDs) == 0 {
		return ids
	}
	filtered := make([]int, 0, len(ids))
	skipped := 0
	for _, id := range ids {
		if skipIDs[id] {
			skipped++
			continue
		}
		filtered = append(filtered, id)
	}
	if skipped > 0 {
		fmt.Fprintf(os.Stderr, "Skipping %d posts already present\n", skipped)
	}
	return filtered
}

// exit prints err and terminates. If ctx was cancelled by an OS signal (via
// signal.NotifyContext), the signal cause is shown instead and the process exits
// 130 — the shell convention for SIGINT (128 + signum).
func exit(ctx context.Context, err error) {
	if cause := context.Cause(ctx); cause != nil &&
		!errors.Is(cause, context.Canceled) &&
		!errors.Is(cause, context.DeadlineExceeded) {
		fmt.Fprintf(os.Stderr, "%v\n", cause)
		os.Exit(130)
	}
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	os.Exit(1)
}

// newCLILogger configures slog for CLI use: text output to stderr, no timestamps.
func newCLILogger(verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

// scanExistingPosts reads a directory for {id}{ext} files (ext is the current
// run's output extension, ".json" or ".html") and returns their IDs. Empty
// files (e.g. from a crashed run) and subdirectories are ignored. A missing
// directory yields an empty map and no error; any other ReadDir failure is
// reported so the caller can decide whether to bail.
func scanExistingPosts(dir, ext string) (map[int]bool, error) {
	ids := make(map[int]bool)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return ids, nil
		}
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if filepath.Ext(name) != ext {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSuffix(name, ext))
		if err != nil || id <= 0 {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() == 0 {
			// Treat 0-byte files (crashed mid-write) as not-yet-downloaded.
			continue
		}
		ids[id] = true
	}
	return ids, nil
}
