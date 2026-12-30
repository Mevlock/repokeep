package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// site is a server added on the web page. The token is stored as it is, so
// settings.json is readable for its owner only.
type site struct {
	Web   string `json:"web"`  // https://git.example.com, or http://192.168.0.5:3000
	Kind  string `json:"kind"` // github, gitlab or forgejo
	Token string `json:"token,omitempty"`
}

var kindNames = map[kind]string{github: "github", gitlab: "gitlab", forgejo: "forgejo"}

func newHost(k kind, web, token string) *host {
	api := map[kind]string{github: "https://api.github.com", gitlab: web + "/api/v4", forgejo: web + "/api/v1"}[k]
	return &host{kind: k, web: web, api: api, token: token}
}

func (e site) host() (string, *host, error) {
	u, err := url.Parse(e.Web)
	if err != nil || u.Host == "" {
		return "", nil, fmt.Errorf("site %q: not a valid address", e.Web)
	}
	for k, name := range kindNames {
		if name == e.Kind {
			return strings.ToLower(u.Host), newHost(k, e.Web, e.Token), nil
		}
	}
	return "", nil, fmt.Errorf("site %s: unknown kind %q", e.Web, e.Kind)
}

// useSites puts the sites from the web page on top of the ones that are always there.
func (s *settings) useSites(sites []site) error {
	hosts := map[string]*host{}
	for name, h := range s.fixed {
		hosts[name] = h
	}
	for _, e := range sites {
		name, h, err := e.host()
		if err != nil {
			return err
		}
		hosts[name] = h
	}
	s.mu.Lock()
	s.hosts = hosts // a new map, readers of the old one are not disturbed
	s.mu.Unlock()
	return nil
}

func (s *settings) allHosts() map[string]*host {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hosts
}

// webAddress is where a project, or an owner, can be seen.
func (s *settings) webAddress(name string) string {
	hostName, path, _ := strings.Cut(name, "/")
	if h := s.allHosts()[strings.ToLower(hostName)]; h != nil {
		return h.web + "/" + path
	}
	return "https://" + name
}

// addSite adds a server, or changes the token of one. It asks the server what it is.
func (s *settings) addSite(ctx context.Context, address, token string) (string, error) {
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("enter an address such as https://git.example.com or http://192.168.0.5:3000")
	}
	if u.User != nil {
		return "", errors.New("put the token in its own field, not in the address")
	}
	if strings.Trim(u.Path, "/") != "" {
		return "", errors.New("enter only the address of the site, without a project or folder")
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", errors.New("the token has characters that cannot be right")
	}
	name := strings.ToLower(u.Host)
	web := u.Scheme + "://" + name
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var h *host
	if known := s.fixed[name]; known != nil {
		h = newHost(known.kind, known.web, token)
	} else if h, err = findKind(ctx, web, token); err != nil {
		return "", err
	}
	if token != "" {
		if err := h.checkToken(ctx); err != nil {
			return "", err
		}
	}
	return name, s.saveOwn(func(own *saved) {
		own.Sites = append(withoutSite(own.Sites, name), site{Web: h.web, Kind: kindNames[h.kind], Token: token})
	})
}

func withoutSite(sites []site, name string) []site {
	var out []site
	for _, e := range sites {
		if n, _, err := e.host(); err != nil || n != name {
			out = append(out, e)
		}
	}
	return out
}

// removeSite forgets a server, or only the token of one that is always there.
func (s *settings) removeSite(name string) error {
	if s.fixed[name] == nil {
		text, err := s.readList()
		if err != nil {
			return err
		}
		entries, _ := s.parseList(strings.NewReader(text))
		for _, e := range entries {
			if e.hostName == name && !e.exclude {
				return fmt.Errorf("%s is still tracked, remove it first", e.name())
			}
		}
		states, err := readStates(s.dataDir())
		if err != nil {
			return err
		}
		for _, st := range states {
			if strings.HasPrefix(strings.ToLower(st.Name), name+"/") {
				return fmt.Errorf("there are still saved files of %s, delete them first", st.Name)
			}
		}
	}
	return s.saveOwn(func(own *saved) { own.Sites = withoutSite(own.Sites, name) })
}

// findKind asks a server whether it is Forgejo (or Gitea) or GitLab.
func findKind(ctx context.Context, web, token string) (*host, error) {
	h := newHost(forgejo, web, token)
	resp, err := h.get(ctx, h.api+"/version", "application/json")
	if err == nil {
		var v struct {
			Version string `json:"version"`
		}
		err := json.NewDecoder(resp.Body).Decode(&v)
		resp.Body.Close()
		if err == nil && v.Version != "" {
			return h, nil
		}
	}
	var ue *url.Error
	if errors.As(err, &ue) { // no answer at all, so a second question is useless
		hint := ""
		if strings.HasPrefix(web, "https:") {
			hint = " (if the site has no https, start the address with http://)"
		}
		return nil, fmt.Errorf("cannot reach %s: %w%s", web, ue.Err, hint)
	}
	h = newHost(gitlab, web, token)
	if _, err := getPage[json.RawMessage](ctx, h, h.api+"/projects?per_page=1"); err == nil {
		return h, nil
	}
	return nil, fmt.Errorf("%s does not answer like a Forgejo, Gitea or GitLab site; if it asks everyone to sign in, add a token", web)
}

func (h *host) checkToken(ctx context.Context) error {
	resp, err := h.get(ctx, h.api+"/user", "application/json")
	if err == nil {
		resp.Body.Close()
		return nil
	}
	var se statusError
	if errors.As(err, &se) && se.code == http.StatusForbidden {
		return nil // a good token that may not read the user, which is not needed
	}
	if errors.As(err, &se) && se.code == http.StatusUnauthorized {
		return errors.New("the site refuses this token")
	}
	return fmt.Errorf("cannot check the token: %w", err)
}

type siteRow struct {
	Name, Web, Kind string
	Token, Added    bool
}

func (s *settings) siteRows() []siteRow {
	added := map[string]bool{}
	s.mu.Lock()
	for _, e := range s.own.Sites {
		if n, _, err := e.host(); err == nil {
			added[n] = true
		}
	}
	s.mu.Unlock()
	var out []siteRow
	for name, h := range s.allHosts() {
		kind := map[kind]string{github: "GitHub", gitlab: "GitLab", forgejo: "Forgejo / Gitea"}[h.kind]
		out = append(out, siteRow{name, h.web, kind, h.token != "", added[name]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
