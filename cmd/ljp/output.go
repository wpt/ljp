package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/wpt/ljp/pkg/lj"
)

// newJSONEncoder builds the encoder used everywhere the CLI emits post JSON:
// HTML chars stay unescaped (post bodies contain raw '<', '>'; downstream
// consumers must re-escape before embedding in HTML), indent when pretty.
func newJSONEncoder(w io.Writer, pretty bool) *json.Encoder {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if pretty {
		enc.SetIndent("", "  ")
	}
	return enc
}

// makePostWriter returns a writer closure for the current output mode.
// Construction-time errors (e.g. MkdirAll failure) are returned now, not
// silently captured into every per-post call.
func makePostWriter(dir string, pretty bool, render bool, options archiveOptions) (func(*lj.Post) error, error) {
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("creating output dir: %w", err)
		}
		ext := ".json"
		if render {
			ext = ".html"
		}
		return func(p *lj.Post) error {
			return writePostFile(dir, ext, p, pretty, render, options)
		}, nil
	}
	if render {
		return func(p *lj.Post) error {
			return lj.RenderPost(os.Stdout, p)
		}, nil
	}
	enc := newJSONEncoder(os.Stdout, pretty)
	return func(p *lj.Post) error {
		return enc.Encode(p)
	}, nil
}

// writeFileAtomic writes to final via a unique sibling temp file, so a
// crashed/cancelled run can't leave a half-written file at final. Shared by
// the per-post writers and the archive index writer so both get identical
// crash-atomicity. Not fsynced (program-crash atomicity only, not power-loss
// durability).
func writeFileAtomic(final string, write func(io.Writer) error) error {
	tmp := filepath.Join(filepath.Dir(final), ".ljp-"+rand.Text()+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	writeErr := write(f)
	closeErr := f.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		return writeErr
	}
	return os.Rename(tmp, final)
}

// writePostFile writes a single post to {dir}/{id}{ext} atomically, so a
// half-written file can't block --resume.
func writePostFile(dir, ext string, p *lj.Post, pretty, render bool, options archiveOptions) error {
	final := filepath.Join(dir, fmt.Sprintf("%d%s", p.ID, ext))
	return writeFileAtomic(final, func(w io.Writer) error {
		state := archiveState{archiveOptions: options, HasReplies: len(p.Comments) > 0}
		if p.HasMissingImages() {
			state.ImagePath = ""
		}
		if render {
			if state != (archiveState{}) {
				header, err := json.Marshal(state)
				if err != nil {
					return err
				}
				if _, err := fmt.Fprintf(w, "%s%s -->\n", archiveHeader, header); err != nil {
					return err
				}
			}
			return lj.RenderPost(w, p)
		}
		return newJSONEncoder(w, pretty).Encode(struct {
			State archiveState `json:"_ljp,omitzero"`
			*lj.Post
		}{state, p})
	})
}

func writePost(post *lj.Post, output string, pretty bool, render bool) error {
	if output == "" {
		if render {
			return lj.RenderPost(os.Stdout, post)
		}
		return newJSONEncoder(os.Stdout, pretty).Encode(post)
	}

	// Atomic like the --dir writers: an interrupted run must not leave a
	// truncated file in place of a previous good one.
	if err := writeFileAtomic(output, func(w io.Writer) error {
		if render {
			return lj.RenderPost(w, post)
		}
		return newJSONEncoder(w, pretty).Encode(post)
	}); err != nil {
		return fmt.Errorf("writing %s: %w", output, err)
	}
	fmt.Fprintf(os.Stderr, "Written to %s\n", output)
	return nil
}

// makeSyncPostWriter wraps makePostWriter with a mutex for concurrent use.
func makeSyncPostWriter(dir string, pretty bool, render bool, options archiveOptions) (func(*lj.Post) error, error) {
	inner, err := makePostWriter(dir, pretty, render, options)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	return func(p *lj.Post) error {
		mu.Lock()
		defer mu.Unlock()
		return inner(p)
	}, nil
}
