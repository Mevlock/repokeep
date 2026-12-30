package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"sync"
)

// listMu guards the project list file against two web requests at once.
var listMu sync.Mutex

// readList returns the text of the project list. No file means no projects yet.
func (s *settings) readList() (string, error) {
	b, err := os.ReadFile(s.list)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}

func (s *settings) writeList(text string) error {
	if err := os.WriteFile(s.list+".part", []byte(text), 0o644); err != nil {
		return err
	}
	return os.Rename(s.list+".part", s.list)
}

// dropLines removes the lines for one project and keeps everything else, comments too.
func (s *settings) dropLines(text, key string, exclude bool) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		if ps, err := s.parseList(strings.NewReader(line)); err == nil && len(ps) == 1 && ps[0].key() == key && ps[0].exclude == exclude {
			continue
		}
		out.WriteString(line)
	}
	return out.String()
}

func appendLine(text, line string) string {
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + line + "\n"
}

// addProject puts one project, or owner/*, on the list.
func (s *settings) addProject(fields []string) (project, error) {
	if len(fields) == 0 || strings.HasPrefix(fields[0], "!") {
		return project{}, errors.New("enter the address of a project")
	}
	p, err := s.parseLine(fields)
	if err != nil {
		return p, err
	}
	listMu.Lock()
	defer listMu.Unlock()
	text, err := s.readList()
	if err != nil {
		return p, err
	}
	entries, _ := s.parseList(strings.NewReader(text)) // wrong lines stay as they are
	for _, e := range entries {
		if !e.exclude && e.key() == p.key() {
			return p, fmt.Errorf("%s is already on the list", p.name())
		}
	}
	line := p.host.web + "/" + p.path
	if len(fields) > 1 {
		line += " " + strings.Join(fields[1:], " ")
	}
	return p, s.writeList(appendLine(s.dropLines(text, p.key(), true), line))
}

// removeProject stops tracking a project. Its backup stays on disk.
func (s *settings) removeProject(name string) error {
	p, err := s.parseLine([]string{name})
	if err != nil {
		return err
	}
	listMu.Lock()
	defer listMu.Unlock()
	text, err := s.readList()
	if err != nil {
		return err
	}
	text = s.dropLines(text, p.key(), false)
	entries, _ := s.parseList(strings.NewReader(text))
	if tr := trackedBy(entries, p.key()); tr == byOwner {
		text = appendLine(text, "!"+p.host.web+"/"+p.path) // an owner/* line would bring it back
	}
	return s.writeList(text)
}

// line writes p the way it stands in the project list.
func (p project) line() string {
	l := p.host.web + "/" + p.path
	if p.title != "" {
		l += " name=" + url.QueryEscape(p.title)
	}
	if p.category != "" {
		l += " category=" + url.QueryEscape(p.category)
	}
	if p.ownCount && p.releases < 0 {
		l += " releases=all"
	} else if p.ownCount {
		l += fmt.Sprintf(" releases=%d", p.releases)
	}
	if p.every > 0 {
		l += " every=" + everyShort(p.every)
	}
	if p.ownSkip {
		l += " " + skipOption(p.skip)
	}
	if p.wiki {
		l += " wiki"
	}
	if p.noForks {
		l += " no-forks"
	}
	return l
}

// findSettings returns the line that decides how a project is saved: its own, or an owner/* one.
func findSettings(entries []project, key string) (project, bool) {
	var found project
	ok := false
	for _, e := range entries {
		if e.exclude {
			continue
		}
		if e.key() == key {
			return e, true
		}
		if owner, all := strings.CutSuffix(e.key(), "*"); all && !ok && strings.HasPrefix(key, owner) {
			found, ok = e, true
		}
	}
	return found, ok
}

// changeLine rewrites the line of one project and keeps the comment behind it.
func (s *settings) changeLine(text, key string, change func(project) project) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		ps, err := s.parseList(strings.NewReader(line))
		if err != nil || len(ps) != 1 || ps[0].exclude || ps[0].key() != key {
			out.WriteString(line)
			continue
		}
		out.WriteString(change(ps[0]).line())
		if _, note, ok := strings.Cut(strings.TrimRight(line, "\r\n"), "#"); ok {
			out.WriteString(" #" + note)
		}
		out.WriteString("\n")
	}
	return out.String()
}

// moveProjects puts projects under another category, "" for none.
func (s *settings) moveProjects(names []string, category string) error {
	if _, err := parseLabel(url.QueryEscape(category)); err != nil {
		return fmt.Errorf("the category %w", err)
	}
	listMu.Lock()
	defer listMu.Unlock()
	text, err := s.readList()
	if err != nil {
		return err
	}
	entries, _ := s.parseList(strings.NewReader(text))
	for _, name := range names {
		p, err := s.parseLine([]string{name})
		if err != nil {
			return err
		}
		if trackedBy(entries, p.key()) != byLine {
			return fmt.Errorf("%s has no line of its own on the list", name)
		}
		text = s.changeLine(text, p.key(), func(old project) project {
			old.category = category
			return old
		})
	}
	return s.writeList(text)
}

// editProject changes the options of a tracked project. One that is tracked through
// owner/* gets a line of its own. check tells whether something else must be saved now. With trim, saved releases outside the new number go.
func (s *settings) editProject(name string, options []string, trim bool) (p project, check bool, err error) {
	p, err = s.parseLine(append([]string{name}, options...))
	if err != nil {
		return p, false, err
	}
	listMu.Lock()
	defer listMu.Unlock()
	text, err := s.readList()
	if err != nil {
		return p, false, err
	}
	entries, _ := s.parseList(strings.NewReader(text))
	tr := trackedBy(entries, p.key())
	before, _ := findSettings(entries, p.key())
	check = before.releases != p.releases || before.wiki != p.wiki || skipText(before.skip) != skipText(p.skip)
	if tr == untracked {
		return p, false, fmt.Errorf("%s is not tracked", name)
	}
	if tr == byLine {
		text = s.changeLine(text, p.key(), func(old project) project {
			p.noForks = old.noForks // not on the form
			return p
		})
	} else {
		text = appendLine(text, p.line())
	}
	if err := s.writeList(text); err != nil {
		return p, false, err
	}
	s.mu.Lock()
	delete(s.trim, p.key())
	if trim && !strings.HasSuffix(p.path, "/*") {
		s.trim[p.key()] = p.releases
	}
	s.mu.Unlock()
	return p, check || trim, nil
}

type tracking int

const (
	untracked tracking = iota
	byOwner            // through an owner/* line
	byLine             // by a line of its own
)

func trackedBy(entries []project, key string) tracking {
	result := untracked
	for _, e := range entries {
		owner, all := strings.CutSuffix(e.key(), "*")
		switch {
		case e.key() == key && e.exclude:
			return untracked
		case e.key() == key:
			result = byLine
		case all && !e.exclude && strings.HasPrefix(key, owner) && result == untracked:
			result = byOwner
		}
	}
	return result
}
