package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// trash holds deleted backups for the moment it takes to remove them.
const trash = ".trash"

// saved are the settings made on the web page. They win over the environment.
type saved struct {
	Data  string   `json:"data,omitempty"`
	Every string   `json:"every,omitempty"`
	Skip  []string `json:"skip,omitempty"` // replaced as a whole, never changed in place
	Sites []site   `json:"sites,omitempty"`
}

// saveOwn changes the settings made on the web page, on disk first.
func (s *settings) saveOwn(change func(*saved)) error {
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	s.mu.Lock()
	own := s.own
	s.mu.Unlock()
	own.Sites = append([]site(nil), own.Sites...)
	change(&own)
	if err := writeJSONMode(s.savedFile(), own, 0o600); err != nil { // it can hold tokens
		return err
	}
	s.mu.Lock()
	s.own = own
	s.mu.Unlock()
	return s.useSites(own.Sites)
}

func (s *settings) savedFile() string { return filepath.Join(filepath.Dir(s.list), "settings.json") }

func (s *settings) dataDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data
}

// openData gets a storage folder ready: it exists, is writable, and no other repokeep uses it.
func (s *settings) openData(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return err
	}
	f.Close()
	os.Remove(f.Name())

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked[dir] {
		return nil
	}
	// The lock stays until the program ends: a project may still be on its way to this folder.
	if err := lockFile(filepath.Join(dir, ".repokeep.lock")); err != nil {
		return fmt.Errorf("another repokeep may be using %s: %w", dir, err)
	}
	s.locked[dir] = true
	go s.emptyTrash(dir) // left over from a stop halfway
	return nil
}

// setData changes the storage folder. Files in the old folder stay there.
func (s *settings) setData(dir string) error {
	if !filepath.IsAbs(dir) {
		return errors.New("enter the full path of a folder")
	}
	dir = filepath.Clean(dir)
	if dir == s.dataDir() {
		return nil
	}
	if err := s.openData(dir); err != nil {
		return err
	}
	if err := s.saveOwn(func(own *saved) { own.Data = dir }); err != nil {
		return err
	}
	s.mu.Lock()
	s.data = dir
	s.mu.Unlock()
	return nil
}

// deleteBackup removes the saved files of a project that is no longer tracked.
func (s *settings) deleteBackup(name string) error {
	p, err := s.parseLine([]string{name})
	if err != nil {
		return err
	}
	// Hold the list, so the project cannot be added again before its folder is out of the way.
	listMu.Lock()
	defer listMu.Unlock()
	if on, err := s.isTracked(p); err != nil {
		return err
	} else if on {
		return fmt.Errorf("%s is still tracked, remove it first", name)
	}
	if strings.EqualFold(s.working(), p.name()) {
		return fmt.Errorf("%s is being saved right now, try again when that is done", name)
	}
	data := s.dataDir()
	dir := p.dir(data)
	if _, err := os.Stat(filepath.Join(dir, "status.json")); err != nil {
		return fmt.Errorf("no backup of %s found", name)
	}
	if err := os.MkdirAll(filepath.Join(data, trash), 0o755); err != nil {
		return err
	}
	// Moving is instant, removing a large backup is not.
	if err := os.Rename(dir, filepath.Join(data, trash, fmt.Sprint(time.Now().UnixNano()))); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.known, p.key())
	s.mu.Unlock()
	s.remember(p.key(), "", time.Time{})
	os.Remove(filepath.Dir(dir)) // the owner's folder, only works when it is empty
	go s.emptyTrash(data)
	return nil
}

// mustTrim tells whether old releases of p must go. A round that still works with
// the number from before the edit has to leave them alone.
func (s *settings) mustTrim(p project) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.trim[p.key()]
	return ok && n == p.releases
}

// trimReleases deletes the saved releases that are not in keep.
func (s *settings) trimReleases(p project, dir string, keep map[string]bool) ([]string, error) {
	items, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	n := 0
	for _, it := range items {
		if !it.IsDir() || keep[it.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, it.Name())); err != nil {
			return nil, err
		}
		n++
	}
	s.mu.Lock()
	delete(s.trim, p.key())
	s.mu.Unlock()
	if n == 0 {
		return nil, nil
	}
	return []string{fmt.Sprintf("%d saved releases deleted as asked", n)}, nil
}

// usedSpace remembers the size of the storage folder until something changes in it,
// because counting many files takes time and wakes the disks.
type usedSpace struct {
	mu   sync.Mutex
	dir  string
	at   time.Time
	size int64
	old  atomic.Bool // something changed since
}

func (u *usedSpace) of(dir string) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.dir != dir || (time.Since(u.at) > 10*time.Second && u.old.Load()) {
		u.old.Store(false) // before counting, so that a change meanwhile counts next time
		u.size = folderSize(dir)
		u.dir, u.at = dir, time.Now()
	}
	return u.size
}

func (s *settings) emptyTrash(data string) {
	defer s.used.old.Store(true)
	if err := os.RemoveAll(filepath.Join(data, trash)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("ERROR removing deleted files, trying again at the next start: %v", err)
	}
}

func (s *settings) isTracked(p project) (bool, error) {
	text, err := s.readList()
	if err != nil {
		return false, err
	}
	entries, _ := s.parseList(strings.NewReader(text))
	return trackedBy(entries, p.key()) != untracked, nil
}
