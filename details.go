package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// details is everything the page of one project shows.
type details struct {
	state
	Web, Folder    string
	Tracked        bool
	Keeps, Check   string
	Category       string
	Skip           string // words that keep release files away
	Code, Files    string // sizes on disk
	HasCode        bool
	Default        string // branch
	Commits        []commitInfo
	CommitCount    string
	Branches, Tags []refInfo
	Old            []refInfo // kept after a delete or rewrite on the other side
	Wiki           bool
	Releases       []savedRelease
	Deleted        []refInfo // releases that must not come back
	Problem        string    // while reading the backup
}

type commitInfo struct {
	ID, Author, Text string
	Date             time.Time
}

type refInfo struct {
	Name, ID string
	Date     time.Time
}

type savedRelease struct {
	Dir, Tag, Title, Notes string
	Date                   time.Time
	Size                   string
	Missing, Skipped       int
	Files                  []savedFile
	Old                    []oldNotes // from before they were edited
}

type savedFile struct{ Dir, Name, Label, Size string }

// findBackup returns the folder of a saved project. The name is checked, so it cannot lead elsewhere.
func (s *settings) findBackup(name string) (project, string, error) {
	p, err := s.parseLine([]string{name})
	if err != nil || strings.HasSuffix(p.path, "/*") {
		return p, "", errors.New("not a project")
	}
	dir := p.dir(s.dataDir())
	if _, err := os.Stat(filepath.Join(dir, "status.json")); err != nil {
		return p, "", errors.New("nothing is saved of this project yet")
	}
	return p, dir, nil
}

func (s *settings) serveDetails(w http.ResponseWriter, r *http.Request) {
	p, dir, err := s.findBackup(r.FormValue("name"))
	if err != nil {
		s.show(w, http.StatusNotFound, "Cannot show that project: "+err.Error(), "")
		return
	}
	d := details{Web: p.host.web + "/" + p.path, Folder: dir}
	var problems []string
	note := func(err error) {
		if err != nil {
			problems = append(problems, err.Error())
		}
	}
	note(readJSON(filepath.Join(dir, "status.json"), &d.state))
	s.mu.Lock()
	d.state = s.latest(d.state)
	s.mu.Unlock()
	d.Title = ""
	if text, err := s.readList(); err == nil {
		entries, _ := s.parseList(strings.NewReader(text))
		if d.Tracked = trackedBy(entries, p.key()) != untracked; d.Tracked {
			now, _ := findSettings(entries, p.key())
			d.Keeps, d.Check = keeps(now.releases), s.checkText(now)
			d.Category = now.category
			p.skip = now.skip
			if now.releases != 0 {
				d.Skip = skipText(now.skip)
			}
			if now.key() == p.key() {
				d.Title = now.title
			}
		}
	}
	repo := filepath.Join(dir, "repo.git")
	d.Code = size(folderSize(repo))
	note(readCode(r, repo, &d))
	if _, err := os.Stat(filepath.Join(dir, "wiki.git", "HEAD")); err == nil {
		d.Wiki = true
	}
	d.Releases, err = readReleases(p, filepath.Join(dir, "releases"))
	note(err)
	gone, err := readUnwanted(dir)
	note(err)
	for _, folder := range sortedKeys(gone) {
		label := realName(folder) + " (whole release)"
		if release, file, ok := strings.Cut(folder, "/"); ok {
			label = realName(release) + ": " + realName(file)
		}
		d.Deleted = append(d.Deleted, refInfo{Name: label, ID: folder})
	}
	d.Files = size(folderSize(filepath.Join(dir, "releases")))
	d.Problem = strings.Join(problems, "\n")

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pages.ExecuteTemplate(w, "project.html", d); err != nil {
		log.Printf("web page: %v", err)
	}
}

func readCode(r *http.Request, repo string, d *details) error {
	if _, err := os.Stat(filepath.Join(repo, "HEAD")); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	ctx := r.Context()
	list := func(limit int, prefix string) ([]refInfo, error) {
		out, err := git(ctx, nil, repo, "", "for-each-ref", "--sort=-creatordate", fmt.Sprintf("--count=%d", limit),
			"--format=%(refname)%00%(objectname:short)%00%(creatordate:iso-strict)", prefix)
		var refs []refInfo
		for _, f := range records(out, 3) {
			refs = append(refs, refInfo{strings.TrimPrefix(f[0], prefix), f[1], gitTime(f[2])})
		}
		return refs, err
	}
	const most = 500
	var err error
	if d.Branches, err = list(most, "refs/heads/"); err != nil {
		return err
	}
	if d.Tags, err = list(most, "refs/tags/"); err != nil {
		return err
	}
	if d.Old, err = list(most, "refs/kept/"); err != nil {
		return err
	}
	if _, err := git(ctx, nil, repo, "", "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		return nil // an empty project
	}
	d.HasCode = true
	head, err := git(ctx, nil, repo, "", "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return err
	}
	d.Default = strings.TrimSpace(head)
	n, err := git(ctx, nil, repo, "", "rev-list", "--count", "HEAD")
	if err != nil {
		return err
	}
	d.CommitCount = strings.TrimSpace(n)
	out, err := git(ctx, nil, repo, "", "log", "-20", "--format=%h%x00%an%x00%cI%x00%s", "HEAD")
	for _, f := range records(out, 4) {
		d.Commits = append(d.Commits, commitInfo{ID: f[0], Author: f[1], Date: gitTime(f[2]), Text: f[3]})
	}
	return err
}

// records splits git output into lines of n fields.
func records(out string, n int) [][]string {
	var all [][]string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.SplitN(line, "\x00", n); len(f) == n {
			all = append(all, f)
		}
	}
	return all
}

func gitTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func readReleases(p project, dir string) ([]savedRelease, error) {
	items, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var all []savedRelease
	var errs []error
	for _, it := range items {
		if !it.IsDir() {
			continue
		}
		rel := savedRelease{Dir: it.Name(), Tag: realName(it.Name()), Old: readNotes(filepath.Join(dir, it.Name()))}
		var raw json.RawMessage
		var info struct {
			Name        string    `json:"name"`
			Body        string    `json:"body"`        // GitHub
			Description string    `json:"description"` // GitLab
			Published   time.Time `json:"published_at"`
			Released    time.Time `json:"released_at"`
		}
		err := readJSON(filepath.Join(dir, it.Name(), "release.json"), &raw)
		if err == nil {
			err = json.Unmarshal(raw, &info)
		}
		if err == nil {
			rel.Notes, rel.Date = info.Body+info.Description, info.Published
			if rel.Date.IsZero() {
				rel.Date = info.Released
			}
			if info.Name != rel.Tag {
				rel.Title = info.Name
			}
			if want, _, err := p.host.parseRelease(raw); err == nil {
				done := map[string]string{}
				readJSON(filepath.Join(dir, it.Name(), "downloaded.json"), &done)
				for _, a := range want.assets {
					if done[fileName(a.name)] == a.id {
						continue
					}
					if p.skips(a.name) {
						rel.Skipped++
					} else {
						rel.Missing++
					}
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) { // not there while the first download runs
			errs = append(errs, fmt.Errorf("release %s: %w", rel.Tag, err))
		}
		files, _ := os.ReadDir(filepath.Join(dir, it.Name(), "files"))
		var total int64
		for _, f := range files {
			fi, err := f.Info()
			if err != nil || !fi.Mode().IsRegular() || strings.HasSuffix(f.Name(), ".part") {
				continue
			}
			total += fi.Size()
			rel.Files = append(rel.Files, savedFile{it.Name(), f.Name(), realName(f.Name()), size(fi.Size())})
		}
		rel.Size = size(total)
		all = append(all, rel)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Date.After(all[j].Date) })
	return all, errors.Join(errs...)
}

// realName turns the work of fileName back, for showing.
func realName(s string) string {
	if t, err := url.PathUnescape(s); err == nil {
		return t
	}
	return s
}

func folderSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil // a file may vanish while a backup runs
	})
	return n
}

func attach(w http.ResponseWriter, name string) {
	http.NewResponseController(w).SetWriteDeadline(time.Time{}) // large files take their time
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
}

// serveFile sends one saved release file.
func (s *settings) serveFile(w http.ResponseWriter, r *http.Request) {
	_, dir, err := s.findBackup(r.FormValue("name"))
	release, file := r.FormValue("release"), r.FormValue("file")
	if err != nil || !plainName(release) || !plainName(file) || strings.HasSuffix(file, ".part") {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(dir, "releases", release, "files", file))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	attach(w, filepath.Base(strings.ReplaceAll(realName(file), `\`, "/")))
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// plainName is true for a name that stays inside its folder on every system.
func plainName(n string) bool {
	return n != "" && strings.Trim(n, ".") != "" && !strings.ContainsAny(n, "/\\:\x00")
}

// serveSource sends the newest saved code of the default branch as a zip.
func (s *settings) serveSource(w http.ResponseWriter, r *http.Request) {
	p, dir, err := s.findBackup(r.FormValue("name"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	repo := filepath.Join(dir, "repo.git")
	id, err := git(r.Context(), nil, repo, "", "rev-parse", "--short", "--verify", "HEAD")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	name := filepath.Base(p.path) + "-" + strings.TrimSpace(id)
	attach(w, name+".zip")
	cmd := gitCommand(r.Context(), nil, repo, "archive", "--format=zip", "--prefix="+name+"/", strings.TrimSpace(id))
	cmd.Stdout = w
	if err := cmd.Run(); err != nil && r.Context().Err() == nil {
		log.Printf("ERROR %s: source zip: %v", p.name(), err)
		panic(http.ErrAbortHandler) // so the browser does not take half a file for a whole one
	}
}
