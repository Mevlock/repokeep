package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"
)

// project is one repository to back up.
type project struct {
	host     *host
	hostName string
	path     string        // owner/name; GitLab may have more levels
	title    string        // the user's own name for it, only for showing
	category string        // heading it stands under on the web page
	every    time.Duration // between checks, 0 = the default
	releases int
	ownCount bool     // the line has its own releases= option
	skip     []string // release files with one of these in the name are not fetched
	ownSkip  bool     // the line has its own skip= option, which may be empty
	wiki     bool
	noForks  bool
	listed   *[]release // what the check just found, nil = ask
	exclude  bool       // a "!" line: skip this project of an owner/* line
}

func (p project) name() string { return p.hostName + "/" + p.path }

// key is the name for comparing: both hosts ignore upper and lower case.
func (p project) key() string { return strings.ToLower(p.name()) }

// dir is the folder of this project's backup.
func (p project) dir(data string) string {
	// Windows allows no colon in a folder name, so a port follows an underscore.
	return filepath.Join(data, strings.ReplaceAll(p.hostName, ":", "_"), filepath.FromSlash(p.path))
}

// namePart is what GitHub and GitLab allow between two slashes.
var namePart = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func safePath(path string) bool {
	for _, part := range strings.Split(path, "/") {
		if !namePart.MatchString(part) || part == "." || part == ".." || part == "-" {
			return false
		}
	}
	return true
}

// state is saved as status.json beside each backup.
type state struct {
	Name        string    `json:"name"`
	Title       string    `json:"title,omitempty"`
	LastCheck   time.Time `json:"last_check"`
	LastSuccess time.Time `json:"last_success"`
	LastChange  time.Time `json:"last_change"`
	Release     string    `json:"latest_release,omitempty"`
	NoReleases  bool      `json:"no_releases,omitempty"` // the project has none there
	Error       string    `json:"error,omitempty"`

	HealthCheck   time.Time `json:"health_check"`
	HealthProblem string    `json:"health_problem,omitempty"`
}

// Trouble is everything that is wrong with a backup.
func (st state) Trouble() string {
	if st.HealthProblem == "" {
		return st.Error
	}
	return strings.TrimPrefix(st.Error+"\nHealth check: "+st.HealthProblem, "\n")
}

// parseList reads the project list. Good lines are returned even when others are wrong.
func (s *settings) parseList(r io.Reader) ([]project, error) {
	var out []project
	var errs []error
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(strings.TrimPrefix(sc.Text(), "\ufeff"), "#")
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		p, err := s.parseLine(f)
		if err != nil {
			errs = append(errs, fmt.Errorf("line %d: %w", n, err))
			continue
		}
		out = append(out, p)
	}
	return out, errors.Join(append(errs, sc.Err())...)
}

// unknownSite is the error for a project on a server that repokeep does not know yet.
type unknownSite struct{ web string }

func (e unknownSite) Error() string {
	return "unknown site " + e.web + ", add it under Sites on the web page"
}

// parseLabel reads a text of the user, written like in a web address: + for a space, %23 for #.
func parseLabel(v string) (string, error) {
	t, err := url.QueryUnescape(v)
	if err != nil || !utf8.ValidString(t) || utf8.RuneCountInString(t) > 80 || strings.ContainsFunc(t, unicode.IsControl) {
		return "", errors.New("must be one line of at most 80 characters")
	}
	return t, nil
}

func (s *settings) parseLine(f []string) (project, error) {
	raw, exclude := strings.CutPrefix(f[0], "!")
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return project{}, errors.New("not a valid address")
	}
	if u.User != nil {
		return project{}, errors.New("do not put a password or token in the address, use the token settings")
	}
	p := project{hostName: strings.ToLower(u.Host), releases: s.releases, skip: s.defaultSkip(), exclude: exclude}
	if p.host = s.allHosts()[p.hostName]; p.host == nil {
		return p, unknownSite{u.Scheme + "://" + u.Host}
	}
	// Accept addresses of pages inside a project too, such as .../releases.
	path, _, _ := strings.Cut(strings.Trim(u.Path, "/"), "/-/")
	parts := strings.Split(path, "/")
	if p.host.kind != gitlab && len(parts) > 2 {
		parts = parts[:2]
	}
	p.path = strings.TrimSuffix(strings.Join(parts, "/"), ".git")
	if len(parts) < 2 || !safePath(strings.TrimSuffix(p.path, "/*")) {
		return p, fmt.Errorf("%q is not a project address", f[0])
	}
	for _, opt := range f[1:] {
		switch {
		case opt == "wiki":
			p.wiki = true
		case opt == "no-forks":
			p.noForks = true
		case strings.HasPrefix(opt, "name="):
			if p.title, err = parseLabel(strings.TrimPrefix(opt, "name=")); err != nil {
				return p, fmt.Errorf("the name %w", err)
			}
		case strings.HasPrefix(opt, "category="):
			if p.category, err = parseLabel(strings.TrimPrefix(opt, "category=")); err != nil {
				return p, fmt.Errorf("the category %w", err)
			}
		case strings.HasPrefix(opt, "every="):
			if p.every, err = parseEvery(strings.TrimPrefix(opt, "every=")); err != nil {
				return p, err
			}
		case strings.HasPrefix(opt, "releases="):
			if p.releases, err = parseReleases(strings.TrimPrefix(opt, "releases=")); err != nil {
				return p, err
			}
			p.ownCount = true
		case strings.HasPrefix(opt, "skip="):
			text, err := url.QueryUnescape(strings.TrimPrefix(opt, "skip="))
			if err != nil {
				return p, errors.New("the words after skip= cannot be read")
			}
			if p.skip, err = parseSkip(text); err != nil {
				return p, err
			}
			p.ownSkip = true
		default:
			return p, fmt.Errorf("unknown option %q", opt)
		}
	}
	return p, nil
}

// round checks every project once, or only the lines with the given keys.
// It reports whether everything worked.
func (s *settings) round(ctx context.Context, only map[string]bool) bool {
	start := time.Now()
	var news []string
	ok := true
	fail := func(format string, a ...any) {
		ok = false
		log.Printf("ERROR "+format, a...)
	}

	text, err := s.readList()
	if err != nil {
		fail("cannot read the project list: %v", err)
		return false
	}
	entries, err := s.parseList(strings.NewReader(text))
	if err != nil {
		fail("project list: %v", err)
	}

	// Single projects come first, so that their own options win over an owner/* line.
	sort.SliceStable(entries, func(i, j int) bool {
		return !strings.HasSuffix(entries[i].path, "/*") && strings.HasSuffix(entries[j].path, "/*")
	})
	seen := map[string]bool{}
	var todo []project
	add := func(p project) {
		if !seen[p.key()] {
			seen[p.key()] = true
			todo = append(todo, p)
		}
	}
	for _, p := range entries {
		if p.exclude {
			seen[p.key()] = true
		}
	}
	for _, p := range entries {
		owner, all := strings.CutSuffix(p.path, "/*")
		if p.exclude {
			continue
		}
		if only != nil && !only[p.key()] {
			if !all {
				seen[p.key()] = true // it has a schedule of its own, so not through owner/* either
			}
			continue
		}
		s.markRun(p.key(), start)
		if !all {
			add(p)
			continue
		}
		paths, err := p.host.listProjects(ctx, owner, p.noForks)
		if err != nil {
			fail("%s: cannot list projects: %v", p.name(), err)
			continue
		}
		for _, path := range paths {
			q := p
			q.path, q.title = path, ""
			add(q)
		}
	}

	log.Printf("checking %d projects", len(todo))
	defer s.setWorking("")
	for _, p := range todo {
		if ctx.Err() != nil {
			return false
		}
		s.setWorking(p.name())
		// It may have been removed since the round began, which can be long ago.
		if on, err := s.isTracked(p); err == nil && !on {
			continue
		}
		what := keeps(p.releases)
		if p.releases != 0 {
			what = "code + " + what
		}
		log.Printf("%s: checking (%s)", p.name(), what)
		changes, err := s.check(ctx, p)
		s.setProgress(nil)
		if ctx.Err() != nil {
			return false
		}
		if len(changes) > 0 {
			line := p.name() + ": " + strings.Join(changes, ", ")
			log.Print(line)
			if p.title != "" {
				line = p.title + ", " + line
			}
			news = append(news, line)
		}
		if err != nil {
			fail("%s: %v", p.name(), err)
			// Projects of an owner/* line wait for the next full round.
			var limit limitError
			if errors.As(err, &limit) {
				time.AfterFunc(time.Until(limit.until), func() { s.request(p.key()) })
			}
		}
	}
	log.Printf("round done in %s", time.Since(start).Round(time.Second))
	if err := s.sendNews(ctx, news); err != nil {
		fail("notification: %v", err)
	}
	return ok
}

// check backs up one project and returns what is worth telling the user.
func (s *settings) check(ctx context.Context, p project) ([]string, error) {
	l := s.lookAt(ctx, p)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if st, ok := s.unchanged(p, l); ok {
		if st.Error != "" {
			return nil, fmt.Errorf("still the same: %s", st.Error)
		}
		log.Printf("%s: nothing new", p.name())
		return nil, nil
	}
	s.remember(p.key(), "", time.Time{}) // until this check is done
	if l.listed {
		p.listed = &l.releases
	}
	s.used.old.Store(true)
	defer s.used.old.Store(true)
	dir := p.dir(s.dataDir())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	statusFile := filepath.Join(dir, "status.json")
	var st state
	if err := readJSON(statusFile, &st); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("%s: starting a new status file: %v", p.name(), err)
	}
	before := st
	st.Name, st.Title = p.name(), p.title

	// Each part runs even when another fails: a broken download must not stop the code backup.
	var changes []string
	var errs []error
	part := func(what string, c []string, err error) {
		changes = append(changes, c...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	web := p.host.web + "/" + p.path
	gctx := withGitProgress(ctx, func(text string, percent int) {
		s.setProgress(&progress{What: p.name() + ": code", Detail: text, Percent: percent})
	})
	begin := time.Now()
	c, err := syncGit(gctx, p.host, web+".git", filepath.Join(dir, "repo.git"))
	part("code", c, err)
	s.setProgress(nil)
	if err == nil {
		what := "nothing new"
		if len(c) > 0 {
			what = strings.Join(c, ", ")
		}
		log.Printf("%s: code done in %s: %s", p.name(), time.Since(begin).Round(100*time.Millisecond), what)
	}
	if p.wiki {
		c, err := syncGit(gctx, p.host, web+".wiki.git", filepath.Join(dir, "wiki.git"))
		for i := range c {
			c[i] = "wiki " + c[i]
		}
		part("wiki", c, err)
	}
	if p.releases != 0 {
		c, latest, err := s.syncReleases(ctx, p, filepath.Join(dir, "releases"))
		if latest != "" {
			st.Release = latest
		}
		if err == nil {
			st.NoReleases = latest == ""
			if st.NoReleases {
				log.Printf("%s: this project has no releases; some publish them in another project of the same owner", p.name())
			}
		}
		part("releases", c, err)
	} else {
		st.Release, st.NoReleases = "", false
		if s.mustTrim(p) {
			c, err := s.trimReleases(p, filepath.Join(dir, "releases"), nil)
			part("releases", c, err)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	now := time.Now().UTC().Truncate(time.Second)
	st.LastCheck = now
	if len(changes) > 0 {
		st.LastChange = now
	}
	err = errors.Join(errs...)
	st.Error = ""
	if err != nil {
		st.Error = err.Error()
	} else {
		st.LastSuccess = now
	}
	if before.LastSuccess.IsZero() && err == nil {
		changes = []string{"first backup done"}
	}
	// Tell about a problem when it starts and when it ends, not every round.
	if err != nil && before.Error == "" {
		changes = append(changes, "BACKUP PROBLEM, see the log")
	} else if err == nil && before.Error != "" {
		changes = append(changes, "backup works again")
	}
	if saveErr := s.saveState(dir, st); saveErr != nil {
		return changes, errors.Join(err, saveErr)
	}
	if (err == nil) == (l.err == nil) {
		s.remember(p.key(), l.print, now)
	}
	return changes, err
}

func (s *settings) sendNews(ctx context.Context, news []string) error {
	if s.notify == "" || len(news) == 0 {
		return nil
	}
	const most = 20
	if len(news) > most {
		news = append(news[:most:most], fmt.Sprintf("and %d more", len(news)-most))
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", s.notify, strings.NewReader(strings.Join(news, "\n")))
	if err != nil {
		return errors.New("NOTIFY_URL is not a valid address")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// The address can hold a secret, so keep it out of the log.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return errors.New(resp.Status)
	}
	return nil
}

// readStates collects the state of every backup on disk.
func readStates(data string) ([]state, error) {
	var all []state
	err := filepath.WalkDir(data, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path != data {
			return nil // deleted this very moment
		}
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() == trash {
			return fs.SkipDir
		}
		var st state
		if err := readJSON(filepath.Join(path, "status.json"), &st); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		all = append(all, st)
		return fs.SkipDir // a project folder holds no other projects
	})
	return all, err
}

func when(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func (s *settings) printStatus(w io.Writer) error {
	all, err := s.states()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROJECT\tLAST GOOD BACKUP\tLAST CHANGE\tRELEASE\tSTATE")
	for _, st := range all {
		result := "ok"
		if st.Trouble() != "" {
			result = strings.ReplaceAll(st.Trouble(), "\n", "; ")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", st.Name, when(st.LastSuccess), when(st.LastChange), st.Release, result)
	}
	return tw.Flush()
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writeJSON replaces the file in one step, so a crash never leaves half a file.
func writeJSON(path string, v any) error { return writeJSONMode(path, v, 0o644) }

func writeJSONMode(path string, v any, mode fs.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".part", append(b, '\n'), mode); err != nil {
		return err
	}
	return os.Rename(path+".part", path)
}
