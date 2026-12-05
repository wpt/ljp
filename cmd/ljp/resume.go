package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wpt/ljp/pkg/lj"
)

const archiveHeader = "<!-- ljp archive "

// Directory outputs record the request options already satisfied by each file.
// Keeping this state in the post makes publication and resume one atomic write.
type archiveOptions struct {
	BodyFormat string `json:"body_format,omitempty"`
	Comments   bool   `json:"comments,omitempty"`
	ImagePath  string `json:"image_path,omitempty"`
}

type archiveState struct {
	archiveOptions
	HasReplies bool `json:"has_replies,omitempty"`
}

func archiveOptionsFor(client *lj.Client, comments bool) archiveOptions {
	options := archiveOptions{Comments: comments}
	if client.BodyFormat != lj.FormatHTML {
		options.BodyFormat = client.BodyFormat
	}
	if client.ImagesDir != "" && client.BodyFormat != lj.FormatText {
		prefix := client.ImagesRef
		if prefix == "" {
			prefix = client.ImagesDir
		}
		options.ImagePath = filepath.ToSlash(filepath.Clean(prefix))
	}
	return options
}

func scanExistingPosts(dir, ext string, required archiveOptions, withReplies bool) (map[int]bool, error) {
	ids := make(map[int]bool)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return ids, nil
		}
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || filepath.Ext(name) != ext {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSuffix(name, ext))
		if err != nil || id <= 0 {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() == 0 {
			continue
		}
		state := readArchiveState(filepath.Join(dir, name), ext)
		if state == nil {
			// Older files carry no proof that comments or images were fetched.
			if required == (archiveOptions{}) && !withReplies {
				ids[id] = true
			}
			continue
		}
		if state.BodyFormat == required.BodyFormat &&
			(!required.Comments || state.Comments) &&
			(required.ImagePath == "" || state.ImagePath == required.ImagePath) &&
			(!withReplies || state.HasReplies) {
			ids[id] = true
		}
	}
	return ids, nil
}

func readArchiveState(path, ext string) *archiveState {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var state archiveState
	if ext == ".html" {
		line, err := bufio.NewReader(f).ReadString('\n')
		header, found := strings.CutPrefix(line, archiveHeader)
		header, closed := strings.CutSuffix(strings.TrimSpace(header), " -->")
		if err != nil || !found || !closed || json.Unmarshal([]byte(header), &state) != nil {
			return nil
		}
		return &state
	}
	// The writer puts _ljp first. Read only the header so resuming an archive
	// does not decode every comment tree again.
	dec := json.NewDecoder(f)
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil
	}
	if key, err := dec.Token(); err != nil || key != "_ljp" {
		return nil
	}
	if err := dec.Decode(&state); err != nil {
		return nil
	}
	return &state
}
