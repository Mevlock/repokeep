package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// unwanted are the releases and single files that the user deleted, so that they
// are not fetched again. It is kept in deleted.json beside the backup.
//
//	"v1.0"          -> a whole release
//	"v1.0/app.apk"  -> one file of a release
//
// The value tells which build it was, see build and fileBuild. Folder and file
// names never hold a slash themselves, see fileName.
type unwanted map[string]string

// unwantedKey is the key for one file. folder may be the full path of the release.
func unwantedKey(folder, file string) string { return filepath.Base(folder) + "/" + file }

var unwantedMu sync.Mutex

func unwantedFile(dir string) string { return filepath.Join(dir, "deleted.json") }

func readUnwanted(dir string) (unwanted, error) {
	u := unwanted{}
	err := readJSON(unwantedFile(dir), &u)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return u, err
}

func changeUnwanted(dir string, change func(unwanted)) error {
	unwantedMu.Lock()
	defer unwantedMu.Unlock()
	u, err := readUnwanted(dir)
	if err != nil {
		return err
	}
	change(u)
	return writeJSON(unwantedFile(dir), u)
}

// build tells one nightly from the next, because they often share one tag. A full
// release is known by its tag alone: a file that is added later makes no new release.
func (r release) build() string {
	if !r.nightly {
		return ""
	}
	var ids []string
	for _, a := range r.assets {
		ids = append(ids, a.id)
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

// fileBuild is the same for one file: in a nightly a new file under the old name is
// wanted again, in a full release it is not.
func (r release) fileBuild(a asset) string {
	if !r.nightly {
		return ""
	}
	return a.id
}

// forgetFiles drops the notes about single files of a release that is gone itself.
func forgetFiles(dir, folder string) error {
	u, err := readUnwanted(dir)
	if err != nil {
		return err
	}
	for key := range u {
		if strings.HasPrefix(key, folder+"/") {
			return changeUnwanted(dir, func(u unwanted) {
				for key := range u {
					if strings.HasPrefix(key, folder+"/") {
						delete(u, key)
					}
				}
			})
		}
	}
	return nil
}

// deleteFiles removes single files of a release, such as those for another system,
// and remembers not to fetch them again.
func (s *settings) deleteFiles(name, folder string, files []string) error {
	p, dir, err := s.findBackup(name)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("tick the files first")
	}
	if !plainName(folder) {
		return errors.New("no such release is saved")
	}
	path := filepath.Join(dir, "releases", folder)
	for _, f := range files { // all or nothing
		if !plainName(f) || strings.HasSuffix(f, ".part") {
			return fmt.Errorf("no file %q in this release", f)
		}
		if fi, err := os.Lstat(filepath.Join(path, "files", f)); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("no file %q in this release", realName(f))
		}
	}
	var r release
	if err := readJSON(filepath.Join(path, "release.json"), &r.raw); err != nil {
		return fmt.Errorf("the notes of this release cannot be read: %w", err)
	}
	if r, _, err = p.host.parseRelease(r.raw); err != nil {
		return err
	}
	// A file that the release does not have, such as an older copy, needs no note.
	notes := unwanted{}
	for _, a := range r.assets {
		for _, f := range files {
			if fileName(a.name) == f {
				notes[unwantedKey(folder, f)] = r.fileBuild(a)
			}
		}
	}
	// The order is the same as in deleteRelease, for the same reason.
	if err := changeUnwanted(dir, func(u unwanted) {
		for key, build := range notes {
			u[key] = build
		}
	}); err != nil {
		return err
	}
	undo := func(err error, files []string) error {
		return errors.Join(err, changeUnwanted(dir, func(u unwanted) {
			for _, f := range files {
				delete(u, unwantedKey(folder, f))
			}
		}))
	}
	if strings.EqualFold(s.working(), p.name()) {
		return undo(fmt.Errorf("%s is being saved right now, try again when that is done", p.name()), files)
	}
	if err := dropSums(path, files); err != nil {
		log.Printf("%s: release %s: checksums: %v", p.name(), realName(folder), err) // the health check sorts it out
	}
	defer s.used.old.Store(true)
	for i, f := range files {
		if err := os.Remove(filepath.Join(path, "files", f)); err != nil {
			return undo(err, files[i:]) // the ones before are gone and stay noted
		}
		log.Printf("%s: release %s: %s deleted on the web page", p.name(), realName(folder), realName(f))
	}
	return nil
}

// deleteRelease removes the files of one release and remembers not to fetch it again.
func (s *settings) deleteRelease(name, folder string) error {
	p, dir, err := s.findBackup(name)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "releases", folder)
	if fi, err := os.Stat(path); !plainName(folder) || err != nil || !fi.IsDir() {
		return errors.New("no such release is saved")
	}
	build := ""
	var r release
	if err := readJSON(filepath.Join(path, "release.json"), &r.raw); err == nil {
		if r, _, err = p.host.parseRelease(r.raw); err != nil {
			return err
		}
		build = r.build()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// First the note, then the look at what is going on: a check that starts now sees the note.
	if err := changeUnwanted(dir, func(u unwanted) { u[folder] = build }); err != nil {
		return err
	}
	undo := func(err error) error {
		return errors.Join(err, changeUnwanted(dir, func(u unwanted) { delete(u, folder) }))
	}
	if strings.EqualFold(s.working(), p.name()) {
		return undo(fmt.Errorf("%s is being saved right now, try again when that is done", p.name()))
	}
	data := s.dataDir()
	if err := os.MkdirAll(filepath.Join(data, trash), 0o755); err != nil {
		return undo(err)
	}
	if err := os.Rename(path, filepath.Join(data, trash, fmt.Sprint(time.Now().UnixNano()))); err != nil {
		return undo(err)
	}
	go s.emptyTrash(data)
	log.Printf("%s: release %s deleted on the web page, it will not be fetched again", p.name(), realName(folder))
	return forgetFiles(dir, folder) // the note about the whole release is enough
}

// allowRelease lets a deleted release or file be fetched again, and starts a check.
func (s *settings) allowRelease(name, folder string) error {
	p, dir, err := s.findBackup(name)
	if err != nil {
		return err
	}
	if err := changeUnwanted(dir, func(u unwanted) { delete(u, folder) }); err != nil {
		return err
	}
	s.remember(p.key(), "", time.Time{}) // the other side has nothing new, this one misses something
	return s.checkSoon(p)
}

// checkSoon asks for a check of the list line that p is tracked by.
func (s *settings) checkSoon(p project) error {
	text, err := s.readList()
	if err != nil {
		return err
	}
	entries, _ := s.parseList(strings.NewReader(text))
	if line, ok := findSettings(entries, p.key()); ok && trackedBy(entries, p.key()) != untracked {
		s.request(line.key())
	}
	return nil
}
