package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"strconv"
	"strings"
	"time"
)

type kind int

const (
	github kind = iota
	gitlab
	forgejo // Gitea too, they share their API
)

// host is one server.
type host struct {
	kind  kind
	web   string // https://github.com
	api   string // https://api.github.com
	token string
}

const stall = 2 * time.Minute

// limitError says that the server wants no more requests until a certain time.
type limitError struct{ until time.Time }

func (e limitError) Error() string {
	return "request limit reached until " + e.until.Local().Format("15:04") + ", a token raises the limit"
}

// limitEnd reads when the limit is over, and falls back to an hour from now.
func limitEnd(h http.Header) time.Time {
	now := time.Now()
	until := now.Add(time.Hour)
	if n, err := strconv.Atoi(h.Get("Retry-After")); err == nil && n > 0 {
		until = now.Add(time.Duration(n) * time.Second)
	} else {
		for _, name := range []string{"X-RateLimit-Reset", "RateLimit-Reset"} {
			if n, err := strconv.ParseInt(h.Get(name), 10, 64); err == nil && n > 0 {
				until = time.Unix(n, 0)
				break
			}
		}
	}
	if until.Before(now) || until.After(now.Add(24*time.Hour)) {
		until = now.Add(time.Hour)
	}
	return until.Add(30 * time.Second) // clocks differ a little
}

var errNotFound = errors.New("not found (deleted, renamed, or private without a token that can read it)")

var client = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ForceAttemptHTTP2:     true,
	TLSHandshakeTimeout:   20 * time.Second,
	ResponseHeaderTimeout: time.Minute,
	IdleConnTimeout:       time.Minute,
}}

// get opens an address. The token is added only for this host's own server.
func (h *host) get(ctx context.Context, address, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "https" && req.URL.Scheme != "http" {
		return nil, fmt.Errorf("cannot download from a %q address", req.URL.Scheme)
	}
	req.Header.Set("User-Agent", "repokeep")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	// Go drops the Authorization header by itself when a redirect leaves this host.
	if api, err := url.Parse(h.api); err == nil && h.token != "" && req.URL.Host == api.Host && req.URL.Scheme == api.Scheme {
		scheme := "Bearer "
		if h.kind == forgejo {
			scheme = "token "
		}
		req.Header.Set("Authorization", scheme+h.token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.Header.Get("X-RateLimit-Remaining") == "0" {
		return nil, limitError{limitEnd(resp.Header)}
	}
	return nil, statusError{resp.StatusCode, resp.Status}
}

type statusError struct {
	code int
	text string
}

func (e statusError) Error() string { return "server answered " + e.text }

// getPages reads a paged list, until enough says so (nil = all of it).
func getPages[T any](ctx context.Context, h *host, path string, enough func([]T) bool) ([]T, error) {
	size, param := 100, "per_page"
	if h.kind == forgejo {
		size, param = 50, "limit"
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []T
	for page := 1; ; page++ {
		items, err := getPage[T](ctx, h, fmt.Sprintf("%s%s%s%s=%d&page=%d", h.api, path, sep, param, size, page))
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		// A Forgejo server can be set to smaller pages, so there only an empty page is the end.
		end := len(items) < size
		if h.kind == forgejo {
			end = len(items) == 0
		}
		if end || (enough != nil && enough(all)) {
			return all, nil
		}
	}
}

func getPage[T any](ctx context.Context, h *host, address string) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, stall)
	defer cancel()
	resp, err := h.get(ctx, address, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var items []T
	err = json.NewDecoder(resp.Body).Decode(&items)
	return items, err
}

// listProjects returns every project of a user, organisation or group.
func (h *host) listProjects(ctx context.Context, owner string, noForks bool) ([]string, error) {
	type item struct {
		FullName string          `json:"full_name"`           // GitHub
		Fork     bool            `json:"fork"`                // GitHub
		Path     string          `json:"path_with_namespace"` // GitLab
		Parent   json.RawMessage `json:"forked_from_project"` // GitLab
	}
	var tries []string
	if h.kind != gitlab {
		tries = []string{"/orgs/" + url.PathEscape(owner) + "/repos", "/users/" + url.PathEscape(owner) + "/repos"}
	} else {
		tries = []string{"/groups/" + url.PathEscape(owner) + "/projects?include_subgroups=true", "/users/" + url.PathEscape(owner) + "/projects"}
	}
	var items []item
	err := errNotFound
	for _, path := range tries {
		if items, err = getPages[item](ctx, h, path, nil); !errors.Is(err, errNotFound) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	// The public list leaves out private projects. A token shows those of its own user.
	if h.kind == github && h.token != "" {
		mine, err := getPages[item](ctx, h, "/user/repos?affiliation=owner", nil)
		if err != nil {
			return nil, fmt.Errorf("own projects: %w", err)
		}
		for _, it := range mine {
			if o, _, _ := strings.Cut(it.FullName, "/"); strings.EqualFold(o, owner) {
				items = append(items, it)
			}
		}
	}
	var paths []string
	for _, it := range items {
		fork := it.Fork || (len(it.Parent) > 0 && string(it.Parent) != "null")
		path := it.FullName + it.Path
		if (noForks && fork) || !safePath(path) {
			continue
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// asset is one downloadable file of a release.
type asset struct {
	id, name, url, accept string
	size                  int64  // -1 = not known
	sha256                string // empty = not known
}

type release struct {
	tag     string
	nightly bool
	assets  []asset
	raw     json.RawMessage
}

func (h *host) listReleases(ctx context.Context, path string, want int) ([]release, error) {
	address := "/repos/" + path + "/releases"
	if h.kind == gitlab {
		address = "/projects/" + url.PathEscape(path) + "/releases"
	}
	parse := func(raws []json.RawMessage) ([]release, error) {
		var out []release
		for _, raw := range raws {
			r, draft, err := h.parseRelease(raw)
			if err != nil {
				return nil, err
			}
			if !draft {
				out = append(out, r)
			}
		}
		return out, nil
	}
	raws, err := getPages(ctx, h, address, func(raws []json.RawMessage) bool {
		if want < 0 {
			return false
		}
		// A project can have a nightly for each day, so look further, but not without end.
		all, err := parse(raws)
		return err != nil || len(raws) >= 500 || countFull(all) >= want
	})
	if err != nil {
		return nil, err
	}
	all, err := parse(raws)
	if err != nil || want < 0 {
		return all, err
	}
	return pickReleases(all, want), nil
}

// pickReleases takes the newest want full releases and the newest nightly.
func pickReleases(all []release, want int) []release {
	var out []release
	full, nightly := 0, 0
	for _, r := range all {
		n, most := &full, want
		if r.nightly {
			n, most = &nightly, 1
		}
		if *n < most {
			*n++
			out = append(out, r)
		}
	}
	return out
}

func countFull(all []release) int {
	n := 0
	for _, r := range all {
		if !r.nightly {
			n++
		}
	}
	return n
}

// Automatic builds have no mark of their own, only names that are in common use.
// Betas and release candidates are not among them.
var (
	nightlyTag  = regexp.MustCompile(`(?i)(^|[^a-z])(nightly|nightlies|continuous|canary|snapshot|daily|rolling|unstable|edge|dev|autobuild|tip)([^a-z]|$)`)
	nightlyName = regexp.MustCompile(`(?i)\bnightly\b`)
)

func isNightly(tag, name string, prerelease bool) bool {
	return nightlyTag.MatchString(tag) || nightlyName.MatchString(name) || (prerelease && strings.EqualFold(tag, "latest"))
}

// parseRelease reads one release as the server describes it.
func (h *host) parseRelease(raw json.RawMessage) (r release, draft bool, err error) {
	r.raw = raw
	if h.kind != gitlab {
		var g struct {
			Tag    string `json:"tag_name"`
			Draft  bool   `json:"draft"`
			Assets []struct {
				ID     int64  `json:"id"`
				Name   string `json:"name"`
				URL    string `json:"url"`
				Public string `json:"browser_download_url"`
				Size   int64  `json:"size"`
				State  string `json:"state"`
				Digest string `json:"digest"`
				Type   string `json:"type"` // Forgejo: "external" is a link to elsewhere
			} `json:"assets"`
		}
		if err := json.Unmarshal(raw, &g); err != nil {
			return r, false, err
		}
		if g.Draft {
			return r, true, nil
		}
		r.tag = g.Tag
		for _, a := range g.Assets {
			if h.kind == github && a.State != "uploaded" {
				continue // still being uploaded, the next round gets it
			}
			sum, _ := strings.CutPrefix(a.Digest, "sha256:")
			if sum == a.Digest {
				sum = ""
			}
			// Private files need the API address and a token. Without a token use the
			// public address, which does not count towards the 60 requests an hour.
			from := a.URL
			if h.token == "" && a.Public != "" {
				from = a.Public
			}
			if h.kind == forgejo {
				from = a.Public
				// Home servers often do not know their own address, but the path is right.
				if u, err := url.Parse(from); err == nil && a.Type != "external" {
					from = h.web + u.RequestURI()
				}
				if a.Type == "external" {
					a.Size = -1 // the server does not know it
				}
			}
			r.assets = append(r.assets, asset{strconv.FormatInt(a.ID, 10), a.Name, from, "application/octet-stream", a.Size, sum})
		}
	} else {
		var g struct {
			Tag    string `json:"tag_name"`
			Assets struct {
				Links []struct {
					ID     int64  `json:"id"`
					Name   string `json:"name"`
					URL    string `json:"url"`
					Direct string `json:"direct_asset_url"`
				} `json:"links"`
			} `json:"assets"`
		}
		if err := json.Unmarshal(raw, &g); err != nil {
			return r, false, err
		}
		r.tag = g.Tag
		for _, a := range g.Assets.Links {
			from := a.URL
			if from == "" {
				from = a.Direct
			}
			// The address is part of the id: a link can be edited in place.
			r.assets = append(r.assets, asset{strconv.FormatInt(a.ID, 10) + " " + from, a.Name, from, "", -1, ""})
		}
	}
	var about struct {
		Name       string `json:"name"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(raw, &about); err != nil {
		return r, false, err
	}
	r.nightly = isNightly(r.tag, about.Name, about.Prerelease)
	return r, false, nil
}

// syncReleases saves the notes and files of the newest releases. Releases that
// were saved before stay, also when they are deleted on the other side.
func (s *settings) syncReleases(ctx context.Context, p project, dir string) (changes []string, latest string, err error) {
	var list []release
	if p.listed != nil {
		list = *p.listed
	} else if list, err = p.host.listReleases(ctx, p.path, p.releases); err != nil {
		return nil, "", err
	}
	var errs []error
	project := filepath.Dir(dir)
	gone, err := readUnwanted(project)
	if err != nil {
		return nil, "", fmt.Errorf("list of deleted releases: %w", err)
	}
	latestNightly := false
	newest := "" // folder of the newest nightly, once it is complete
	for i, r := range list {
		if latest == "" || (latestNightly && !r.nightly) {
			latest, latestNightly = r.tag, r.nightly // a full release is the better one to show
		}
		if build, ok := gone[fileName(r.tag)]; ok {
			if build == r.build() {
				log.Printf("%s: release %s (%d of %d): skipped, you deleted it", p.name(), r.tag, i+1, len(list))
				continue
			}
			// A new nightly under the old name.
			if err := changeUnwanted(project, func(u unwanted) { delete(u, fileName(r.tag)) }); err != nil {
				return changes, latest, err
			}
		}
		rdir := filepath.Join(dir, fileName(r.tag))
		files := filepath.Join(rdir, "files")
		if err := os.MkdirAll(files, 0o755); err != nil {
			return changes, latest, err
		}
		doneFile := filepath.Join(rdir, "downloaded.json")
		done := map[string]string{} // file name -> asset id
		if err := readJSON(doneFile, &done); err != nil && !errors.Is(err, fs.ErrNotExist) {
			done = map[string]string{} // damaged: download again
		}
		_, statErr := os.Stat(filepath.Join(rdir, "release.json"))
		isNew := errors.Is(statErr, fs.ErrNotExist)

		have := func(a asset) bool {
			name := fileName(a.name)
			_, err := os.Stat(filepath.Join(files, name))
			return err == nil && done[name] == a.id
		}
		// refused is true for a file that the user deleted. In a nightly that counts for
		// one build only, because the next one brings a new file under the same name.
		refused := func(a asset) bool {
			build, ok := gone[unwantedKey(rdir, fileName(a.name))]
			return ok && build == r.fileBuild(a)
		}
		missing, deleted, skipped, bytes := 0, 0, 0, int64(0)
		for _, a := range r.assets {
			if refused(a) {
				deleted++
			} else if have(a) {
				continue
			} else if p.skips(a.name) {
				skipped++
			} else {
				missing++
				bytes += max(a.size, 0)
			}
		}
		about := fmt.Sprintf("release %s (%d of %d)", r.tag, i+1, len(list))
		rest := ""
		if deleted > 0 {
			rest += fmt.Sprintf(", %d more deleted by you", deleted)
		}
		if skipped > 0 {
			rest += fmt.Sprintf(", %d more skipped by name", skipped)
		}
		if missing > 0 {
			total := ""
			if bytes > 0 {
				total = ", " + size(bytes)
			}
			log.Printf("%s: %s: %d of %d files to download%s%s", p.name(), about, missing, len(r.assets), total, rest)
		} else {
			log.Printf("%s: %s: complete, %d files%s", p.name(), about, len(r.assets)-deleted-skipped, rest)
		}

		changed := 0
		for _, a := range r.assets {
			name := fileName(a.name)
			target := filepath.Join(files, name)
			if refused(a) || have(a) || p.skips(a.name) {
				continue
			}
			// GitLab does not tell sizes, so remember which files turned out too big.
			tooBig := fmt.Sprintf("over %d bytes: %s", s.maxAsset, a.id)
			if s.maxAsset > 0 && (a.size > s.maxAsset || done[name] == tooBig) {
				log.Printf("%s: skipped %s: %v", p.name(), a.name, errTooBig)
				continue
			}
			if err := s.download(ctx, p.host, a, target, p.name()+": "+about+": "+a.name); errors.Is(err, errTooBig) {
				log.Printf("%s: skipped %s of %s: %v", p.name(), a.name, r.tag, err)
				done[name] = tooBig
				if err := writeJSON(doneFile, done); err != nil {
					return changes, latest, err
				}
				continue
			} else if err != nil {
				log.Printf("%s: failed %s: %v", p.name(), a.name, err)
				errs = append(errs, fmt.Errorf("%s, file %s: %w", r.tag, a.name, err))
				if ctx.Err() != nil {
					return changes, latest, errors.Join(errs...)
				}
				continue
			}
			done[name] = a.id
			changed++
			if err := writeJSON(doneFile, done); err != nil {
				return changes, latest, err
			}
			if key := unwantedKey(rdir, name); gone[key] != "" { // deleted in an older nightly
				if err := changeUnwanted(project, func(u unwanted) { delete(u, key) }); err != nil {
					return changes, latest, err
				}
			}
		}
		edited, err := keepNotes(rdir, r)
		if err != nil {
			return changes, latest, fmt.Errorf("%s: keeping the old notes: %w", r.tag, err)
		}
		if err := writeJSON(filepath.Join(rdir, "release.json"), r.raw); err != nil {
			return changes, latest, err
		}
		if r.nightly {
			newest = rdir
			for _, a := range r.assets {
				if !have(a) && !refused(a) && !p.skips(a.name) {
					newest = "" // not complete, so the older one is still needed
				}
			}
			if skipped > 0 && deleted+skipped == len(r.assets) {
				newest = "" // nothing of it is saved, so it cannot replace the older one
			}
		}
		if isNew {
			changes = append(changes, "new release "+r.tag)
		} else if changed > 0 {
			changes = append(changes, fmt.Sprintf("release %s: %d new files", r.tag, changed))
		}
		if edited {
			changes = append(changes, "release "+r.tag+": notes edited, old ones kept")
		}
	}
	if newest != "" && p.releases > 0 && len(errs) == 0 {
		if err := dropOldNightlies(p, dir, newest); err != nil {
			errs = append(errs, fmt.Errorf("deleting old nightlies: %w", err))
		}
	}
	// An empty answer is no reason to delete anything.
	if len(list) > 0 && len(errs) == 0 && s.mustTrim(p) {
		keep := map[string]bool{}
		for _, r := range list {
			keep[fileName(r.tag)] = true
		}
		c, err := s.trimReleases(p, dir, keep)
		return append(changes, c...), latest, err
	}
	return changes, latest, errors.Join(errs...)
}

// dropOldNightlies keeps only the newest nightly: older ones go, and so do the
// files that it replaced. Full releases are never touched.
func dropOldNightlies(p project, dir, newest string) error {
	files, err := os.ReadDir(filepath.Join(newest, "files"))
	if err != nil {
		return err
	}
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".previous") {
			if err := os.Remove(filepath.Join(newest, "files", f.Name())); err != nil {
				return err
			}
		}
	}
	items, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, it := range items {
		old := filepath.Join(dir, it.Name())
		if !it.IsDir() || old == newest {
			continue
		}
		var raw json.RawMessage
		if readJSON(filepath.Join(old, "release.json"), &raw) != nil {
			continue // not known what it is, so it stays
		}
		if r, _, err := p.host.parseRelease(raw); err != nil || !r.nightly {
			continue
		}
		if err := os.RemoveAll(old); err != nil {
			return err
		}
		if err := forgetFiles(filepath.Dir(dir), it.Name()); err != nil {
			return err
		}
		log.Printf("%s: older nightly %s deleted", p.name(), realName(it.Name()))
	}
	return nil
}

var errTooBig = errors.New("larger than MAX_ASSET_MB")

// download gets a file completely and checks it before it takes its final name.
// If the file was there before in another version, that one stays as <name>.previous.
func (s *settings) download(ctx context.Context, h *host, a asset, target, what string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := h.get(ctx, a.url, a.accept)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	defer s.setProgress(nil)
	if strings.HasSuffix(resp.Request.URL.Path, "/users/sign_in") {
		return errors.New("the server wants a login for this file")
	}

	part := target + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	defer os.Remove(part) // does nothing after the rename
	defer f.Close()

	total, start := a.size, time.Now()
	if total < 0 {
		total = resp.ContentLength
	}
	var body io.Reader = &watched{resp.Body, time.AfterFunc(stall, cancel)}
	body = &counted{r: body, total: total, start: start, what: what, tell: s.setProgress}
	if s.maxAsset > 0 {
		body = io.LimitReader(body, s.maxAsset+1)
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), body)
	if err != nil {
		return err
	}
	if s.maxAsset > 0 && n > s.maxAsset {
		return errTooBig
	}
	if a.size >= 0 && n != a.size {
		return fmt.Errorf("got %d bytes instead of %d", n, a.size)
	}
	if a.sha256 != "" && !strings.EqualFold(a.sha256, hex.EncodeToString(sum.Sum(nil))) {
		return errors.New("checksum does not match")
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	moved := os.Rename(target, target+".previous")
	if moved != nil && !errors.Is(moved, fs.ErrNotExist) {
		return moved
	}
	if err := os.Rename(part, target); err != nil {
		return err
	}
	if err := noteSum(filepath.Dir(filepath.Dir(target)), filepath.Base(target), hex.EncodeToString(sum.Sum(nil)), moved == nil); err != nil {
		return err
	}
	took := time.Since(start)
	checked := ""
	if a.sha256 != "" {
		checked = ", checksum ok"
	}
	log.Printf("%s: downloaded, %s in %s (%s)%s", what, size(n), took.Round(100*time.Millisecond), speed(n, took), checked)
	return nil
}

// watched cancels a download that has stopped moving. There is no limit on the total time.
type watched struct {
	r io.Reader
	t *time.Timer
}

func (w *watched) Read(b []byte) (int, error) {
	n, err := w.r.Read(b)
	if err != nil {
		w.t.Stop()
	} else {
		w.t.Reset(stall)
	}
	return n, err
}

// fileName turns a tag or file name into one safe path part, different for each name.
func fileName(s string) string {
	s = strings.ReplaceAll(url.PathEscape(s), ":", "%3A")
	s = strings.ReplaceAll(s, "%20", " ")
	if strings.Trim(s, ".") == "" {
		s = "_" + s
	}
	return s
}
