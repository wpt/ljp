package lj

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

// HTMLToMarkdown converts HTML to Markdown. Handles the subset of HTML found in
// LiveJournal posts: p, div, br, b/strong, i/em, s/strike/del, a, img,
// blockquote, ul/ol/li (including nesting), h1-h6, pre/code, hr, tables, center.
func HTMLToMarkdown(htmlStr string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<div>" + htmlStr + "</div>"))
	if err != nil {
		return stripTags(htmlStr)
	}
	out := strings.TrimSpace(tidyMarkdown(nodeToMarkdown(doc.Find("div").First())))
	// A stray closing tag in the input can break the wrapper-<div> trick, leaving
	// real content as a sibling outside the div. If the wrapped parse came back
	// empty despite non-empty input, reparse without the wrapper.
	if out == "" && strings.TrimSpace(htmlStr) != "" {
		if doc2, err2 := goquery.NewDocumentFromReader(strings.NewReader(htmlStr)); err2 == nil {
			out = strings.TrimSpace(tidyMarkdown(nodeToMarkdown(doc2.Find("body"))))
		}
	}
	return out
}

func nodeToMarkdown(s *goquery.Selection) string {
	var buf strings.Builder
	s.Contents().Each(func(_ int, child *goquery.Selection) {
		buf.WriteString(renderNode(child))
	})
	return buf.String()
}

// renderNode renders a single DOM node to Markdown.
func renderNode(child *goquery.Selection) string {
	node := child.Get(0)
	if node == nil {
		return ""
	}
	if node.Type == html.TextNode {
		// A newline in HTML source is just whitespace — a browser renders it as
		// a space. Kept verbatim it would end the Markdown line, and next to a
		// <br> it turned a line break into a paragraph break.
		return escapeMarkdown(sourceNewlines.ReplaceAllString(node.Data, " "))
	}
	if node.Type != html.ElementNode {
		return ""
	}

	switch goquery.NodeName(child) {
	case "br":
		return hardBreak + "\n"
	case "p":
		return "\n\n" + trimBlock(nodeToMarkdown(child)) + "\n\n"
	case "div":
		// Line-level container: one newline so div-per-line posts don't collapse
		// onto a single line, but not a full paragraph break.
		return "\n" + trimBlock(nodeToMarkdown(child)) + "\n"
	case "b", "strong":
		return emphasis("**", nodeToMarkdown(child))
	case "i", "em":
		return emphasis("*", nodeToMarkdown(child))
	case "s", "strike", "del":
		return emphasis("~~", nodeToMarkdown(child))
	case "code":
		// Inline code: take raw text so its contents aren't Markdown-escaped.
		return "`" + child.Text() + "`"
	case "pre":
		return "\n\n```\n" + strings.Trim(child.Text(), "\n") + "\n```\n\n"
	case "a":
		href, _ := child.Attr("href")
		text := trimBlock(nodeToMarkdown(child))
		if href != "" && text != "" {
			return fmt.Sprintf("[%s](%s)", text, href)
		}
		return text
	case "img":
		src, _ := child.Attr("src")
		alt, _ := child.Attr("alt")
		return fmt.Sprintf("![%s](%s)", alt, src)
	case "blockquote":
		inner := trimBlock(nodeToMarkdown(child))
		var buf strings.Builder
		buf.WriteString("\n\n")
		for _, line := range strings.Split(inner, "\n") {
			buf.WriteString("> ")
			buf.WriteString(line)
			buf.WriteString("\n")
		}
		buf.WriteString("\n")
		return buf.String()
	case "ul":
		return "\n" + renderList(child, false, 0) + "\n"
	case "ol":
		return "\n" + renderList(child, true, 0) + "\n"
	case "hr":
		return "\n\n---\n\n"
	case "h1":
		return "\n\n# " + trimBlock(nodeToMarkdown(child)) + "\n\n"
	case "h2":
		return "\n\n## " + trimBlock(nodeToMarkdown(child)) + "\n\n"
	case "h3":
		return "\n\n### " + trimBlock(nodeToMarkdown(child)) + "\n\n"
	case "h4", "h5", "h6":
		return "\n\n#### " + trimBlock(nodeToMarkdown(child)) + "\n\n"
	case "tr":
		return "\n" + trimBlock(nodeToMarkdown(child)) + "\n"
	case "td", "th":
		return trimBlock(nodeToMarkdown(child)) + " "
	case "center":
		return nodeToMarkdown(child)
	case "li":
		// li is normally consumed by renderList; if it appears loose, just emit
		// its content.
		return nodeToMarkdown(child)
	default:
		// Unknown tags: recurse into children.
		return nodeToMarkdown(child)
	}
}

// renderList renders a ul/ol at the given nesting depth. Nested lists inside an
// <li> are indented two spaces per level so the structure survives.
func renderList(list *goquery.Selection, ordered bool, depth int) string {
	var buf strings.Builder
	n := 0
	list.Children().Each(func(_ int, li *goquery.Selection) {
		if goquery.NodeName(li) != "li" {
			return
		}
		n++
		buf.WriteString(renderListItem(li, ordered, depth, n))
	})
	return buf.String()
}

func renderListItem(li *goquery.Selection, ordered bool, depth, n int) string {
	indent := strings.Repeat("  ", depth)
	marker := "- "
	if ordered {
		marker = fmt.Sprintf("%d. ", n)
	}
	var inline, nested strings.Builder
	li.Contents().Each(func(_ int, child *goquery.Selection) {
		switch goquery.NodeName(child) {
		case "ul":
			nested.WriteString(renderList(child, false, depth+1))
		case "ol":
			nested.WriteString(renderList(child, true, depth+1))
		default:
			inline.WriteString(renderNode(child))
		}
	})
	return indent + marker + trimBlock(inline.String()) + "\n" + nested.String()
}

// emphasis wraps inner in marker, but moves any leading/trailing whitespace
// outside the markers — "** text **" is invalid CommonMark emphasis, "**text**"
// with the spaces around it is correct.
func emphasis(marker, inner string) string {
	trimmedLeft := strings.TrimLeft(inner, " \t\n"+hardBreak)
	lead := inner[:len(inner)-len(trimmedLeft)]
	core := strings.TrimRight(trimmedLeft, " \t\n"+hardBreak)
	trail := trimmedLeft[len(core):]
	if core == "" {
		return inner // nothing to emphasize
	}
	return lead + marker + core + marker + trail
}

// mdEscaper escapes the Markdown metacharacters that would otherwise turn
// literal post text (a*b, file_name, [x]) into formatting. Backslash is escaped
// first via the replacer's left-to-right single pass.
var mdEscaper = strings.NewReplacer(
	hardBreak, "", // reserved as the <br> marker
	`\`, `\\`,
	"`", "\\`",
	"*", `\*`,
	"_", `\_`,
	"[", `\[`,
	"]", `\]`,
)

// sourceNewlines is a whitespace run that contains a line break.
var sourceNewlines = regexp.MustCompile(`[ \t]*[\r\n][\s]*`)

func escapeMarkdown(s string) string {
	return mdEscaper.Replace(s)
}

// hardBreak marks the end of a line produced by <br>. A lone newline is a soft
// break in Markdown — renderers join it with the next line — while LJ markup
// uses <br> for every visible line break. tidyMarkdown turns the marker into a
// CommonMark hard break (backslash at end of line) wherever text continues on
// the next line, and drops it before a blank line or at the end of a block,
// where a break means nothing and the backslash would render literally.
const hardBreak = "\x00"

// trimBlock is strings.TrimSpace that also drops <br> markers at the edges of
// a block: a break at the very start or end of a paragraph means nothing.
func trimBlock(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r == 0 || unicode.IsSpace(r) })
}

// blankLine reports whether ln has no content once whitespace, <br> markers
// and blockquote prefixes are stripped.
func blankLine(ln string) bool {
	return strings.TrimLeft(strings.TrimRight(ln, " \t"+hardBreak), "> ") == ""
}

// tidyMarkdown resolves <br> markers (see hardBreak), collapses runs of blank
// lines to a single blank line and trims trailing whitespace, so the per-node
// "\n\n" block padding doesn't pile up.
func tidyMarkdown(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		if !strings.Contains(ln, hardBreak) {
			continue
		}
		breakAtEnd := strings.HasSuffix(strings.TrimRight(ln, " \t"), hardBreak)
		ln = strings.TrimRight(strings.ReplaceAll(ln, hardBreak, ""), " \t")
		if breakAtEnd && !blankLine(ln) && i+1 < len(lines) && !blankLine(lines[i+1]) {
			ln += `\`
			// "<br>\n  text": the source newline collapsed to a space; it must
			// not indent the continuation line.
			lines[i+1] = strings.TrimLeft(lines[i+1], " \t")
		}
		lines[i] = ln
	}
	out := make([]string, 0, len(lines))
	blanks := 0
	for _, ln := range lines {
		ln = strings.TrimRight(ln, " \t")
		if ln != "" && blankLine(ln) {
			ln = strings.TrimRight(ln, " ") // "> " (blank quote line) → ">"
		}
		if ln == "" {
			blanks++
			if blanks > 1 {
				continue
			}
		} else {
			blanks = 0
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

// htmlToText converts HTML to plain text, inserting newlines at block
// boundaries so words don't glue across paragraphs/lines (goquery's .Text()
// concatenates with no separators).
func htmlToText(htmlStr string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<div>" + htmlStr + "</div>"))
	if err != nil {
		return tidyText(stripTags(htmlStr))
	}
	var buf strings.Builder
	textWalk(doc.Find("div").First(), &buf)
	out := tidyText(buf.String())
	if out == "" && strings.TrimSpace(htmlStr) != "" {
		// Stray-tag fallback, as in HTMLToMarkdown.
		if doc2, err2 := goquery.NewDocumentFromReader(strings.NewReader(htmlStr)); err2 == nil {
			var b2 strings.Builder
			textWalk(doc2.Find("body"), &b2)
			out = tidyText(b2.String())
		}
	}
	return out
}

func textWalk(s *goquery.Selection, buf *strings.Builder) {
	s.Contents().Each(func(_ int, child *goquery.Selection) {
		node := child.Get(0)
		if node == nil {
			return
		}
		if node.Type == html.TextNode {
			buf.WriteString(node.Data)
			return
		}
		if node.Type != html.ElementNode {
			return
		}
		switch goquery.NodeName(child) {
		case "br":
			buf.WriteString("\n")
		case "p", "div", "li", "blockquote", "tr", "ul", "ol", "table",
			"h1", "h2", "h3", "h4", "h5", "h6", "pre", "hr":
			buf.WriteString("\n")
			textWalk(child, buf)
			buf.WriteString("\n")
		case "td", "th":
			textWalk(child, buf)
			buf.WriteString(" ")
		default:
			textWalk(child, buf)
		}
	})
}

// tidyText trims each line and collapses runs of blank lines to one.
func tidyText(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blanks := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			blanks++
			if blanks > 1 {
				continue
			}
		} else {
			blanks = 0
		}
		out = append(out, ln)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func stripTags(htmlStr string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil {
		return htmlStr
	}
	return doc.Text()
}

// formatBody converts raw body HTML to format, which must be a normalized
// value from Client.effectiveFormat. Shared by the post body and comment
// bodies so output is consistent across both.
func formatBody(format, raw string) string {
	switch format {
	case FormatMarkdown:
		return HTMLToMarkdown(raw)
	case FormatText:
		return htmlToText(raw)
	default:
		return raw
	}
}
