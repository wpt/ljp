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
// unfolded per thread. If that endpoint is unusable it falls back to the
// ?view=flat pages, which carry every body but no parent links, so the
// fallback result is flat. Deleted comments survive only as placeholders
// ([Comment.Deleted], empty body) where they still hold live replies.
//
// # Indexing
//
// [WalkPostIndex] lists a journal newest → oldest through XML-RPC getevents:
// 50 posts per request, with exact reply counts. [FetchFullPostIndex] uses it
// and falls back to walking /YYYY/MM/ monthly archive pages (one request per
// month since 1999, tolerant of individual failed months).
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
// Set [Client.ImagesDir] to a writable directory and ParsePost will fetch
// every http(s) <img src> in the post body — and ParseComments in every
// comment body — to {dir}/{sha256_16hex}.{ext}, rewriting src to the local
// path. Skipped for [FormatText], where the rewritten src would be discarded.
// data:/javascript:/vbscript: URIs and non-http(s) URLs are skipped.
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
