package lj

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/sync/errgroup"
)

var imageExts = []string{".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif", ".bmp", ".svg"}

// One archive is shared by the bodies and avatars fetched for a post. The
// first request for a URL opens the destination and copies the asset. Repeated
// references reuse that result, including failures, for the rest of the fetch.
type imageArchive struct {
	client *Client
	page   *url.URL
	files  sync.Map // source URL -> func() (filename string, err error)
	open   func() (*os.Root, error)
	root   *os.Root
}

func newImageArchive(client *Client, pageURL string) *imageArchive {
	page, _ := url.Parse(pageURL)
	a := &imageArchive{client: client, page: page}
	a.open = sync.OnceValues(func() (*os.Root, error) {
		if err := os.MkdirAll(client.ImagesDir, 0755); err != nil {
			return nil, err
		}
		root, err := os.OpenRoot(client.ImagesDir)
		a.root = root
		return root, err
	})
	return a
}

func (a *imageArchive) close() {
	if a.root != nil {
		a.root.Close()
	}
}

func (a *imageArchive) localize(ctx context.Context, raw string) (ref string, failed bool) {
	src := strings.TrimSpace(raw)
	if src == "" || strings.HasPrefix(src, "#") {
		return raw, false
	}
	u, err := url.Parse(src)
	if err != nil {
		return raw, false
	}
	if strings.HasPrefix(src, "//") {
		u.Scheme = "https"
	} else if !u.IsAbs() && a.page != nil {
		u = a.page.ResolveReference(u)
		src = u.String()
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return raw, false
	}

	fetchURL := u.String()
	load := sync.OnceValues(func() (string, error) {
		root, err := a.open()
		if err == nil {
			hash := fmt.Sprintf("%x", sha256.Sum256([]byte(src)))[:16]
			var name string
			name, err = a.client.downloadImage(ctx, root, hash, fetchURL)
			if err == nil {
				return name, nil
			}
		}
		a.client.log().Warn("image download failed", "url", fetchURL, "err", err)
		return "", err
	})
	shared, _ := a.files.LoadOrStore(src, load)
	name, err := shared.(func() (string, error))()
	if err != nil {
		return fetchURL, true
	}
	return a.client.imageReference(name), false
}

func (c *Client) imageReference(name string) string {
	ref := filepath.Join(c.imagesRef(), name)
	slash := filepath.ToSlash(ref)
	if filepath.IsAbs(ref) && filepath.VolumeName(ref) != "" {
		// A drive-qualified path looks like a URL scheme to browsers.
		if host, share, ok := strings.Cut(strings.TrimPrefix(slash, "//"), "/"); ok && strings.HasPrefix(slash, "//") {
			return (&url.URL{Scheme: "file", Host: host, Path: "/" + share}).String()
		}
		return (&url.URL{Scheme: "file", Path: "/" + slash}).String()
	}
	return (&url.URL{Path: slash}).String()
}

func (a *imageArchive) rewriteBody(ctx context.Context, body string) (string, bool) {
	lower := strings.ToLower(body)
	if !strings.Contains(lower, "<img") && !strings.Contains(lower, "<picture") {
		return body, false
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<div>" + body + "</div>"))
	if err != nil {
		return body, false
	}
	elements := doc.Find("img, picture source")
	type attrs struct {
		src, srcset string
		failed      bool
	}
	results := make([]attrs, elements.Length())
	var group errgroup.Group
	group.SetLimit(a.client.concurrency())
	elements.Each(func(i int, sel *goquery.Selection) {
		src := sel.AttrOr("data-src", "")
		if strings.TrimSpace(src) == "" {
			src = sel.AttrOr("src", "")
		}
		srcset := sel.AttrOr("data-srcset", "")
		if strings.TrimSpace(srcset) == "" {
			srcset = sel.AttrOr("srcset", "")
		}
		group.Go(func() error {
			localSrc, failed := a.localize(ctx, src)
			localSet := rewriteSrcset(srcset, func(src string) string {
				local, failedDownload := a.localize(ctx, src)
				failed = failed || failedDownload
				return local
			})
			results[i] = attrs{localSrc, localSet, failed}
			return nil
		})
	})
	_ = group.Wait()

	failed := false
	elements.Each(func(i int, sel *goquery.Selection) {
		result := results[i]
		if result.src != "" {
			sel.SetAttr("src", result.src).RemoveAttr("data-src")
		}
		if result.srcset != "" {
			sel.SetAttr("srcset", result.srcset).RemoveAttr("data-srcset")
		}
		failed = failed || result.failed
	})
	output, _ := doc.Find("div").First().Html()
	return output, failed
}

// rewriteSrcset preserves descriptors and commas inside URL tokens, including
// the comma in a data URL. The HTML srcset tokenizer treats trailing commas
// and commas after descriptors as separators.
func rewriteSrcset(input string, rewrite func(string) string) string {
	const whitespace = " \t\r\n\f"
	var candidates []string
	for rest := strings.TrimLeft(input, whitespace+","); rest != ""; rest = strings.TrimLeft(rest, whitespace+",") {
		end := strings.IndexAny(rest, whitespace)
		if end < 0 {
			end = len(rest)
		}
		src := rest[:end]
		rest = rest[end:]
		if trimmed := strings.TrimRight(src, ","); trimmed != src {
			candidates = append(candidates, rewrite(trimmed))
			continue
		}
		end = len(rest)
		inParens := false
		for i, ch := range rest {
			if ch == ',' && !inParens {
				end = i
				break
			}
			if ch == '(' || ch == ')' {
				inParens = ch == '('
			}
		}
		candidate := rewrite(src)
		if descriptors := strings.TrimSpace(rest[:end]); descriptors != "" {
			candidate += " " + descriptors
		}
		candidates = append(candidates, candidate)
		rest = rest[end:]
	}
	return strings.Join(candidates, ", ")
}

func (c *Client) downloadImage(ctx context.Context, root *os.Root, hash, source string) (string, error) {
	name, misnamed, ext := cachedImage(root, hash)
	if name != "" {
		return name, nil
	}
	if misnamed != "" {
		// Keep the old path for existing archives. Publish a correctly named
		// copy for new archives, even if the original URL is gone.
		file, err := root.Open(misnamed)
		if err == nil {
			defer file.Close()
			return saveImage(root, hash+ext, file)
		}
	}
	resp, err := c.Get(ctx, source)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body := bufio.NewReader(resp.Body)
	ext, err = imageExtension(body)
	if err != nil {
		return "", err
	}
	return saveImage(root, hash+ext, body)
}

func cachedImage(root *os.Root, hash string) (name, misnamed, actualExt string) {
	for _, ext := range imageExts {
		name := hash + ext
		file, err := root.Open(name)
		if err != nil {
			continue
		}
		actual, err := imageExtension(bufio.NewReader(file))
		file.Close()
		if err != nil {
			continue
		}
		if actual == ext || actual == ".jpg" && ext == ".jpeg" {
			return name, "", ""
		}
		if misnamed == "" {
			misnamed, actualExt = name, actual
		}
	}
	return "", misnamed, actualExt
}

func saveImage(root *os.Root, name string, src io.Reader) (string, error) {
	tmp := ".ljp-" + rand.Text() + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return "", err
	}
	defer root.Remove(tmp)
	_, copyErr := io.Copy(f, src)
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", err
	}
	if err := root.Rename(tmp, name); err != nil {
		return "", err
	}
	return name, nil
}

// Look at the payload because old image hosts and proxies can return an SVG
// or even an HTML error page at a URL advertised as a JPEG.
func imageExtension(body *bufio.Reader) (string, error) {
	head, err := body.Peek(body.Size())
	if err != nil && err != io.EOF {
		return "", err
	}
	switch http.DetectContentType(head) {
	case "image/jpeg":
		return ".jpg", nil
	case "image/png":
		return ".png", nil
	case "image/gif":
		return ".gif", nil
	case "image/webp":
		return ".webp", nil
	case "image/bmp":
		return ".bmp", nil
	}
	if len(head) >= 16 && string(head[4:8]) == "ftyp" {
		end := min(uint64(len(head)), uint64(binary.BigEndian.Uint32(head[:4])))
		if string(head[8:12]) == "avif" || string(head[8:12]) == "avis" {
			return ".avif", nil
		}
		for i := uint64(16); i+4 <= end; i += 4 {
			if string(head[i:i+4]) == "avif" || string(head[i:i+4]) == "avis" {
				return ".avif", nil
			}
		}
	}
	xmlStart := bytes.TrimSpace(bytes.TrimPrefix(head, []byte{0xef, 0xbb, 0xbf}))
	if bytes.HasPrefix(xmlStart, []byte("<")) {
		dec := xml.NewDecoder(bytes.NewReader(xmlStart))
		for {
			tok, err := dec.Token()
			if err != nil {
				break
			}
			if start, ok := tok.(xml.StartElement); ok {
				if start.Name.Local == "svg" {
					return ".svg", nil
				}
				break
			}
		}
	}
	return "", errors.New("response is empty or does not contain a supported image")
}
