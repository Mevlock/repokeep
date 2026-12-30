package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

//go:embed page.html project.html style.html
var pageFiles embed.FS

var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"when": when,
	"dict": func(kv ...any) map[string]any { // more than one value for a template
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	},
}).ParseFS(pageFiles, "*.html"))

type row struct {
	state
	Web      string // address of the project
	All      bool   // an owner/* line
	Via      bool   // tracked through an owner/* line
	Tracked  bool
	Updating bool   // something new is coming in right now
	Keeps    string // which releases are saved
	Check    string // how often it is checked, and when next
	Category string
}

// group is one heading with its projects.
type group struct {
	Name               string
	Rows               []row
	Projects, Problems int
	Plain              bool // the projects without a category
	Movable            bool
}

// groupRows sorts the rows under their categories: by name, then those without
// one, then the backups that are no longer tracked.
func groupRows(rows []row) []group {
	var named []group
	none := group{Name: "No category", Plain: true}
	old := group{Name: "Not tracked, backup kept"}
	at := map[string]int{}
	for _, r := range rows {
		g := &none
		if !r.Tracked {
			g = &old
		} else if key := strings.ToLower(r.Category); key != "" {
			i, ok := at[key]
			if !ok {
				i = len(named)
				at[key] = i
				named = append(named, group{Name: r.Category})
			}
			g = &named[i]
		}
		g.Rows = append(g.Rows, r)
		if !r.All {
			g.Projects++
		}
		if r.Trouble() != "" && (r.Tracked || r.HealthProblem != "") {
			g.Problems++
		}
		g.Movable = g.Movable || (r.Tracked && !r.Via)
	}
	sort.Slice(named, func(i, j int) bool { return strings.ToLower(named[i].Name) < strings.ToLower(named[j].Name) })
	for _, g := range []group{none, old} {
		if len(g.Rows) > 0 {
			named = append(named, g)
		}
	}
	return named
}

func (r row) sortKey() string {
	if r.Title != "" {
		return strings.ToLower(r.Title + " " + r.Name)
	}
	return strings.ToLower(r.Name[strings.Index(r.Name, "/")+1:])
}

// editing fills the edit form.
type editing struct {
	Category string
	Name     string
	Title    string
	All      bool
	Mode     string // "" default, "0" none, "all", "number"
	Count    int
	Wiki     bool
	Every    bool // it has a time of its own
	Schedule schedule
	OwnSkip  bool   // it has skip words of its own
	Skip     string // its words, or the default ones to start from
}

// schedule fills the fields for a time between checks.
type schedule struct {
	N    int
	Unit string // m, h or d
}

func newSchedule(d time.Duration) schedule {
	n, unit := splitEvery(d)
	return schedule{n, unit}
}

type pageData struct {
	Groups     []group
	Categories []string // for the suggestions in the forms
	Rows       []row
	Projects   int
	Problems   int
	Working    string
	Data       string // storage folder
	Used       string // disk space of all backups
	Free       string // room left on that disk, empty = not known
	Low        bool   // hardly any room left
	Sites      []siteRow
	SitesOpen  bool
	Message    string // what went wrong with the last action
	ListErr    string
	Every      string // default time between checks
	Schedule   schedule
	Skip       string // default words that keep release files away
	Default    string // releases saved when a project does not say
	Edit       *editing
	Address    string // typed address, shown again after a mistake
}

func keeps(n int) string {
	switch {
	case n < 0:
		return "all releases"
	case n == 0:
		return "code only"
	case n == 1:
		return "newest release + any nightly"
	}
	return fmt.Sprintf("newest %d releases + any nightly", n)
}

// everyField joins the number and the unit of a form.
func everyField(r *http.Request) string {
	return strings.TrimSpace(r.FormValue("n")) + r.FormValue("unit")
}

// options reads the fields that the add and edit forms share.
func options(r *http.Request) []string {
	var out []string
	v := strings.TrimSpace(r.FormValue("releases"))
	if v == "number" {
		v = strings.TrimSpace(r.FormValue("count"))
		if v == "" {
			v = "?" // refused with a clear message
		}
	}
	if v != "" {
		out = append(out, "releases="+v)
	}
	if t := strings.Join(strings.Fields(r.FormValue("title")), " "); t != "" {
		out = append(out, "name="+url.QueryEscape(t))
	}
	if c := strings.Join(strings.Fields(r.FormValue("category")), " "); c != "" {
		out = append(out, "category="+url.QueryEscape(c))
	}
	if r.FormValue("check") == "own" {
		out = append(out, "every="+everyField(r))
	}
	if r.FormValue("skip") == "words" {
		out = append(out, skipOption(splitSkip(r.FormValue("words"))))
	}
	if r.FormValue("wiki") != "" {
		out = append(out, "wiki")
	}
	return out
}

// editForm returns the present settings of a tracked project, or nil.
func (s *settings) editForm(name string) *editing {
	p, err := s.parseLine([]string{name})
	if err != nil {
		return nil
	}
	text, err := s.readList()
	if err != nil {
		return nil
	}
	entries, _ := s.parseList(strings.NewReader(text))
	now, ok := findSettings(entries, p.key())
	if !ok || trackedBy(entries, p.key()) == untracked {
		return nil
	}
	e := &editing{Name: p.name(), All: strings.HasSuffix(p.path, "/*"), Wiki: now.wiki, Count: 5}
	if now.key() == p.key() {
		e.Title = now.title
	}
	e.Category = now.category
	e.Every, e.Schedule = now.every > 0, newSchedule(s.everyOf(now))
	e.OwnSkip, e.Skip = now.ownSkip, skipText(now.skip)
	switch {
	case !now.ownCount:
	case now.releases < 0:
		e.Mode = "all"
	case now.releases == 0:
		e.Mode = "0"
	default:
		e.Mode, e.Count = "number", now.releases
	}
	return e
}

// rows joins the project list with the backups on disk.
func (s *settings) rows() ([]row, error, error) {
	text, err := s.readList()
	if err != nil {
		return nil, nil, err
	}
	entries, listErr := s.parseList(strings.NewReader(text))
	states, err := readStates(s.dataDir())
	if err != nil {
		return nil, nil, err
	}
	var out []row
	seen := map[string]bool{}
	for _, st := range states {
		key := strings.ToLower(st.Name)
		seen[key] = true
		tr := trackedBy(entries, key)
		r := row{state: st, Web: s.webAddress(st.Name), Tracked: tr != untracked, Via: tr == byOwner}
		if p, ok := findSettings(entries, key); ok && r.Tracked {
			r.Keeps, r.Check = keeps(p.releases), s.checkText(p)
			if st.NoReleases && p.releases != 0 {
				r.Keeps += " (project has none)"
			}
			r.Category = p.category
			r.Title = "" // the list counts, the saved title may be from before an edit
			if p.key() == key {
				r.Title = p.title
			}
		}
		out = append(out, r)
	}
	for _, e := range entries {
		if owner, all := strings.CutSuffix(e.name(), "/*"); all && !e.exclude {
			out = append(out, row{state: state{Name: e.name()}, Web: s.webAddress(owner), All: true, Tracked: true, Keeps: keeps(e.releases), Check: s.checkText(e), Category: e.category})
		} else if !seen[e.key()] && trackedBy(entries, e.key()) == byLine {
			seen[e.key()] = true
			out = append(out, row{state: state{Name: e.name(), Title: e.title}, Web: s.webAddress(e.name()), Tracked: true, Keeps: keeps(e.releases), Check: s.checkText(e), Category: e.category})
		}
	}
	for i := range out {
		out[i].Updating = s.isUpdating(out[i].Name)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tracked != out[j].Tracked {
			return out[i].Tracked
		}
		return out[i].sortKey() < out[j].sortKey()
	})
	return out, listErr, nil
}

// lowSpace is when the page warns about a full disk.
const lowSpace = 10 << 30

func (s *settings) show(w http.ResponseWriter, code int, message, address string, edit ...*editing) {
	rows, listErr, err := s.rows()
	if err != nil {
		log.Printf("ERROR web page: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	d := pageData{Rows: rows, Message: message, Address: address, Working: s.working(), Data: s.dataDir(), Default: keeps(s.releases), Used: size(s.used.of(s.dataDir())), Sites: s.siteRows(), SitesOpen: strings.HasPrefix(message, "Site"),
		Every: everyText(s.defaultEvery()), Schedule: newSchedule(s.defaultEvery()), Skip: skipText(s.defaultSkip())}
	if free, err := freeSpace(d.Data); err == nil {
		d.Free, d.Low = size(free), free < lowSpace
	}
	if len(edit) > 0 {
		d.Edit = edit[0]
	}
	d.Groups = groupRows(rows)
	for _, g := range d.Groups {
		if !g.Plain && g.Rows[0].Tracked {
			d.Categories = append(d.Categories, g.Name)
		}
	}
	if listErr != nil {
		d.ListErr = listErr.Error()
	}
	for _, r := range rows {
		if r.Tracked && !r.All {
			d.Projects++
		}
		if r.Trouble() != "" && (r.Tracked || r.HealthProblem != "") {
			d.Problems++
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := pages.ExecuteTemplate(w, "page.html", d); err != nil {
		log.Printf("web page: %v", err)
	}
}

func (s *settings) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if name := r.FormValue("edit"); name != "" {
			if e := s.editForm(name); e != nil {
				s.show(w, http.StatusOK, "", "", e)
				return
			}
		}
		s.show(w, http.StatusOK, "", "")
	})
	mux.HandleFunc("GET /project", s.serveDetails)
	mux.HandleFunc("GET /file", s.serveFile)
	mux.HandleFunc("GET /source", s.serveSource)
	mux.HandleFunc("GET /activity", s.serveActivity)
	mux.HandleFunc("POST /edit", func(w http.ResponseWriter, r *http.Request) {
		name := r.FormValue("name")
		p, check, err := s.editProject(name, options(r), r.FormValue("trim") != "")
		if err != nil {
			s.show(w, http.StatusBadRequest, "Not changed: "+err.Error(), "", s.editForm(name))
			return
		}
		log.Printf("%s: changed on the web page, now saving %s, checked %s", p.name(), keeps(p.releases), everyText(s.everyOf(p)))
		if check {
			s.request(p.key())
		} else {
			s.wakeUp() // the next check may be at another time now
		}
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /move", func(w http.ResponseWriter, r *http.Request) {
		category := strings.Join(strings.Fields(r.FormValue("category")), " ")
		names := r.Form["name"]
		err := errors.New("tick the projects first")
		if len(names) > 0 {
			err = s.moveProjects(names, category)
		}
		if err != nil {
			s.show(w, http.StatusBadRequest, "Not moved: "+err.Error(), "")
			return
		}
		log.Printf("%d projects moved to category %q", len(names), category)
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	deleteFiles := func(r *http.Request) error {
		return s.deleteFiles(r.FormValue("name"), r.FormValue("release"), r.Form["file"])
	}
	deleteRelease := func(r *http.Request) error { return s.deleteRelease(r.FormValue("name"), r.FormValue("release")) }
	allowRelease := func(r *http.Request) error { return s.allowRelease(r.FormValue("name"), r.FormValue("release")) }
	for path, act := range map[string]func(*http.Request) error{"files": deleteFiles, "delete": deleteRelease, "allow": allowRelease} {
		mux.HandleFunc("POST /release/"+path, func(w http.ResponseWriter, r *http.Request) {
			name := r.FormValue("name")
			if err := act(r); err != nil {
				http.Error(w, "Not done: "+err.Error(), http.StatusBadRequest)
				return
			}
			http.Redirect(w, r, "../project?name="+url.QueryEscape(name), http.StatusSeeOther)
		})
	}
	mux.HandleFunc("POST /every", func(w http.ResponseWriter, r *http.Request) {
		if err := s.setDefaultEvery(everyField(r)); err != nil {
			s.show(w, http.StatusBadRequest, "Not changed: "+err.Error(), "")
			return
		}
		log.Printf("projects without a time of their own are now checked %s", everyText(s.defaultEvery()))
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /skip", func(w http.ResponseWriter, r *http.Request) {
		if err := s.setDefaultSkip(r.FormValue("words")); err != nil {
			s.show(w, http.StatusBadRequest, "Not changed: "+err.Error(), "")
			return
		}
		log.Printf("projects without skip words of their own now skip release files with: %s", cmp.Or(skipText(s.defaultSkip()), "(nothing)"))
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /add", func(w http.ResponseWriter, r *http.Request) {
		address := strings.TrimSpace(r.FormValue("address"))
		fields := strings.Fields(address)
		if len(fields) > 1 {
			s.show(w, http.StatusBadRequest, "Enter one address without spaces.", address)
			return
		}
		if len(fields) == 1 {
			fields = append(fields, options(r)...)
		}
		p, err := s.addProject(fields)
		var unknown unknownSite
		if errors.As(err, &unknown) { // a public site needs no more than its address
			var name string
			if name, err = s.addSite(r.Context(), unknown.web, ""); err == nil {
				log.Printf("site %s added on the web page", name)
				p, err = s.addProject(fields)
			}
		}
		if err != nil {
			s.show(w, http.StatusBadRequest, "Not added: "+err.Error(), address)
			return
		}
		log.Printf("%s: added on the web page", p.name())
		s.request(p.key())
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /remove", func(w http.ResponseWriter, r *http.Request) {
		name := r.FormValue("name")
		if err := s.removeProject(name); err != nil {
			s.show(w, http.StatusBadRequest, "Not removed: "+err.Error(), "")
			return
		}
		log.Printf("%q: removed on the web page, its backup stays", name)
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /delete", func(w http.ResponseWriter, r *http.Request) {
		name := r.FormValue("name")
		if err := s.deleteBackup(name); err != nil {
			s.show(w, http.StatusBadRequest, "Not deleted: "+err.Error(), "")
			return
		}
		log.Printf("%q: saved files deleted on the web page", name)
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /storage", func(w http.ResponseWriter, r *http.Request) {
		if err := s.setData(strings.TrimSpace(r.FormValue("folder"))); err != nil {
			s.show(w, http.StatusBadRequest, "Storage folder not changed: "+err.Error(), "")
			return
		}
		log.Printf("storage folder is now %s", s.dataDir())
		s.request("")
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /site", func(w http.ResponseWriter, r *http.Request) {
		name, err := s.addSite(r.Context(), strings.TrimSpace(r.FormValue("address")), strings.TrimSpace(r.FormValue("token")))
		if err != nil {
			s.show(w, http.StatusBadRequest, "Site not saved: "+err.Error(), "")
			return
		}
		log.Printf("site %s saved on the web page", name)
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /site/remove", func(w http.ResponseWriter, r *http.Request) {
		name := r.FormValue("name")
		if err := s.removeSite(name); err != nil {
			s.show(w, http.StatusBadRequest, "Site not removed: "+err.Error(), "")
			return
		}
		log.Printf("site %q removed on the web page", name)
		http.Redirect(w, r, "../", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /health", func(w http.ResponseWriter, r *http.Request) {
		log.Print("health check of all backups asked for on the web page")
		s.askHealth()
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /check", func(w http.ResponseWriter, r *http.Request) {
		s.request("")
		http.Redirect(w, r, "./", http.StatusSeeOther)
	})
	return s.guard(mux)
}

// guard asks for the password and refuses forms sent from other web sites.
func (s *settings) guard(next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(s.password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if s.password != "" {
			_, pass, _ := r.BasicAuth()
			got := sha256.Sum256([]byte(pass))
			if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				h.Set("WWW-Authenticate", `Basic realm="repokeep", charset="UTF-8"`)
				http.Error(w, "password needed (any user name)", http.StatusUnauthorized)
				return
			}
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			if o := r.Header.Get("Origin"); o != "" {
				if u, err := url.Parse(o); err != nil || u.Host != r.Host {
					http.Error(w, "refused: sent from another web site (a proxy must pass on the Host header)", http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// serve runs the web page until ctx ends.
func (s *settings) serve(ctx context.Context) {
	srv := &http.Server{Addr: s.listen, Handler: s.handler(), ReadTimeout: 30 * time.Second, WriteTimeout: time.Minute}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	log.Printf("web page on %s", s.listen)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("web page: %v", err)
	}
}
