package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

var bg = context.Background()

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commit(t *testing.T, dir, text string) string {
	t.Helper()
	run(t, dir, "commit", "--quiet", "--allow-empty", "-m", text)
	return run(t, dir, "rev-parse", "HEAD")
}

func TestSyncGitKeepsOldWork(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "repo.git")
	sync := func() string {
		t.Helper()
		c, err := syncGit(bg, nil, filepath.ToSlash(src), dst)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(c, ", ")
	}
	run(t, src, "init", "--quiet", "-b", "trunk")
	if got := sync(); got != "" {
		t.Errorf("empty project: %q", got)
	}
	first := commit(t, src, "one")
	run(t, src, "branch", "a")
	run(t, src, "tag", "v1")
	sync()
	if got := run(t, dst, "symbolic-ref", "HEAD"); got != "refs/heads/trunk" {
		t.Errorf("HEAD = %s", got)
	}
	if got := sync(); got != "" {
		t.Errorf("no change, but got %q", got)
	}
	second := commit(t, src, "two")
	if got := sync(); got != "branch trunk +1 commits" {
		t.Errorf("got %q", got)
	}

	// Rewrite trunk, move the tag, and put a/b in the place of a. Leave stale locks too.
	run(t, src, "reset", "--quiet", "--hard", first)
	third := commit(t, src, "other two")
	run(t, src, "tag", "-f", "v1")
	run(t, src, "branch", "-D", "a")
	run(t, src, "branch", "a/b")
	for _, f := range []string{"packed-refs.lock", "refs/heads/trunk.lock"} {
		if err := os.WriteFile(filepath.Join(dst, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	for ref, want := range map[string]string{"refs/heads/trunk": third, "refs/heads/a/b": third, "refs/tags/v1": third} {
		if got := run(t, dst, "rev-parse", ref); got != want {
			t.Errorf("%s = %s, want %s", ref, got, want)
		}
	}
	run(t, dst, "gc", "--quiet", "--prune=now")
	kept := run(t, dst, "for-each-ref", "--format=%(refname:lstrip=3) %(objectname)", "refs/kept")
	if want := "heads/a " + first + "\nheads/trunk " + second + "\ntags/v1 " + first; kept != want {
		t.Errorf("kept:\n%s\nwant:\n%s", kept, want)
	}

	// A failing fetch must leave the backup alone.
	if err := os.Rename(filepath.Join(src, ".git"), filepath.Join(src, "gone")); err != nil {
		t.Fatal(err)
	}
	if _, err := syncGit(bg, nil, filepath.ToSlash(src), dst); err == nil {
		t.Error("no error for a missing source")
	}
	if got := run(t, dst, "rev-parse", "refs/heads/trunk"); got != third {
		t.Error("backup changed after a failed fetch")
	}
}

func TestReleases(t *testing.T) {
	for _, k := range []kind{github, gitlab} {
		t.Run([]string{"github", "gitlab"}[k], func(t *testing.T) {
			body, id, sum := "hello", 1, ""
			hits := 0
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("token sent to another server")
				}
				hits++
				fmt.Fprint(w, body)
			}))
			defer other.Close()
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer secret" {
					t.Error("no token sent")
				}
				switch r.URL.EscapedPath() {
				case "/repos/o/p/releases":
					fmt.Fprintf(w, `[{"tag_name":"draft","draft":true},{"tag_name":"rel/1","assets":[{"id":%d,"name":"../x.zip","url":"%s/file","size":%d,"state":"uploaded","digest":"sha256:%s"}]},{"tag_name":"old"}]`, id, srv.URL, len(body), sum)
				case "/projects/o%2Fp/releases":
					fmt.Fprintf(w, `[{"tag_name":"rel/1","assets":{"links":[{"id":%d,"name":"../x.zip","url":"%s/x"}]}},{"tag_name":"old"}]`, id, other.URL)
				case "/file":
					http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1), http.StatusFound)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			p := project{host: &host{kind: k, api: srv.URL, web: srv.URL, token: "secret"}, path: "o/p", releases: 1}
			dir := t.TempDir()
			file := filepath.Join(dir, "rel%2F1", "files", "..%2Fx.zip")
			set := func(b string) { body, sum = b, fmt.Sprintf("%x", sha256.Sum256([]byte(b))) }
			sync := func(s *settings) (string, error) {
				c, latest, err := s.syncReleases(bg, p, dir)
				if latest != "rel/1" {
					t.Errorf("latest = %q", latest)
				}
				return strings.Join(c, ", "), err
			}
			check := func(path, want string) {
				t.Helper()
				if b, _ := os.ReadFile(path); string(b) != want {
					t.Errorf("%s = %q, want %q", path, b, want)
				}
			}
			s := &settings{}
			set("hello")
			if got, err := sync(s); err != nil || got != "new release rel/1" {
				t.Fatal(got, err)
			}
			check(file, "hello")
			if got, err := sync(s); err != nil || got != "" || hits != 1 {
				t.Errorf("second time: %q %v, %d downloads", got, err, hits)
			}
			if _, err := os.Stat(filepath.Join(dir, "old")); err == nil {
				t.Error("more releases than asked for")
			}
			// The same name with new content.
			id = 2
			set("changed")
			if got, err := sync(s); err != nil || got != "release rel/1: 1 new files" {
				t.Error(got, err)
			}
			check(file, "changed")
			check(file+".previous", "hello")
			// Too big: skipped without an error, and not fetched again and again.
			id, hits = 3, 0
			set("much too long")
			for i := 0; i < 2; i++ {
				if _, err := sync(&settings{maxAsset: 8}); err != nil {
					t.Error(err)
				}
			}
			if hits > 1 {
				t.Errorf("%d downloads of a file that is too big", hits)
			}
			check(file, "changed")
			if k == github {
				id, sum = 4, strings.Repeat("0", 64)
				if _, err := sync(s); err == nil || !strings.Contains(err.Error(), "checksum") {
					t.Errorf("bad checksum: %v", err)
				}
				check(file, "changed")
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "*", "files", "*.part")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

func TestParseList(t *testing.T) {
	t.Setenv("GITLAB_HOST", "git.example.com")
	t.Setenv("GITLAB_TOKEN", "one")
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	good := "\ufeff# comment\r\nhttps://github.com/a/b.git releases=all wiki # why\r\n\r\ngitlab.com/g/sub/p\ngithub.com/me/* no-forks\nhttps://git.example.com/x/y/\n"
	ps, err := s.parseList(strings.NewReader(good))
	if err != nil || len(ps) != 4 {
		t.Fatal(ps, err)
	}
	if p := ps[0]; p.name() != "github.com/a/b" || p.releases != -1 || !p.wiki {
		t.Errorf("%+v", p)
	}
	if ps[1].path != "g/sub/p" || !ps[2].noForks || ps[3].path != "x/y" || ps[3].host.token != "" {
		t.Errorf("%+v", ps)
	}
	for _, bad := range []string{"github.com/a", "github.com/a%23/b", "github.com/a%0Ab/c", "github.com/../b", "gitlab.com/a/../../b", "evil.com/a/b", "https://u:p@github.com/a/b", "github.com/a/b nope", "github.com/*/b", "github.com/a/b releases=-1"} {
		if _, err := s.parseList(strings.NewReader(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestStatusAndNews(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := new(bytes.Buffer)
		b.ReadFrom(r.Body)
		got = b.String()
	}))
	defer srv.Close()
	// A project may itself be called "releases".
	s := &settings{data: t.TempDir(), notify: srv.URL}
	p := project{host: &host{web: "http://127.0.0.1:1", api: "http://127.0.0.1:1"}, hostName: "h", path: "o/releases"}
	c, err := s.check(bg, p)
	if err == nil || len(c) != 1 || !strings.Contains(c[0], "PROBLEM") {
		t.Errorf("first failure: %v %v", c, err)
	}
	if c, _ = s.check(bg, p); len(c) != 0 {
		t.Errorf("same failure told twice: %v", c)
	}
	var out bytes.Buffer
	if err := s.printStatus(&out); err != nil || !strings.Contains(out.String(), "h/o/releases") || !strings.Contains(out.String(), "never") {
		t.Error(out.String(), err)
	}
	if err := s.sendNews(bg, []string{"a", "b"}); err != nil || got != "a\nb" {
		t.Error(got, err)
	}
}

func TestWeb(t *testing.T) {
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	s.data, s.password = t.TempDir(), "pw"
	s.list = filepath.Join(t.TempDir(), "repos.txt")
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path, form, origin, pass string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		req.SetBasicAuth("x", pass)
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(bytes.Buffer)
		b.ReadFrom(resp.Body)
		return resp.StatusCode, b.String()
	}
	expect := func(method, path, form string, want int) string {
		t.Helper()
		code, body := do(method, path, form, srv.URL, "pw")
		if code != want {
			t.Errorf("%s %s %s: %d, want %d\n%s", method, path, form, code, want, body)
		}
		return body
	}
	list := func(want string) {
		t.Helper()
		if got, _ := s.readList(); got != want {
			t.Errorf("list:\n%s\nwant:\n%s", got, want)
		}
	}
	if code, _ := do("GET", "/", "", "", "wrong"); code != 401 {
		t.Errorf("wrong password: %d", code)
	}
	if code, _ := do("POST", "/check", "", "https://evil.example", "pw"); code != 403 {
		t.Errorf("other site: %d", code)
	}
	if body := expect("GET", "/", "", 200); !strings.Contains(body, "Nothing saved yet") {
		t.Error("no hint on an empty page")
	}
	os.WriteFile(s.list, []byte("# mine\ngithub.com/o/*"), 0o644)
	expect("POST", "/add", "address=https://github.com/A/B/releases&releases=all&wiki=on", 303)
	list("# mine\ngithub.com/o/*\nhttps://github.com/A/B releases=all wiki\n")
	if w := s.takeWanted(); !w["github.com/a/b"] || len(w) != 1 {
		t.Errorf("wanted: %v", w)
	}
	expect("POST", "/add", "address=github.com/a/b", 400)
	if body := expect("POST", "/add", "address=<script>", 400); strings.Contains(body, `"<script>`) || strings.Contains(body, "Not added: <script>") {
		t.Error("typed text is not escaped")
	}
	expect("POST", "/add", "address=github.com/x/y&releases=1%0Agithub.com/p/q", 400)
	// Taking one project out of owner/*, and putting it back.
	expect("POST", "/remove", "name=github.com/a/b", 303)
	expect("POST", "/remove", "name=github.com/o/one", 303)
	list("# mine\ngithub.com/o/*\n!https://github.com/o/one\n")
	s.saveState(s.data, state{Name: "github.com/o/one"})
	if body := expect("GET", "/", "", 200); !strings.Contains(body, "Not tracked, backup kept") {
		t.Error("a removed project with a backup is not shown")
	}
	expect("POST", "/add", "address=github.com/o/one", 303)
	list("# mine\ngithub.com/o/*\nhttps://github.com/o/one\n")
	expect("POST", "/remove", "name=github.com/o/*", 303)
	list("# mine\nhttps://github.com/o/one\n")
}

func TestStorage(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.openData(s.data); err != nil {
		t.Fatal(err)
	}
	one, two := project{hostName: "github.com", path: "o/one"}, project{hostName: "github.com", path: "o/two"}
	for _, p := range []project{one, two} {
		os.MkdirAll(p.dir(s.data), 0o755)
		writeJSON(filepath.Join(p.dir(s.data), "status.json"), state{Name: p.name()})
	}
	count := func(want int) {
		t.Helper()
		if st, err := readStates(s.dataDir()); err != nil || len(st) != want {
			t.Errorf("%d backups, want %d (%v)", len(st), want, err)
		}
	}
	s.addProject([]string{"github.com/o/one"})
	if err := s.deleteBackup("github.com/o/one"); err == nil {
		t.Error("deleted a tracked project")
	}
	s.removeProject("github.com/o/one")
	s.setWorking("github.com/o/one")
	if err := s.deleteBackup("github.com/o/one"); err == nil {
		t.Error("deleted a project while it is saved")
	}
	s.setWorking("")
	for _, bad := range []string{"github.com/o/*", "github.com/o/..", "github.com/o/none", "github.com/o", ""} {
		if err := s.deleteBackup(bad); err == nil {
			t.Errorf("deleted %q", bad)
		}
	}
	count(2)
	if err := s.deleteBackup("github.com/o/one"); err != nil {
		t.Error(err)
	}
	count(1)
	if _, err := os.Stat(one.dir(s.data)); err == nil {
		t.Error("files are still there")
	}

	os.WriteFile(filepath.Join(two.dir(s.data), "big"), make([]byte, 3<<20), 0o644)
	rec := httptest.NewRecorder()
	s.show(rec, 200, "", "")
	if !strings.Contains(rec.Body.String(), "3.0 MB on disk") {
		t.Error("used space is not shown")
	}

	old, dir := s.data, filepath.Join(t.TempDir(), "new")
	if err := s.setData("relative"); err == nil {
		t.Error("relative folder accepted")
	}
	if err := s.setData(dir); err != nil {
		t.Fatal(err)
	}
	count(0)
	if again, err := loadSettings(); err != nil || again.data != dir {
		t.Errorf("after a restart: %v %v", again.data, err)
	}
	if err := s.setData(old); err != nil {
		t.Errorf("going back: %v", err)
	}
	count(1)
}

func TestLimitAndPublicDownloads(t *testing.T) {
	limited := false
	reset := time.Now().Add(10 * time.Minute).Unix()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case limited:
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset))
			w.WriteHeader(http.StatusForbidden)
		case r.URL.Path == "/public":
			fmt.Fprint(w, "hi")
		case r.URL.Path == "/repos/o/p/releases":
			fmt.Fprintf(w, `[{"tag_name":"v1","assets":[{"id":1,"name":"f","url":"%s/api","browser_download_url":"%s/public","size":2,"state":"uploaded"}]}]`, srv.URL, srv.URL)
		default:
			t.Errorf("%s was asked for without a token", r.URL.Path)
		}
	}))
	defer srv.Close()
	p := project{host: &host{kind: github, api: srv.URL}, path: "o/p", releases: 1}
	if _, _, err := (&settings{}).syncReleases(bg, p, t.TempDir()); err != nil {
		t.Error(err)
	}
	limited = true
	_, _, err := (&settings{}).syncReleases(bg, p, t.TempDir())
	var limit limitError
	if !errors.As(fmt.Errorf("releases: %w", err), &limit) || limit.until.Unix() < reset || limit.until.Unix() > reset+60 {
		t.Errorf("limit: %v", err)
	}
}

func TestEdit(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(s.list, []byte("github.com/a/b wiki # note\ngithub.com/o/* no-forks\n"), 0o644)
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	post := func(form, want string) {
		t.Helper()
		resp, err := http.Post(srv.URL+"/edit", "application/x-www-form-urlencoded", strings.NewReader(form))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got, _ := s.readList(); got != want {
			t.Errorf("%s:\n%s\nwant:\n%s", form, got, want)
		}
	}
	const ab, o = "https://github.com/a/b releases=0 # note\n", "github.com/o/* no-forks\n"
	post("name=github.com/a/b&releases=0", ab+o)
	post("name=github.com/a/b&releases=number&count=", ab+o)
	post("name=github.com/x/y&releases=3", ab+o)
	const o2 = "https://github.com/o/* releases=2 no-forks\n"
	post("name=github.com/o/*&releases=number&count=2&trim=on", ab+o2)
	if len(s.trim) != 0 {
		t.Error("an owner line must not delete releases")
	}
	post("name=github.com/o/one&releases=1&trim=on", ab+o2+"https://github.com/o/one releases=1\n")

	resp, err := http.Post(srv.URL+"/edit", "application/x-www-form-urlencoded", strings.NewReader("name=github.com/a/b&releases=0&title=+My+%23game++%26+%3Cb%3E%0Ax"))
	if err != nil {
		t.Fatal(err)
	}
	b := new(bytes.Buffer)
	b.ReadFrom(resp.Body) // the page after the redirect
	resp.Body.Close()
	if !strings.Contains(b.String(), "My #game &amp; &lt;b&gt; x</a><small>github.com/a/b</small>") {
		t.Error("own name is not shown")
	}
	if got, _ := s.readList(); !strings.HasPrefix(got, "https://github.com/a/b name=My+%23game+%26+%3Cb%3E+x releases=0 # note\n") {
		t.Errorf("own name in the list: %s", got)
	}

	// Deleting: only with the number that was asked for, and only what is not kept.
	p := project{hostName: "github.com", path: "o/one", releases: 5}
	if s.mustTrim(p) {
		t.Error("a round with the old number would delete releases")
	}
	p.releases = 1
	dir := t.TempDir()
	for _, tag := range []string{"v1", "v2", "v3"} {
		os.MkdirAll(filepath.Join(dir, tag, "files"), 0o755)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "empty") {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, `[{"tag_name":"v3"},{"tag_name":"v2"}]`)
	}))
	defer srv2.Close()
	left := func() string {
		m, _ := filepath.Glob(filepath.Join(dir, "*"))
		for i := range m {
			m[i] = filepath.Base(m[i])
		}
		return strings.Join(m, " ")
	}
	p.host = &host{kind: github, api: srv2.URL + "/empty"}
	if s.syncReleases(bg, p, dir); left() != "v1 v2 v3" {
		t.Errorf("an empty answer deleted releases: %s", left())
	}
	p.host = &host{kind: github, api: srv2.URL}
	if _, _, err := s.syncReleases(bg, p, dir); err != nil || left() != "v3" {
		t.Errorf("left: %s, %v", left(), err)
	}
	if s.mustTrim(p) {
		t.Error("would delete again next time")
	}
}

func TestActivity(t *testing.T) {
	var k logKeep
	for i := 1; i <= logLines+5; i++ {
		fmt.Fprintf(&k, "line %d\n", i)
	}
	if l, last := k.since(last(&k) - 2); len(l) != 2 || l[1] != fmt.Sprintf("line %d", last) {
		t.Errorf("%v %d", l, last)
	}
	if l, _ := k.since(0); len(l) != logLines || l[0] != "line 6" {
		t.Errorf("%d lines from %q", len(l), l[0])
	}
	if l, _ := k.since(99999); len(l) != logLines {
		t.Error("nothing after a restart")
	}

	var told []string
	g := gitErrors{tell: func(s string, n int) { told = append(told, fmt.Sprint(n, " ", s)) }}
	for _, s := range []string{"remote: Counting objects:  50% (1/", "2)\rReceiving objects: 100% (2/2), 1 MiB\nfatal: no", "pe\n"} {
		g.Write([]byte(s))
	}
	if got := strings.Join(told, "|"); got != "50 Counting objects:  50% (1/2)|100 Receiving objects: 100% (2/2), 1 MiB" {
		t.Error(got)
	}
	if g.String() != "fatal: nope\n" {
		t.Errorf("%q", g.String())
	}

	var got *progress
	c := &counted{r: strings.NewReader("abcd"), total: 8, what: "x", tell: func(p *progress) { got = p }}
	c.Read(make([]byte, 4))
	if got == nil || got.Percent != 50 {
		t.Errorf("%+v", got)
	}
}

func last(k *logKeep) int { _, n := k.since(0); return n }

func TestDetails(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	run(t, src, "init", "--quiet", "-b", "trunk")
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644)
	run(t, src, "add", ".")
	commit(t, src, "first <b>")
	p, _ := s.parseLine([]string{"github.com/o/p"})
	dir := p.dir(s.data)
	if _, err := syncGit(bg, nil, filepath.ToSlash(src), filepath.Join(dir, "repo.git")); err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(dir, "releases", "rel%2F1", "files")
	os.MkdirAll(files, 0o755)
	os.WriteFile(filepath.Join(files, "x%2Fy z.zip"), []byte("zipzip"), 0o644)
	writeJSON(filepath.Join(dir, "releases", "rel%2F1", "downloaded.json"), map[string]string{"x%2Fy z.zip": "1"})
	os.WriteFile(filepath.Join(dir, "releases", "rel%2F1", "release.json"), []byte(`{"tag_name":"rel/1","name":"Big one","body":"<i>notes</i>","published_at":"2026-01-02T03:04:05Z","assets":[{"id":1,"name":"x/y z.zip","state":"uploaded"},{"id":2,"name":"gone.zip","state":"uploaded"}]}`), 0o644)
	writeJSON(filepath.Join(dir, "status.json"), state{Name: "github.com/o/p"})
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	get := func(path string, want int) string {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(bytes.Buffer)
		b.ReadFrom(resp.Body)
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
		return b.String()
	}
	body := get("/project?name=github.com/o/p", 200)
	link := "file?name=github.com%2fo%2fp&amp;release=rel%252F1&amp;file=x%252Fy%20z.zip"
	for _, want := range []string{"rel/1", "Big one", "&lt;i&gt;notes", "1 not downloaded", "x/y z.zip", "first &lt;b&gt;", "1 commits on trunk", link, "</html>"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if t.Failed() {
		t.Log(body)
	}
	if got := get("/"+strings.ReplaceAll(link, "&amp;", "&"), 200); got != "zipzip" {
		t.Errorf("file: %q", got)
	}
	if got := get("/source?name=github.com/o/p", 200); !strings.HasPrefix(got, "PK") || !strings.Contains(got, "a.txt") {
		t.Error("source zip is wrong")
	}
	get("/project?name=github.com/o/none", 404)
	get("/project?name=github.com/o/..", 404)
	for _, bad := range []string{"release=..&file=status.json", "release=rel%252F1&file=..%2Frelease.json", "release=rel%252F1&file=..%5Crelease.json", "release=rel%252F1&file=.", "release=&file=x"} {
		get("/file?name=github.com/o/p&"+bad, 404)
	}
}

func TestForgejoSite(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("token sent to another server")
		}
		fmt.Fprint(w, "outside")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		page := r.FormValue("page")
		switch r.URL.Path {
		case "/api/v1/version":
			fmt.Fprint(w, `{"version":"13.0.0+gitea-1.22.0"}`)
		case "/api/v1/user":
			w.WriteHeader(http.StatusForbidden) // the token may not read this
		case "/api/v1/users/me/repos": // pages smaller than asked for
			fmt.Fprint(w, map[string]string{"1": `[{"full_name":"me/a"}]`, "2": `[{"full_name":"me/b","fork":true}]`, "3": `[]`}[page])
		case "/api/v1/repos/me/a/releases":
			if page != "1" {
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprintf(w, `[{"tag_name":"v1","assets":[{"id":1,"name":"f","size":4,"browser_download_url":"http://localhost:3000/me/a/releases/download/v1/f"},{"id":2,"name":"link","size":0,"type":"external","browser_download_url":"%s/x"}]}]`, other.URL)
		case "/me/a/releases/download/v1/f":
			fmt.Fprint(w, "file")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if _, err := s.addProject([]string{srv.URL + "/me/a"}); err == nil {
		t.Error("project of an unknown site accepted")
	}
	for _, bad := range [][2]string{{srv.URL, ""}, {srv.URL, "bad"}, {srv.URL + "/me/a", "good"}, {"ftp://x", ""}, {"http://127.0.0.1:1", ""}} {
		if _, err := s.addSite(bg, bad[0], bad[1]); err == nil {
			t.Errorf("site %v accepted", bad)
		}
	}
	name, err := s.addSite(bg, srv.URL+"/", "good")
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.addProject([]string{srv.URL + "/me/a/src/branch/main"})
	if err != nil || p.path != "me/a" || p.host.kind != forgejo {
		t.Fatalf("%+v %v", p, err)
	}
	if strings.Contains(filepath.Base(filepath.Dir(filepath.Dir(p.dir("x")))), ":") {
		t.Error("colon in a folder name")
	}
	if l, err := p.host.listProjects(bg, "me", false); err != nil || strings.Join(l, " ") != "me/a me/b" {
		t.Error(l, err)
	}
	dir := t.TempDir()
	if _, _, err := s.syncReleases(bg, p, dir); err != nil {
		t.Error(err)
	}
	for f, want := range map[string]string{"f": "file", "link": "outside"} {
		if b, _ := os.ReadFile(filepath.Join(dir, "v1", "files", f)); string(b) != want {
			t.Errorf("%s = %q", f, b)
		}
	}
	// Kept after a restart and after a change of the folder, never shown, and in use.
	if err := s.setData(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	again, err := loadSettings()
	if err != nil || again.allHosts()[name] == nil || again.allHosts()[name].token != "good" {
		t.Errorf("after a restart: %v", err)
	}
	web := httptest.NewServer(s.handler())
	defer web.Close()
	resp, _ := http.Get(web.URL)
	b := new(bytes.Buffer)
	b.ReadFrom(resp.Body)
	resp.Body.Close()
	if !strings.Contains(b.String(), name) || !strings.Contains(b.String(), "</html>") || strings.Contains(b.String(), "good\"") {
		t.Error("page is wrong")
	}
	if err := s.removeSite(name); err == nil {
		t.Error("removed a site that is in use")
	}
	s.removeProject(p.name())
	if err := s.removeSite(name); err != nil || s.allHosts()[name] != nil {
		t.Error(err)
	}
}

func TestUnknownSiteIsAdded(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	lab := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/projects" {
			fmt.Fprint(w, `[]`)
			return
		}
		http.NotFound(w, r)
	}))
	defer lab.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>") }))
	defer other.Close()
	web := httptest.NewServer(s.handler())
	defer web.Close()
	for address, want := range map[string]int{lab.URL + "/group/sub/p": 200, other.URL + "/a/b": 400} {
		resp, err := http.PostForm(web.URL+"/add", map[string][]string{"address": {address}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", address, resp.StatusCode, want)
		}
	}
	if h := s.allHosts()[strings.TrimPrefix(lab.URL, "http://")]; h == nil || h.kind != gitlab || len(s.allHosts()) != 4 {
		t.Errorf("sites: %v", s.allHosts())
	}
	if got, _ := s.readList(); got != lab.URL+"/group/sub/p\n" {
		t.Error(got)
	}
}

func TestProjectWithoutReleases(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[]`) }))
	defer srv.Close()
	p, _ := s.addProject([]string{"codeberg.org/o/p", "releases=1"})
	p.host = &host{kind: forgejo, web: srv.URL, api: srv.URL}
	s.check(bg, p) // the code part fails here, the releases part does not
	rec := httptest.NewRecorder()
	s.show(rec, 200, "", "")
	if !strings.Contains(html.UnescapeString(rec.Body.String()), "newest release + any nightly (project has none)") {
		t.Error("the page does not say that there are no releases")
	}
}

func TestSchedule(t *testing.T) {
	for v, want := range map[string]string{"30m": "every 30 minutes", "60m": "every hour", "6h": "every 6 hours", "1d": "every day", "48h": "every 2 days", "90m": "every 90 minutes"} {
		if d, err := parseEvery(v); err != nil || everyText(d) != want {
			t.Errorf("%s: %q %v", v, everyText(d), err)
		}
	}
	for _, bad := range []string{"", "6", "h", "0m", "-1h", "30s", "90s", "999d", "99999999999d", "9000h", "1.5d"} {
		if d, err := parseEvery(bad); err == nil {
			t.Errorf("%q accepted as %v", bad, d)
		}
	}
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	// One server for the project list of "o"; the code part fails, which does not matter here.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/users/o/repos") && r.FormValue("page") == "1" {
			fmt.Fprint(w, `[{"full_name":"o/fast"},{"full_name":"o/other"}]`)
			return
		}
		if strings.Contains(r.URL.Path, "/orgs/") {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	name := strings.TrimPrefix(srv.URL, "http://")
	if err := s.saveOwn(func(o *saved) { o.Sites = []site{{Web: srv.URL, Kind: "forgejo"}} }); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(s.list, []byte(srv.URL+"/o/* releases=0\n"+srv.URL+"/o/fast every=30m releases=0\n"), 0o644)
	keys := func(at time.Time) string {
		only, _ := s.due(at)
		var out []string
		for k := range only {
			out = append(out, strings.TrimPrefix(k, name))
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	checked := func(only map[string]bool) string { // which projects one round looks at
		for _, p := range []string{"fast", "other"} {
			os.RemoveAll(filepath.Join(s.data, strings.ReplaceAll(name, ":", "_"), "o", p))
		}
		s.known = nil // as after a start
		s.round(bg, only)
		states, _ := readStates(s.data)
		var out []string
		for _, st := range states {
			out = append(out, strings.TrimPrefix(st.Name, name))
		}
		return strings.Join(out, " ")
	}
	now := time.Now()
	if got := keys(now); got != "/o/* /o/fast" {
		t.Errorf("at the start: %q", got)
	}
	if got := checked(nil); got != "/o/fast /o/other" {
		t.Errorf("full round: %q", got)
	}
	if got := keys(now.Add(20 * time.Minute)); got != "" {
		t.Errorf("after 20 minutes: %q", got)
	}
	if got := keys(now.Add(31 * time.Minute)); got != "/o/fast" {
		t.Errorf("after 31 minutes: %q", got)
	}
	if got := checked(map[string]bool{name + "/o/*": true}); got != "/o/other" {
		t.Errorf("the owner line alone: %q", got)
	}
	if err := s.setDefaultEvery("10m"); err != nil {
		t.Fatal(err)
	}
	if got := keys(now.Add(20 * time.Minute)); got != "/o/*" {
		t.Errorf("with a shorter default: %q", got)
	}
	if again, err := loadSettings(); err != nil || again.interval != 10*time.Minute || len(again.own.Sites) != 1 {
		t.Errorf("after a restart: %v", err)
	}

	web := httptest.NewServer(s.handler())
	defer web.Close()
	post := func(path, form string) string {
		resp, err := http.Post(web.URL+path, "application/x-www-form-urlencoded", strings.NewReader(form))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(bytes.Buffer)
		b.ReadFrom(resp.Body)
		return b.String()
	}
	s.takeWanted()
	if body := post("/edit", "name="+name+"/o/fast&releases=0&check=own&n=2&unit=d"); !strings.Contains(body, "every 2 days, next") {
		t.Error("own time is not shown")
	}
	if len(s.takeWanted()) != 0 {
		t.Error("a new time alone must not start a check")
	}
	if got, _ := s.readList(); !strings.Contains(got, "/o/fast releases=0 every=2d\n") {
		t.Error(got)
	}
	post("/edit", "name="+name+"/o/fast&releases=0&n=2&unit=d")
	if got, _ := s.readList(); !strings.Contains(got, "/o/fast releases=0\n") {
		t.Errorf("back to the default: %s", got)
	}
	if body := post("/every", "n=1&unit=x"); !strings.Contains(body, "Not changed") {
		t.Error("wrong unit accepted")
	}
	if body := post("/every", "n=3&unit=h"); !strings.Contains(body, "every 3 hours") || !strings.Contains(body, "</html>") {
		t.Error("new default is not shown")
	}
}

func TestCategories(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(s.list, []byte("github.com/a/one releases=2 every=1h # note\ngithub.com/a/two category=games\ngithub.com/o/* category=Tools\ngithub.com/a/three\n"), 0o644)
	for _, n := range []string{"github.com/o/x", "github.com/a/gone"} {
		p, _ := s.parseLine([]string{n})
		os.MkdirAll(p.dir(s.data), 0o755)
		writeJSON(filepath.Join(p.dir(s.data), "status.json"), state{Name: n, Error: "bad"})
	}
	show := func() string {
		rows, _, err := s.rows()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, g := range groupRows(rows) {
			out = append(out, fmt.Sprintf("%s:%d/%d/%d", g.Name, len(g.Rows), g.Projects, g.Problems))
		}
		return strings.Join(out, " ")
	}
	if got := show(); got != "games:1/1/0 Tools:2/1/1 No category:2/2/0 Not tracked, backup kept:1/1/0" {
		t.Error(got)
	}
	web := httptest.NewServer(s.handler())
	defer web.Close()
	post := func(form string, want int) string {
		resp, err := http.Post(web.URL+"/move", "application/x-www-form-urlencoded", strings.NewReader(form))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(bytes.Buffer)
		b.ReadFrom(resp.Body)
		if resp.StatusCode != want {
			t.Errorf("%s: %d", form, resp.StatusCode)
		}
		return b.String()
	}
	body := post("category=My+%23+%3Cgames%3E&name=github.com/a/one&name=github.com/a/two&name=github.com/o/*", 200)
	if !strings.Contains(body, `aria-expanded="true">My # &lt;games&gt;</button>`) || !strings.Contains(body, "</html>") {
		t.Error("heading is not shown")
	}
	const want = "https://github.com/a/one category=My+%23+%3Cgames%3E releases=2 every=1h # note\nhttps://github.com/a/two category=My+%23+%3Cgames%3E\nhttps://github.com/o/* category=My+%23+%3Cgames%3E\ngithub.com/a/three\n"
	list := func(want string) {
		t.Helper()
		if got, _ := s.readList(); got != want {
			t.Errorf("list:\n%s", got)
		}
	}
	list(want)
	post("category=x", 400)
	post("category=x&name=github.com/a/three&name=github.com/o/x", 400) // all or nothing
	post("category="+strings.Repeat("x", 81)+"&name=github.com/a/three", 400)
	list(want)
	post("category=&name=github.com/a/two", 200)
	list(strings.Replace(want, "a/two category=My+%23+%3Cgames%3E", "a/two", 1))
}

func TestNightly(t *testing.T) {
	for tag, want := range map[string]bool{"nightly": true, "Nightly-2026-12-30": true, "v1.2-dev": true, "continuous": true, "v1.0": false, "v0.7.3-beta.1": false, "v1.0-rc4": false, "devil-2": false, "v2-edgecase": false, "latest": false} {
		if isNightly(tag, "Edge fixes", false) != want {
			t.Errorf("%s: nightly is %v", tag, !want)
		}
	}
	if !isNightly("latest", "", true) || !isNightly("build-55", "Nightly build", false) {
		t.Error("nightly by its name is missed")
	}
	// More nightlies than fit on one page stand before the full releases.
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var out []string
		switch r.FormValue("page") {
		case "1":
			for i := 100; i > 0; i-- {
				out = append(out, fmt.Sprintf(`{"tag_name":"nightly-%d"}`, i))
			}
		case "2":
			out = []string{`{"tag_name":"v3","draft":true}`, `{"tag_name":"v2-beta"}`, `{"tag_name":"nightly-0"}`, `{"tag_name":"v1"}`}
		}
		fmt.Fprintf(w, "[%s]", strings.Join(out, ","))
	}))
	defer srv.Close()
	h := &host{kind: github, api: srv.URL}
	for want, tags := range map[int]string{1: "nightly-100 v2-beta", 2: "nightly-100 v2-beta v1"} {
		list, err := h.listReleases(bg, "o/p", want)
		var got []string
		for _, r := range list {
			got = append(got, r.tag)
		}
		if err != nil || strings.Join(got, " ") != tags {
			t.Errorf("%d: %v %v", want, got, err)
		}
	}
	if all, _ := h.listReleases(bg, "o/p", -1); len(all) != 103 {
		t.Errorf("all: %d", len(all))
	}
	dir := t.TempDir()
	if _, latest, err := (&settings{}).syncReleases(bg, project{host: h, path: "o/p", releases: 1}, dir); err != nil || latest != "v2-beta" {
		t.Errorf("shown as newest: %s %v", latest, err)
	}
}

func TestOldNightliesGo(t *testing.T) {
	list, fail := "", false
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/f" {
			if fail {
				w.WriteHeader(http.StatusBadGateway)
			} else {
				fmt.Fprint(w, "data")
			}
			return
		}
		fmt.Fprint(w, strings.ReplaceAll(list, "URL", srv.URL))
	}))
	defer srv.Close()
	rel := func(tag string, id int) string {
		return fmt.Sprintf(`{"tag_name":"%s","assets":[{"id":%d,"name":"f","size":4,"state":"uploaded","browser_download_url":"URL/f"}]}`, tag, id)
	}
	dir := t.TempDir()
	p := project{host: &host{kind: github, api: srv.URL}, path: "o/p", releases: 1}
	sync := func(want string) {
		t.Helper()
		(&settings{}).syncReleases(bg, p, dir)
		var got []string
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, _ error) error {
			if !d.IsDir() && strings.HasPrefix(d.Name(), "f") {
				rel, _ := filepath.Rel(dir, path)
				got = append(got, strings.Replace(filepath.ToSlash(rel), "/files", "", 1))
			}
			return nil
		})
		if s := strings.Join(got, " "); s != want {
			t.Errorf("saved: %s, want %s", s, want)
		}
	}
	list = "[" + rel("nightly-1", 1) + "," + rel("v1", 2) + "]"
	sync("nightly-1/f v1/f")
	// The new nightly fails to download: the old one stays.
	list, fail = "["+rel("nightly-2", 3)+","+rel("v2", 4)+","+rel("nightly-1", 1)+","+rel("v1", 2)+"]", true
	sync("nightly-1/f v1/f")
	// It is complete: the old nightly goes, the old full release stays.
	fail = false
	sync("nightly-2/f v1/f v2/f")
	// Replaced under the same name: no older copy, but there is one for a full release.
	list = "[" + rel("nightly-2", 5) + "," + rel("v2", 6) + "]"
	sync("nightly-2/f v1/f v2/f v2/f.previous")
	// No nightly there any more, or nothing at all: the last one stays.
	list = "[" + rel("v2", 6) + "]"
	sync("nightly-2/f v1/f v2/f v2/f.previous")
	list = "[]"
	sync("nightly-2/f v1/f v2/f v2/f.previous")
	// All releases means all nightlies too.
	p.releases = -1
	list = "[" + rel("nightly-3", 7) + "]"
	sync("nightly-2/f nightly-3/f v1/f v2/f v2/f.previous")
}

func TestDeleteRelease(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	list := ""
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/f" {
			fmt.Fprint(w, "data")
			return
		}
		fmt.Fprint(w, list)
	}))
	defer srv.Close()
	rel := func(tag string, ids ...int) string {
		var a []string
		for _, id := range ids {
			a = append(a, fmt.Sprintf(`{"id":%d,"name":"f%d","size":4,"state":"uploaded","browser_download_url":"%s/f"}`, id, id, srv.URL))
		}
		return fmt.Sprintf(`{"tag_name":"%s","assets":[%s]}`, tag, strings.Join(a, ","))
	}
	p, _ := s.addProject([]string{"github.com/o/p"})
	s.takeWanted()
	q := p
	q.host = &host{kind: github, api: srv.URL}
	dir := p.dir(s.data)
	os.MkdirAll(dir, 0o755)
	writeJSON(filepath.Join(dir, "status.json"), state{Name: p.name()})
	sync := func(want string) {
		t.Helper()
		if _, _, err := s.syncReleases(bg, q, filepath.Join(dir, "releases")); err != nil {
			t.Error(err)
		}
		var got []string
		items, _ := os.ReadDir(filepath.Join(dir, "releases"))
		for _, it := range items {
			got = append(got, it.Name())
		}
		if g := strings.Join(got, " "); g != want {
			t.Errorf("saved %q, want %q", g, want)
		}
	}
	web := httptest.NewServer(s.handler())
	defer web.Close()
	post := func(path, release string, want int) string {
		t.Helper()
		resp, err := http.PostForm(web.URL+"/release/"+path, map[string][]string{"name": {p.name()}, "release": {release}})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(bytes.Buffer)
		b.ReadFrom(resp.Body)
		if resp.StatusCode != want {
			t.Errorf("%s %s: %d %s", path, release, resp.StatusCode, b)
		}
		return b.String()
	}
	list = "[" + rel("nightly", 1) + "," + rel("v2/x", 2) + "," + rel("v1", 3) + "]"
	sync("nightly v2%2Fx")
	s.setWorking(p.name())
	post("delete", "nightly", 400) // busy, so nothing changes
	s.setWorking("")
	for _, bad := range []string{"", ".", "..", "../repo.git", "none"} {
		post("delete", bad, 400)
	}
	sync("nightly v2%2Fx")
	if body := post("delete", "v2%2Fx", 200); !strings.Contains(body, "Deleted by you") || !strings.Contains(body, "</html>") {
		t.Error("deleted release is not listed")
	}
	post("delete", "nightly", 200)
	sync("") // neither comes back, and v1 does not take the place
	list = "[" + rel("nightly", 1) + "," + rel("v2/x", 2, 9) + "," + rel("v1", 3) + "]"
	sync("") // a file added to a full release makes no new release
	list = "[" + rel("nightly", 5) + "," + rel("v3", 6) + "," + rel("v2/x", 2) + "]"
	sync("nightly v3") // both are new
	list = "[" + rel("v2/x", 2) + "]"
	sync("nightly v3")
	post("allow", "v2%2Fx", 200)
	if w := s.takeWanted(); !w[p.key()] {
		t.Error("no check after allowing it again")
	}
	sync("nightly v2%2Fx v3")
}

func TestDeleteFiles(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	list := ""
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/f" {
			fmt.Fprint(w, "data")
			return
		}
		fmt.Fprint(w, list)
	}))
	defer srv.Close()
	rel := func(tag string, first int) string {
		var a []string
		for i, name := range []string{"app.apk", "linux.zip"} {
			a = append(a, fmt.Sprintf(`{"id":%d,"name":"%s","size":4,"state":"uploaded","browser_download_url":"%s/f"}`, first+i, name, srv.URL))
		}
		return fmt.Sprintf(`{"tag_name":"%s","assets":[%s]}`, tag, strings.Join(a, ","))
	}
	p, _ := s.addProject([]string{"github.com/o/p"})
	q := p
	q.host = &host{kind: github, api: srv.URL}
	dir := p.dir(s.data)
	os.MkdirAll(dir, 0o755)
	writeJSON(filepath.Join(dir, "status.json"), state{Name: p.name()})
	sync := func(want string) {
		t.Helper()
		if _, _, err := s.syncReleases(bg, q, filepath.Join(dir, "releases")); err != nil {
			t.Error(err)
		}
		found, _ := filepath.Glob(filepath.Join(dir, "releases", "*", "files", "*"))
		var got []string
		for _, f := range found {
			got = append(got, filepath.Base(filepath.Dir(filepath.Dir(f)))+"/"+filepath.Base(f))
		}
		if g := strings.Join(got, " "); g != want {
			t.Errorf("saved %q, want %q", g, want)
		}
	}
	web := httptest.NewServer(s.handler())
	defer web.Close()
	post := func(path string, form map[string][]string, want int) string {
		t.Helper()
		form["name"] = []string{p.name()}
		resp, err := http.PostForm(web.URL+"/release/"+path, form)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(bytes.Buffer)
		b.ReadFrom(resp.Body)
		if resp.StatusCode != want {
			t.Errorf("%s %v: %d %s", path, form, resp.StatusCode, b)
		}
		return b.String()
	}
	list = "[" + rel("nightly", 1) + "," + rel("v1", 11) + "]"
	const all = "nightly/app.apk nightly/linux.zip v1/app.apk v1/linux.zip"
	sync(all)
	for _, bad := range [][]string{nil, {"none"}, {"app.apk", "none"}, {"../release.json"}, {".."}} {
		post("files", map[string][]string{"release": {"v1"}, "file": bad}, 400)
	}
	s.setWorking(p.name())
	post("files", map[string][]string{"release": {"v1"}, "file": {"app.apk"}}, 400)
	s.setWorking("")
	sync(all)
	body := post("files", map[string][]string{"release": {"v1"}, "file": {"app.apk"}}, 200)
	if !strings.Contains(body, "v1: app.apk") || !strings.Contains(body, "</html>") {
		t.Error("deleted file is not listed")
	}
	post("files", map[string][]string{"release": {"nightly"}, "file": {"app.apk"}}, 200)
	sync("nightly/linux.zip v1/linux.zip") // they stay away
	list = "[" + rel("nightly", 5) + "," + rel("v1", 15) + "]"
	sync("nightly/app.apk nightly/linux.zip v1/linux.zip v1/linux.zip.previous") // only the new nightly brings it back
	if u, _ := readUnwanted(dir); len(u) != 1 {
		t.Errorf("notes: %v", u)
	}
	list = "[" + rel("nightly", 5) + "," + rel("v2", 21) + "]"
	sync("nightly/app.apk nightly/linux.zip v1/linux.zip v1/linux.zip.previous v2/app.apk v2/linux.zip")
	list = "[" + rel("v1", 15) + "]"
	post("allow", map[string][]string{"release": {"v1/app.apk"}}, 200)
	sync("nightly/app.apk nightly/linux.zip v1/app.apk v1/linux.zip v1/linux.zip.previous v2/app.apk v2/linux.zip")
	// Deleting the whole release needs one note only.
	post("files", map[string][]string{"release": {"v1"}, "file": {"app.apk"}}, 200)
	post("delete", map[string][]string{"release": {"v1"}}, 200)
	if u, _ := readUnwanted(dir); len(u) != 1 {
		t.Errorf("notes: %v", u)
	}
}

// A check that finds nothing new must not touch the backup folder, so that its disks can sleep.
func TestDisksSleep(t *testing.T) {
	config, data, there := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("REPOS_FILE", filepath.Join(config, "repos.txt"))
	t.Setenv("DATA_DIR", data)
	start := func() *settings {
		t.Helper()
		s, err := loadSettings()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := start()
	body, asset, code := "notes", 1, 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/f" {
			fmt.Fprint(w, "data")
			return
		}
		w.WriteHeader(code)
		fmt.Fprintf(w, `[{"tag_name":"v1","body":"%s","downloads":%d,"assets":[{"id":%d,"name":"a.zip","size":4,"state":"uploaded","browser_download_url":"http://%s/f"}]}]`, body, time.Now().UnixNano(), asset, r.Host)
	}))
	defer srv.Close()
	src := filepath.Join(there, "o", "p.git")
	os.MkdirAll(src, 0o755)
	run(t, src, "init", "--quiet", "-b", "main")
	commit(t, src, "one")
	p, err := s.addProject([]string{"github.com/o/p"})
	if err != nil {
		t.Fatal(err)
	}
	web := "file:///" + strings.TrimPrefix(filepath.ToSlash(there), "/")
	p.host = &host{kind: github, api: srv.URL, web: web}
	dir := p.dir(data)

	// check runs one and tells whether it left the folder alone. The folder is moved
	// away meanwhile when asleep is expected, so nothing in it can even be read.
	check := func(what string, asleep, fails bool) {
		t.Helper()
		if _, err := s.states(); err != nil { // the first look after a start is allowed
			t.Fatal(err)
		}
		before, _ := os.ReadFile(filepath.Join(dir, "status.json"))
		if asleep {
			if err := os.Rename(dir, dir+".away"); err != nil {
				t.Fatal(err)
			}
		}
		_, err := s.check(bg, p)
		if (err != nil) != fails {
			t.Errorf("%s: %v", what, err)
		}
		if asleep {
			if _, err := os.Stat(dir); err == nil {
				t.Fatalf("%s: the backup folder was used", what)
			}
			if err := os.Rename(dir+".away", dir); err != nil {
				t.Fatal(err)
			}
			return
		}
		if after, _ := os.ReadFile(filepath.Join(dir, "status.json")); bytes.Equal(before, after) {
			t.Errorf("%s: no full check", what)
		}
		// Times are in whole seconds, so make this one look older.
		var st state
		readJSON(filepath.Join(dir, "status.json"), &st)
		old := st.LastCheck.Add(-time.Hour)
		if e, ok := s.seen[p.key()]; ok {
			e.Full, e.Check = old, old
			s.seen[p.key()] = e
			s.saveSeen()
		}
		st.LastCheck = old
		if !st.LastSuccess.IsZero() {
			st.LastSuccess = old
		}
		s.saveState(dir, st)
	}
	check("first", false, false)
	check("nothing new", true, false)
	if st, _ := s.states(); len(st) != 1 || time.Since(st[0].LastCheck) > time.Minute || time.Since(st[0].LastSuccess) > time.Minute {
		t.Errorf("the check is not shown: %+v", st)
	}
	s = start()
	check("after a restart", true, false)
	if st, _ := s.states(); len(st) != 1 || time.Since(st[0].LastCheck) > time.Minute {
		t.Errorf("the check is not shown after a restart: %+v", st)
	}

	// Everything that a backup saves wakes the disks.
	last := commit(t, src, "two")
	check("new commit", false, false)
	if got := run(t, filepath.Join(dir, "repo.git"), "rev-parse", "main"); got != last {
		t.Error("the new commit is not saved")
	}
	check("nothing new", true, false)
	run(t, src, "tag", "v1")
	check("new tag", false, false)
	run(t, src, "branch", "deep/er")
	check("new branch", false, false)
	asset = 2
	check("new file", false, false)
	body = "edited"
	check("edited notes", false, false)
	check("nothing new", true, false)
	p.skip = []string{"zip"}
	check("other skip words", false, false)
	p.releases = 2
	check("other number of releases", false, false)
	check("nothing new", true, false)

	// So does something that is missing or damaged here.
	if err := s.allowRelease(p.name(), "v1"); err != nil {
		t.Fatal(err)
	}
	check("allowed again", false, false)
	var st state
	readJSON(filepath.Join(dir, "status.json"), &st)
	st.HealthProblem = "damaged"
	s.saveState(dir, st)
	check("damaged", false, false)
	st.HealthProblem = ""
	s.saveState(dir, st)
	s.trim[p.key()] = p.releases
	check("other releases must go", false, false)
	st.LastCheck = time.Now().Add(-1000 * time.Hour).UTC().Truncate(time.Second)
	writeJSON(filepath.Join(dir, "status.json"), st)
	s = start()
	check("older copy of the folder", false, false)
	check("nothing new", true, false)

	// A project that is gone is told once and then left alone, until it is back.
	os.Rename(src, src+".gone")
	code = 404
	check("gone", false, true)
	check("still gone", true, true)
	os.Rename(src+".gone", src)
	code = 200
	check("back", false, false)
	check("nothing new", true, false)

	// A folder that somebody deleted while repokeep runs is found by the health check.
	os.RemoveAll(dir)
	s.takeWanted()
	if err := s.health(bg, state{Name: p.name()}); err == nil {
		t.Error("the health check misses a deleted folder")
	}
	if st, _ := s.states(); len(st) != 0 || !s.takeWanted()[p.key()] {
		t.Errorf("a deleted folder is not saved again: %v", st)
	}
	check("deleted folder", false, false)

	// An empty disk under the same path is no reason to believe that all is saved.
	os.RemoveAll(filepath.Join(data, "github.com"))
	s = start()
	check("empty disk", false, false)
	if got := run(t, filepath.Join(dir, "repo.git"), "rev-parse", "main"); got != last {
		t.Error("not saved again")
	}

	// The page and the search for due health checks use the memory only.
	st = state{Name: p.name(), LastCheck: time.Now().UTC(), HealthCheck: time.Now().UTC()}
	s.saveState(dir, st)
	page := func() string {
		w := httptest.NewRecorder()
		s.handler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		return w.Body.String()
	}
	first := page()
	os.Rename(filepath.Join(data, "github.com"), filepath.Join(there, "away"))
	s.used.at = time.Time{}
	if _, due := s.healthDue(time.Now()); due {
		t.Error("a health check is due")
	}
	if again := page(); again != first || !strings.Contains(again, "github.com/o/p") {
		t.Error("the page reads the disk")
	}
}

func TestHealth(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.addProject([]string{"github.com/o/p"})
	if err != nil {
		t.Fatal(err)
	}
	dir := p.dir(s.data)
	status := filepath.Join(dir, "status.json")
	os.MkdirAll(dir, 0o755)
	writeJSON(status, state{Name: p.name(), LastCheck: time.Now().Add(-time.Hour), LastSuccess: time.Now()})

	// Code: a pack, a single object and a large file.
	src, repo := t.TempDir(), filepath.Join(dir, "repo.git")
	run(t, src, "init", "--quiet", "-b", "main")
	save := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		run(t, src, "add", ".")
		commit(t, src, name)
		if _, err := syncGit(bg, nil, filepath.ToSlash(src), repo); err != nil {
			t.Fatal(err)
		}
	}
	save("one", strings.Repeat("some text to pack\n", 500))
	run(t, repo, "gc", "--quiet")
	save("two", "a single object")
	sum := func(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }
	lfs := filepath.Join(repo, "lfs", "objects", "aa", "bb", sum("large"))
	os.MkdirAll(filepath.Dir(lfs), 0o755)
	os.WriteFile(lfs, []byte("large"), 0o644)

	// A release with a file from before checksums.json and one that was just fetched.
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "new") }))
	defer fileSrv.Close()
	rdir := filepath.Join(dir, "releases", "v1")
	files := filepath.Join(rdir, "files")
	os.MkdirAll(files, 0o755)
	os.WriteFile(filepath.Join(files, "old.zip"), []byte("old"), 0o644)
	get := func(name string) {
		t.Helper()
		if err := s.download(bg, &host{kind: github, api: fileSrv.URL, web: fileSrv.URL}, asset{name: name, url: fileSrv.URL + "/f", size: 3}, filepath.Join(files, name), name); err != nil {
			t.Fatal(err)
		}
	}
	get("new.zip")

	check := func(want ...string) {
		t.Helper()
		var st state
		readJSON(status, &st)
		if err := s.health(bg, st); err != nil {
			t.Fatal(err)
		}
		st = state{}
		readJSON(status, &st)
		if (st.HealthProblem == "") != (len(want) == 0) || st.HealthCheck.IsZero() || st.LastSuccess.IsZero() {
			t.Errorf("found %q, want %q", st.HealthProblem, want)
		}
		for _, w := range want {
			if !strings.Contains(st.HealthProblem, w) {
				t.Errorf("%q not in %q", w, st.HealthProblem)
			}
		}
	}
	check()
	if sums, _ := readSums(rdir); sums["old.zip"] != sum("old") || sums["new.zip"] != sum("new") {
		t.Errorf("checksums %v", sums)
	}

	// One bad byte in each kind of file, and back again.
	spoil := func(path, want string) {
		t.Helper()
		good, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		bad := append([]byte(nil), good...)
		bad[len(bad)/2] ^= 0x55
		os.Chmod(path, 0o644)
		if err := os.WriteFile(path, bad, 0o644); err != nil {
			t.Fatal(err)
		}
		check(want)
		os.WriteFile(path, good, 0o644)
		check()
	}
	one := func(pattern string) string {
		t.Helper()
		found, _ := filepath.Glob(filepath.Join(repo, "objects", pattern))
		if len(found) == 0 {
			t.Fatal("no file ", pattern)
		}
		return found[0]
	}
	spoil(one("pack/*.pack"), "repo: damaged")
	spoil(one("[0-9a-f][0-9a-f]/*"), "repo: damaged object")
	spoil(lfs, "repo: damaged large file")
	lost := one("[0-9a-f][0-9a-f]/*")
	os.Rename(lost, lost+".away")
	check("repo: incomplete")
	os.Rename(lost+".away", lost)
	check()

	// A damaged release file goes aside, and is a problem until a good one is back.
	writeJSON(filepath.Join(rdir, "downloaded.json"), map[string]string{"new.zip": "1", "old.zip": "2"})
	s.takeWanted()
	os.WriteFile(filepath.Join(files, "new.zip"), []byte("nex"), 0o644)
	check("new.zip is damaged")
	if b, _ := os.ReadFile(filepath.Join(files, "new.zip.damaged")); string(b) != "nex" {
		t.Error("the damaged file was not kept")
	}
	done := map[string]string{}
	readJSON(filepath.Join(rdir, "downloaded.json"), &done)
	if len(done) != 1 || !s.takeWanted()[p.key()] {
		t.Errorf("the file is not fetched again: %v", done)
	}
	check("no good copy came back")
	get("new.zip")
	check()
	get("new.zip") // a new version: both checksums move along
	check()
	os.WriteFile(filepath.Join(files, "new.zip.previous"), []byte("bad"), 0o644)
	check("new.zip.previous is damaged")
	os.Remove(filepath.Join(files, "new.zip.previous.damaged"))
	check()
	os.Remove(filepath.Join(files, "old.zip"))
	check("old.zip is gone")
	check()

	// A project without releases is fine too.
	os.Rename(filepath.Join(dir, "releases"), filepath.Join(dir, "away"))
	var logged bytes.Buffer
	log.SetOutput(&logged)
	check()
	log.SetOutput(os.Stderr)
	os.Rename(filepath.Join(dir, "away"), filepath.Join(dir, "releases"))
	if strings.Contains(logged.String(), "ERROR") || !strings.Contains(logged.String(), "all fine") {
		t.Errorf("log: %s", logged.String())
	}

	// A stop halfway changes nothing.
	var st, after state
	readJSON(status, &st)
	stopped, cancel := context.WithCancel(bg)
	cancel()
	if err := s.health(stopped, st); err != nil {
		t.Error(err)
	}
	readJSON(status, &after)
	if after != st {
		t.Errorf("%+v became %+v", st, after)
	}

	// When it is due.
	now := time.Now().UTC().Truncate(time.Second)
	due := func(when string, want bool, change func(*state)) {
		t.Helper()
		st := state{Name: p.name(), LastCheck: now.Add(-time.Hour), HealthCheck: now.Add(-day)}
		change(&st)
		s.saveState(dir, st)
		s.healthTried = map[string]time.Time{}
		if _, ok := s.healthDue(now); ok != want {
			t.Errorf("%s: due is %v", when, ok)
		}
	}
	due("yesterday", false, func(st *state) {})
	due("long ago", true, func(st *state) { st.HealthCheck = now.Add(-31 * day) })
	due("never", true, func(st *state) { st.HealthCheck = time.Time{} })
	due("no backup yet", false, func(st *state) { st.HealthCheck, st.LastCheck = time.Time{}, time.Time{} })
	due("problem", true, func(st *state) { st.HealthProblem = "x" })
	due("problem, nothing fetched since", false, func(st *state) { st.HealthProblem, st.LastCheck = "x", now.Add(-2*day) })
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, httptest.NewRequest("POST", "/health", nil))
	due("asked for", true, func(st *state) {})
	s.healthAsked = time.Time{}

	// The page.
	s.saveState(dir, state{Name: p.name(), LastCheck: now, LastSuccess: now, HealthCheck: now, HealthProblem: "some file is damaged"})
	for path, want := range map[string]string{"/": "Damaged files</summary>", "/project?name=" + p.name(): "some file is damaged"} {
		w := httptest.NewRecorder()
		s.handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if b := w.Body.String(); !strings.Contains(b, want) || !strings.Contains(b, "</html>") || (path == "/" && !strings.Contains(b, "B free</span>")) {
			t.Errorf("%s: no %q", path, want)
		}
	}
}

func TestUpdatingShown(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	p, _ := s.addProject([]string{"github.com/o/p"})
	s.addProject([]string{"github.com/o/q"})
	see := func(want int) {
		t.Helper()
		page, feed := httptest.NewRecorder(), httptest.NewRecorder()
		s.handler().ServeHTTP(page, httptest.NewRequest("GET", "/", nil))
		s.handler().ServeHTTP(feed, httptest.NewRequest("GET", "/activity", nil))
		if n := strings.Count(page.Body.String(), `<span class="now">Updating`); n != want {
			t.Errorf("%d projects updating on the page, want %d", n, want)
		}
		if got := strings.Contains(feed.Body.String(), `"updating":true`); got != (want > 0) {
			t.Errorf("activity says updating: %v", got)
		}
	}
	see(0)
	s.setWorking(p.name())
	see(0) // a check alone is no update
	s.setProgress(&progress{What: "x"})
	see(1)
	s.setProgress(nil) // between two files
	see(1)
	s.setWorking("github.com/o/q")
	see(0)
	s.setWorking("")
	see(0)
}

func TestOldNotesStay(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.addProject([]string{"github.com/o/p"})
	if err != nil {
		t.Fatal(err)
	}
	list := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, list) }))
	defer srv.Close()
	q := p
	q.host = &host{kind: github, api: srv.URL}
	dir := p.dir(s.data)
	os.MkdirAll(dir, 0o755)
	writeJSON(filepath.Join(dir, "status.json"), state{Name: p.name()})
	sync := func(title, body string, downloads, want int) {
		t.Helper()
		list = fmt.Sprintf(`[{"tag_name":"nightly","body":"%s","assets":[]},{"tag_name":"v1","name":"%s","body":"%s","downloads":%d,"assets":[]}]`, body, title, body, downloads)
		changes, _, err := s.syncReleases(bg, q, filepath.Join(dir, "releases"))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range changes {
			if strings.Contains(c, "nightly: notes") {
				t.Errorf("notes of a nightly kept: %v", changes)
			}
		}
		if n := len(readNotes(filepath.Join(dir, "releases", "v1"))); n != want {
			t.Errorf("%d old notes, want %d (%v)", n, want, changes)
		}
		time.Sleep(5 * time.Millisecond) // the file names tell the time
	}
	sync("One", "first text", 1, 0)
	sync("One", "first text", 2, 0) // only the number of downloads changed
	sync("One", "second text", 3, 1)
	sync("Two", "second text", 4, 2)
	sync("Two", "second text", 5, 2)
	old := readNotes(filepath.Join(dir, "releases", "v1"))
	if len(old) != 2 || old[0].Title != "One" || old[0].Text != "second text" || old[1].Text != "first text" || time.Since(old[0].Until) > time.Minute {
		t.Errorf("old notes: %+v", old)
	}
	if n := readNotes(filepath.Join(dir, "releases", "nightly")); len(n) != 0 {
		t.Errorf("notes of a nightly kept: %+v", n)
	}
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, httptest.NewRequest("GET", "/project?name="+p.name(), nil))
	if body := w.Body.String(); !strings.Contains(body, "first text") || !strings.Contains(body, "Notes until") || !strings.Contains(body, "</html>") {
		t.Error("old notes are not on the page")
	}
}

func TestSkipFiles(t *testing.T) {
	t.Setenv("REPOS_FILE", filepath.Join(t.TempDir(), "repos.txt"))
	t.Setenv("DATA_DIR", t.TempDir())
	s, err := loadSettings()
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(s.handler())
	defer web.Close()
	post := func(path string, form map[string][]string, want int) {
		t.Helper()
		resp, err := http.PostForm(web.URL+"/"+path, form)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(bytes.Buffer)
		b.ReadFrom(resp.Body)
		if resp.StatusCode != want || !strings.Contains(b.String(), "</html>") {
			t.Errorf("%s %v: %d", path, form, resp.StatusCode)
		}
	}
	const name = "github.com/o/p"
	now := func() project {
		t.Helper()
		text, _ := s.readList()
		entries, err := s.parseList(strings.NewReader(text))
		p, ok := findSettings(entries, name)
		if err != nil || !ok {
			t.Fatalf("list %q: %v", text, err)
		}
		return p
	}
	skip := func(want string, own bool) {
		t.Helper()
		if p := now(); skipText(p.skip) != want || p.ownSkip != own {
			t.Errorf("skips %q (own: %v), want %q (own: %v)", p.skip, p.ownSkip, want, own)
		}
	}

	// The default counts for a project without words of its own, also after a restart.
	post("add", map[string][]string{"address": {name}}, 200)
	skip("", false)
	post("skip", map[string][]string{"words": {" Android,macos  .dmg, android"}}, 200)
	skip("android, macos, .dmg", false)
	post("skip", map[string][]string{"words": {"android, a"}}, 400)
	again, err := loadSettings()
	if err != nil || skipText(again.defaultSkip()) != "android, macos, .dmg" {
		t.Errorf("after a restart: %q, %v", again.defaultSkip(), err)
	}

	// Its own words replace the default, and so does an empty field.
	edit := func(mode, words string, want int) {
		t.Helper()
		post("edit", map[string][]string{"name": {name}, "skip": {mode}, "words": {words}}, want)
	}
	edit("words", "arm64, c++ #1", 200)
	skip("arm64, c++, #1", true)
	edit("words", "x", 400)
	skip("arm64, c++, #1", true)
	if err := s.moveProjects([]string{name}, "Tools"); err != nil {
		t.Error(err)
	}
	skip("arm64, c++, #1", true)
	edit("words", "", 200)
	skip("", true)
	edit("", "ignored", 200)
	skip("android, macos, .dmg", false)
	if _, check, err := s.editProject(name, []string{"skip="}, false); err != nil || !check {
		t.Errorf("a change of the words must start a check: %v %v", check, err)
	}
	if _, check, err := s.editProject(name, []string{"skip="}, false); err != nil || check {
		t.Errorf("no change must not start one: %v %v", check, err)
	}
	edit("", "", 200)

	// Now with releases.
	list := ""
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/f" {
			fmt.Fprint(w, "data")
			return
		}
		fmt.Fprint(w, list)
	}))
	defer srv.Close()
	rel := func(tag string, first int, names ...string) string {
		var a []string
		for i, n := range names {
			a = append(a, fmt.Sprintf(`{"id":%d,"name":"%s","size":4,"state":"uploaded","browser_download_url":"%s/f"}`, first+i, n, srv.URL))
		}
		return fmt.Sprintf(`{"tag_name":"%s","assets":[%s]}`, tag, strings.Join(a, ","))
	}
	dir := filepath.Join(now().dir(s.data), "releases")
	sync := func(want string) {
		t.Helper()
		p := now()
		p.host = &host{kind: github, api: srv.URL}
		if _, _, err := s.syncReleases(bg, p, dir); err != nil {
			t.Error(err)
		}
		found, _ := filepath.Glob(filepath.Join(dir, "*", "files", "*"))
		var got []string
		for _, f := range found {
			got = append(got, filepath.Base(filepath.Dir(filepath.Dir(f)))+"/"+filepath.Base(f))
		}
		if g := strings.Join(got, " "); g != want {
			t.Errorf("saved %q, want %q", g, want)
		}
	}
	list = "[" + rel("nightly-1", 1, "App-Android.apk", "linux.zip") + "," + rel("v1", 11, "App-Android.apk", "linux.zip") + "]"
	sync("nightly-1/linux.zip v1/linux.zip")
	if all, err := readReleases(now(), dir); err != nil || len(all) != 2 || all[0].Skipped != 1 || all[0].Missing != 0 {
		t.Errorf("shown as %+v, %v", all, err)
	}
	// A nightly is complete without the skipped files, so it replaces the older one.
	list = "[" + rel("nightly-2", 5, "App-Android.apk", "linux.zip") + "," + rel("v1", 11, "App-Android.apk", "linux.zip") + "]"
	sync("nightly-2/linux.zip v1/linux.zip")
	// One of which nothing is saved does not.
	list = "[" + rel("nightly-3", 7, "App-Android.apk") + "," + rel("v1", 11, "App-Android.apk", "linux.zip") + "]"
	sync("nightly-2/linux.zip v1/linux.zip")
	// Without the words the files come, and they stay when the words are back.
	edit("words", "", 200)
	const all = "nightly-3/App-Android.apk v1/App-Android.apk v1/linux.zip"
	sync(all)
	edit("", "", 200)
	sync(all)
}
