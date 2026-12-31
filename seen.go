package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
)

// The disks with the backups must be able to sleep while nothing changes. So a
// check first looks at the other side only, and compares that with what it saw
// after the last good backup. That is kept in seen.json beside the project list,
// which can be on another disk. The states of all backups are kept in memory.

// seen is what repokeep remembers of one project.
type seen struct {
	Print string    `json:"print"` // stands for everything a backup would save
	Full  time.Time `json:"full"`  // LastCheck in the status.json that belongs to it
	Check time.Time `json:"check"` // last look that found nothing new
}

func (s *settings) seenFile() string { return filepath.Join(filepath.Dir(s.list), "seen.json") }

// look is what the other side has now.
type look struct {
	print    string // empty = not known, so do a full check
	releases []release
	listed   bool  // releases is filled in
	err      error // the other side refused, and a full check would only find the same
}

// lookAt asks the other side without touching the backup.
func (s *settings) lookAt(ctx context.Context, p project) look {
	var l look
	h := sha256.New()
	fmt.Fprintf(h, "%q %d %v %q %d\n", p.dir(s.dataDir()), p.releases, p.wiki, p.skip, s.maxAsset)
	web := p.host.web + "/" + p.path
	addresses := []string{web + ".git"}
	if p.wiki {
		addresses = append(addresses, web+".wiki.git")
	}
	for _, a := range addresses {
		out, err := git(ctx, p.host, "", "", "ls-remote", "--symref", a, "HEAD", "refs/heads/*", "refs/tags/*")
		fmt.Fprintf(h, "%q %v\n", out, err)
		l.err = errors.Join(l.err, err)
	}
	if p.releases != 0 {
		list, err := p.host.listReleases(ctx, p.path, p.releases)
		var limit limitError
		if errors.As(err, &limit) {
			return l // a full check deals with it, and comes back when the limit ends
		}
		l.err = errors.Join(l.err, err)
		l.releases, l.listed = list, err == nil
		fmt.Fprintf(h, "%v\n", err)
		for _, r := range list {
			title, text, _ := notesOf(r.raw)
			fmt.Fprintf(h, "%q %v %q %q\n", r.tag, r.nightly, title, text)
			for _, a := range r.assets {
				fmt.Fprintf(h, "%q %q\n", a.id, a.name)
			}
		}
	}
	l.print = fmt.Sprintf("%x", h.Sum(nil))
	return l
}

// unchanged tells whether the backup of p is up to date with what l saw. It does
// not touch the disk of the backups, except for the first time after a start.
func (s *settings) unchanged(p project, l look) (state, bool) {
	if l.print == "" {
		return state{}, false
	}
	if _, err := s.states(); err != nil {
		return state{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, saved := s.known[p.key()]
	e := s.seen[p.key()]
	_, trim := s.trim[p.key()]
	// Another storage folder, or an older copy of it, has another time in it.
	if !saved || trim || e.Print != l.print || !e.Full.Equal(st.LastCheck) || st.HealthProblem != "" || (st.Error == "") != (l.err == nil) {
		return state{}, false
	}
	e.Check = time.Now().UTC().Truncate(time.Second)
	s.seen[p.key()] = e
	s.saveSeen()
	return st, true
}

// remember notes what a full check has saved. An empty print forgets the project,
// so that the next check is a full one.
func (s *settings) remember(key, print string, full time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if print == "" {
		if _, ok := s.seen[key]; !ok {
			return
		}
		delete(s.seen, key)
	} else {
		if s.seen == nil {
			s.seen = map[string]seen{}
		}
		s.seen[key] = seen{Print: print, Full: full, Check: full}
	}
	s.saveSeen()
}

// saveSeen needs s.mu. Without the file the next checks are full ones, no more.
func (s *settings) saveSeen() {
	if s.list == "" {
		return
	}
	if err := writeJSON(s.seenFile(), s.seen); err != nil {
		log.Printf("ERROR %v", err)
	}
}

// states returns the state of every backup, from memory after the first time.
func (s *settings) states() ([]state, error) {
	data := s.dataDir()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known == nil || s.knownDir != data {
		all, err := readStates(data)
		if err != nil {
			return nil, err
		}
		s.known, s.knownDir = map[string]state{}, data
		for _, st := range all {
			s.known[strings.ToLower(st.Name)] = st
		}
	}
	var out []state
	for _, key := range sortedKeys(s.known) {
		out = append(out, s.latest(s.known[key]))
	}
	return out, nil
}

// latest fills in the checks that found nothing new; they are not in status.json. It needs s.mu.
func (s *settings) latest(st state) state {
	e, ok := s.seen[strings.ToLower(st.Name)]
	if ok && e.Full.Equal(st.LastCheck) && e.Check.After(st.LastCheck) {
		st.LastCheck = e.Check
		if st.Error == "" {
			st.LastSuccess = e.Check
		}
	}
	return st
}

// saveState writes status.json and keeps the copy in memory the same.
func (s *settings) saveState(dir string, st state) error {
	if err := writeJSON(filepath.Join(dir, "status.json"), st); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known != nil {
		s.known[strings.ToLower(st.Name)] = st
	}
	return nil
}
