# ljp

[![CI](https://github.com/wpt/ljp/actions/workflows/ci.yml/badge.svg)](https://github.com/wpt/ljp/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/wpt/ljp/pkg/lj.svg)](https://pkg.go.dev/github.com/wpt/ljp/pkg/lj)
[![Go Report Card](https://goreportcard.com/badge/github.com/wpt/ljp)](https://goreportcard.com/report/github.com/wpt/ljp)

Archive public LiveJournal posts, comment threads, and images as JSON or
browsable HTML. JSON bodies can contain HTML, Markdown, or plain text.

Ships as a CLI (`ljp`) and a Go library (`pkg/lj`).

## Install

```bash
go install github.com/wpt/ljp/cmd/ljp@latest
```

Or grab a prebuilt binary from the [Releases page](https://github.com/wpt/ljp/releases)
(linux/darwin/windows on amd64/arm64).

## Quick start

`news` below is a LiveJournal username — substitute any public journal.

```bash
# One post with its comments, as JSON
ljp --comments -o post.json news/166511

# A whole journal as a browsable offline archive: one page per post with
# threaded comments, images saved locally, and an index.html table of contents
ljp --render --comments --images ./archive/img --dir ./archive/posts news

# Same command again after an interruption: skip what's already saved
ljp --resume --render --comments --images ./archive/img --dir ./archive/posts news
```

Open `archive/posts/index.html` in a browser. Image links are relative to the
post files, so the archive keeps working when moved or copied elsewhere.

`--resume` retries posts whose requested comments or images were left
incomplete. When continuing an older archive with `--comments` or `--images`,
ljp may fetch posts again to verify what was saved.

## Choosing posts

The second argument selects posts; without it, the whole journal is fetched.

| Selector | Meaning |
|----------|---------|
| *(none)* | every post |
| `1-10` | ordinal range — `1` is the oldest post |
| `1,5,100` | ordinal list |
| `@166511` | one post by its LJ ID (the number in the URL) |
| `@256,@166511` | list of LJ IDs |
| `@256-@100000` | every post whose LJ ID falls in the range |
| `2019/05` | one month |
| `2019/01-2020/06` | month range, inclusive |

A single post can also be given directly: `news/166511`,
`https://news.livejournal.com/166511.html`, or
`https://users.livejournal.com/_user_/12345.html` for underscore usernames.

Mode flags replace the selector:

```bash
ljp --count news                       # number of posts
ljp --first news                       # oldest post
ljp --last news                        # newest post
ljp --latest 5 --dir ./posts news      # 5 newest posts
ljp --latest-with-comments 5 --dir ./posts news   # 5 newest posts that have comments
```

`--last` and `--latest` use the same ordering by post date with XML-RPC.
The HTML fallback uses post IDs.

## Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--comments` | off | Include the comment tree |
| `--format html\|markdown\|text` | `html` | Format of post and comment bodies |
| `--images <dir>` | — | Download post and comment images and comment avatars into `<dir>` |
| `--render` | off | Write HTML instead of JSON. Use `--dir` for multiple posts |
| `--dir <dir>` | — | One file per post: `{id}.json`, or `{id}.html` with `--render` (plus `index.html`) |
| `-o <file>` | stdout | Output file, for a single post |
| `--resume` | off | With `--dir`: skip posts already saved with the requested content |
| `--pretty` | `true` | Indented JSON; `--pretty=false` for one compact object per line |
| `--concurrency <N>` | `30` | Maximum parallel HTTP connections |
| `--count`, `--first`, `--last` | | See [Choosing posts](#choosing-posts) |
| `--latest <N>`, `--latest-with-comments <N>` | | See [Choosing posts](#choosing-posts) |
| `-v` | off | Debug logging to stderr |
| `--version` | | Print version and exit |

## Output

A single post is written as one JSON object. Several posts without `--dir` go
to stdout as a stream of JSON objects (JSONL with `--pretty=false`).

```json
{
  "id": 166511,
  "url": "https://news.livejournal.com/166511.html",
  "title": "Post Title",
  "date": "December 17 2024, 16:01",
  "date_unix": 1734451260,
  "author": "news",
  "body": "<p>Post content...</p>",
  "tags": ["updates"],
  "reply_count": 2,
  "comments": [
    {
      "id": 10193184,
      "talk_id": 39817,
      "parent_id": 0,
      "level": 1,
      "author": "User Display Name",
      "username": "user_login",
      "date": "December 17 2024, 17:02:00 UTC",
      "date_unix": 1734454920,
      "body": "Comment text...",
      "children": [
        {
          "id": 10193440,
          "talk_id": 39818,
          "parent_id": 10193184,
          "level": 2,
          "author": "Another User",
          "username": "another_user",
          "date": "December 17 2024, 17:10:00 UTC",
          "date_unix": 1734455400,
          "body": "A reply..."
        }
      ]
    }
  ]
}
```

- `comments` is the reply tree: top-level comments in posting order, replies
  nested in `children`, `level` is the depth (1 = top level).
- A deleted comment that still has replies appears as a placeholder with
  `"deleted": true` and an empty body, so its replies keep their place.
  Deleted comments without replies are left out.
- `date_unix` of a post is approximate: LJ shows post times without a time
  zone, so they are read as UTC. Comment times are exact.
- A post's `author` is the poster's login from the entry header. The journal
  name is used when the header does not identify the poster.
- `subject`, `userpic`, `og`, `tags`, and `children` are omitted when empty.

`--format markdown` and `--format text` convert both post and comment bodies;
line breaks from the original survive in both.

With `--images`, unavailable images keep their source links. The post is saved
and the next `--resume` run retries its media.

## Limitations

- Only public posts are visible. Friends-only, private, and logged-in-only
  (18+) posts are not.
- Screened comments are not visible.
- If LJ's XML-RPC interface is unavailable, ljp falls back to scraping
  journal pages. Then `--count` and ordinal selectors use LJ's own index
  pages, which drop the oldest posts of large journals (ljp prints a warning),
  and listing a whole journal takes one request per month since 1999.
- If XML-RPC returns an empty first page or fills a page with one timestamp,
  ljp checks the monthly archives. A failed month in that check is an error.
- If the first threaded comment page is unusable, ljp tries the flat comment
  view. A warning indicates that reply nesting is unavailable. Failures later
  in the comment fetch leave the post eligible for retry.
- For large archives with comments, use `--concurrency 10` to limit concurrent
  connections to LiveJournal.

## Library

```go
import (
    "context"
    "log"
    "log/slog"
    "os"

    "github.com/wpt/ljp/pkg/lj"
)

client := lj.NewClient()
client.SetConcurrency(10)
// Optional: structured progress logging. nil (the default) is silent.
client.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
// Options — set before the first request.
client.BodyFormat = lj.FormatMarkdown // FormatHTML (default), FormatMarkdown, FormatText
client.ImagesDir = "./images"         // download images here
// Only if the body is saved somewhere other than the working directory: the
// prefix written into <img src>, relative to that file. Defaults to ImagesDir.
client.ImagesRef = "../images"        // e.g. body destined for ./posts/{id}.html
ctx := context.Background()

// One post and its comment tree
post, err := lj.ParsePost(ctx, client, "news", 166511)
if err != nil {
    log.Fatal(err)
}
if !post.NoReplies() { // the post page already says whether there are any
    post.Comments, err = lj.ParseComments(ctx, client, "news", 166511)
    if err != nil {
        log.Fatal(err)
    }
}

// Walk the journal newest → oldest with reply counts (XML-RPC, 50 per request)
err = lj.WalkPostIndex(ctx, client, "news", func(m lj.PostMeta) bool {
    log.Println(m.ID, m.Time, m.ReplyCount, m.Subject)
    return true // false stops the walk
})

// Other index helpers, all returning post IDs oldest first
_, _ = lj.FetchFullPostIndex(ctx, client, "news")                     // every post
_, _ = lj.FetchMonthlyPostIndex(ctx, client, "news", 2019, 5, 2019, 6) // May–June 2019
_, _ = lj.FindFirstPostID(ctx, client, "news")                        // oldest post
_, _ = lj.FindLastPostID(ctx, client, "news")                         // highest ID on the first journal page

// Render a post as a standalone HTML page
_ = lj.RenderPost(os.Stdout, post)
```

See the [package documentation](https://pkg.go.dev/github.com/wpt/ljp/pkg/lj)
for details.

## Development

```bash
git clone https://github.com/wpt/ljp
cd ljp
go build ./cmd/ljp/
go test ./...
```

Tests use local `httptest` servers and never touch the network.

## License

[MIT](./LICENSE)
