// Package lj parses and downloads public LiveJournal posts and comments.
//
// No authentication is required: posts come from their public HTML pages,
// comments from LiveJournal's public comment-thread JSON, and the post index
// from the anonymous XML-RPC interface. A typical caller wires the pieces
// with a [Client]:
//
//	client := lj.NewClient()
//	post, err := lj.ParsePost(ctx, client, "news", 166511)
//	if err != nil { ... }
//	if !post.NoReplies() {
//		post.Comments, err = lj.ParseComments(ctx, client, "news", 166511)
//	}
//
// # Comments
//
// [ParseComments] returns the full reply tree. It reads the __rpc_get_thread
// endpoint (expand_all=1) that LiveJournal's own "expand" links use: paged by
// root threads, with every body and parent link, and with collapsed subtrees
// unfolded per thread. If the first threaded page is unusable it falls back
// to the ?view=flat pages, which carry bodies without parent links. Failures
// later in the fetch return an error. Deleted comments survive as placeholders
// ([Comment.Deleted], empty body) where they still hold live replies.
//
// # Indexing
//
// [WalkPostIndex] lists a journal newest first through XML-RPC getevents,
// with up to 50 posts per request. [FetchFullPostIndex] falls back to monthly
// archives. When XML-RPC explicitly reports [ErrIncompletePostIndex], a
// failed month is an error, as in [FetchArchivedPostIndex].
// [FetchMonthlyPostIndex] walks an explicit month range and errors if any
// requested month fails. [FetchPostIndex] paginates ?skip=N — cheap, but LJ
// caps it and very old posts are missing from it. [Client.SetBaseURL] (for a
// mirror) disables XML-RPC; [Client.SetXMLRPCURL] sets it explicitly.
//
// # Concurrency
//
// One knob, [Client.HTTPConcurrency], drives the Transport's per-host
// connection pool AND the errgroup fan-out for parallel post/comment/image
// fetches. The default 30 sits under LiveJournal's throttling threshold for
// moderate runs; multi-hour archive runs should use ~10. Call
// [Client.SetConcurrency] to retune both in lockstep — direct field assignment
// changes only the errgroup width and leaves the Transport pool stale.
//
// # Image download
//
// Set [Client.ImagesDir] to a writable directory to download inline and
// responsive images in post and comment bodies, and comment avatars.
// Files are named {sha256_16hex}.{ext} using the detected image type.
// Failed sources are kept and reported by [Post.HasMissingImages] once the
// comments are attached. Image downloads are skipped for [FormatText].
//
// [Client.ImagesDir] says where bytes are written; [Client.ImagesRef] says what
// prefix goes into the rewritten src, and defaults to ImagesDir. Set ImagesRef
// whenever you save the body somewhere other than the working directory — a
// browser resolves a relative src against the document's own URL, so a body
// written to posts/123.html with images in img/ needs ImagesRef "../img".
//
// # Body format
//
// [Client.BodyFormat] controls the Body field on [Post] and [Comment]: one of
// [FormatHTML] (default), [FormatMarkdown] (own goquery-based converter; <br>
// becomes a CommonMark hard line break), or [FormatText] (plain text).
package lj
