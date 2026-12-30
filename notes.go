package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Notes that are edited on the other side stay in notes/<time>.json beside
// release.json, each as the whole release.json that it was.

const notesTime = "20060102-150405.000"

// oldNotes is an earlier title and text of a release.
type oldNotes struct {
	Until       time.Time // when repokeep saw that they had changed
	Title, Text string
}

// notesOf gets what people write in a release. The rest, such as the number of
// downloads, changes all the time.
func notesOf(raw []byte) (title, text string, err error) {
	var info struct {
		Name        string `json:"name"`
		Body        string `json:"body"`        // GitHub, Forgejo
		Description string `json:"description"` // GitLab
	}
	err = json.Unmarshal(raw, &info)
	return info.Name, info.Body + info.Description, err
}

// keepNotes saves the release.json in dir under notes/ when r has another title
// or text. It is a copy, so a crash before the new one is written loses nothing.
func keepNotes(dir string, r release) (bool, error) {
	if r.nightly {
		return false, nil // new text with every build, and only the newest build is kept
	}
	old, err := os.ReadFile(filepath.Join(dir, "release.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	title, text, err := notesOf(r.raw)
	if err != nil {
		return false, err
	}
	// A damaged file is kept too, somebody may still want to read it.
	if t, x, err := notesOf(old); err == nil && t == title && x == text {
		return false, nil
	}
	notes := filepath.Join(dir, "notes")
	if err := os.MkdirAll(notes, 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(filepath.Join(notes, time.Now().UTC().Format(notesTime)+".json"), old, 0o644)
}

// readNotes returns the earlier notes of a release, the newest first.
func readNotes(dir string) []oldNotes {
	files, _ := os.ReadDir(filepath.Join(dir, "notes")) // sorted by name, so by time
	var all []oldNotes
	for i := len(files) - 1; i >= 0; i-- {
		until, err := time.Parse(notesTime, strings.TrimSuffix(files[i].Name(), ".json"))
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, "notes", files[i].Name()))
		if err != nil {
			continue
		}
		if title, text, err := notesOf(b); err == nil {
			all = append(all, oldNotes{until, title, text})
		}
	}
	return all
}
