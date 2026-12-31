// repokeep keeps backups of GitHub, GitLab and Forgejo projects: code, releases, wikis.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const usage = `repokeep - backs up GitHub, GitLab and Forgejo projects

  repokeep          show the web page and check the projects on schedule
  repokeep once     check all projects one time and stop
  repokeep status   show the state of every backup
`

type settings struct {
	list     string        // file with the projects to track
	data     string        // storage folder; use dataDir, the web page can change it
	interval time.Duration // default between checks; use defaultEvery
	releases int           // newest releases to fetch per project, -1 = all
	maxAsset int64         // bytes, 0 = no limit
	notify   string
	fixed    map[string]*host // sites that are always there
	listen   string           // address of the web page
	password string

	used        usedSpace
	ownMu       sync.Mutex // one change of the saved settings at a time
	mu          sync.Mutex
	own         saved            // what was set on the web page
	hosts       map[string]*host // all sites; use allHosts
	locked      map[string]bool  // storage folders this program holds
	current     string           // project being saved right now
	moving      *progress        // transfer going on right now
	updating    bool             // something new came in for the current project
	wanted      map[string]bool  // asked for on the web page; the key "" means all
	wake        chan struct{}
	lastRun     map[string]time.Time // when each line of the list was last checked
	healthAsked time.Time            // every backup not checked since then is due
	healthTried map[string]time.Time
	seen        map[string]seen  // by project key, see seen.go
	known       map[string]state // status.json of every backup in knownDir; use states
	knownDir    string
	trim        map[string]int // projects whose other saved releases must go, once this many are saved
}

// request asks for a check of one project or list line, or of all with "".
func (s *settings) request(key string) {
	s.mu.Lock()
	s.wanted[key] = true
	s.mu.Unlock()
	s.wakeUp()
}

func (s *settings) takeWanted() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.wanted
	s.wanted = map[string]bool{}
	return w
}

func (s *settings) working() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *settings) setWorking(name string) {
	s.mu.Lock()
	s.current, s.updating = name, false
	s.mu.Unlock()
}

func env(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func loadSettings() (*settings, error) {
	s := &settings{
		list:   env("REPOS_FILE", "/config/repos.txt"),
		data:   env("DATA_DIR", "/data"),
		notify: env("NOTIFY_URL", ""),

		listen:      env("LISTEN", ":8080"),
		password:    env("WEB_PASSWORD", ""),
		wanted:      map[string]bool{},
		locked:      map[string]bool{},
		wake:        make(chan struct{}, 1),
		trim:        map[string]int{},
		lastRun:     map[string]time.Time{},
		healthTried: map[string]time.Time{},
	}
	err := readJSON(s.savedFile(), &s.own)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", s.savedFile(), err)
	}
	if err := readJSON(s.seenFile(), &s.seen); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("%s: %v, so the next checks are full ones", s.seenFile(), err)
		}
		s.seen = nil
	}
	if s.seen == nil {
		s.seen = map[string]seen{}
	}
	if s.own.Data != "" {
		s.data = s.own.Data
	}
	if s.data, err = filepath.Abs(s.data); err != nil {
		return nil, err
	}
	every := env("INTERVAL", "6h")
	if s.own.Every != "" {
		every = s.own.Every
	}
	if s.interval, err = parseEvery(every); err != nil {
		return nil, fmt.Errorf("INTERVAL: %w", err)
	}
	if s.releases, err = parseReleases(env("RELEASES", "1")); err != nil {
		return nil, fmt.Errorf("RELEASES: %w", err)
	}
	mb, err := strconv.ParseInt(env("MAX_ASSET_MB", "0"), 10, 64)
	if err != nil || mb < 0 {
		return nil, errors.New("MAX_ASSET_MB must be a whole number, 0 for no limit")
	}
	s.maxAsset = mb << 20

	s.fixed = map[string]*host{
		"github.com":   newHost(github, "https://github.com", env("GITHUB_TOKEN", "")),
		"gitlab.com":   newHost(gitlab, "https://gitlab.com", env("GITLAB_TOKEN", "")),
		"codeberg.org": newHost(forgejo, "https://codeberg.org", env("CODEBERG_TOKEN", "")),
	}
	// Own servers have tokens of their own, so that no token goes to another site.
	for _, e := range []struct {
		name string
		kind kind
	}{{"GITLAB", gitlab}, {"FORGEJO", forgejo}} {
		h := strings.ToLower(env(e.name+"_HOST", ""))
		if h == "" {
			continue
		}
		if !strings.Contains(h, "://") {
			h = "https://" + h
		}
		name, own, err := site{Web: strings.TrimRight(h, "/"), Kind: kindNames[e.kind], Token: env(e.name+"_HOST_TOKEN", "")}.host()
		if err != nil {
			return nil, fmt.Errorf("%s_HOST: %w", e.name, err)
		}
		if s.fixed[name] == nil {
			s.fixed[name] = own
		}
	}
	if err := s.useSites(s.own.Sites); err != nil {
		return nil, fmt.Errorf("%s: %w", s.savedFile(), err)
	}
	return s, nil
}

func parseReleases(v string) (int, error) {
	if v == "all" {
		return -1, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%q must be a whole number or all", v)
	}
	return n, nil
}

func main() {
	log.SetFlags(log.Ldate | log.Ltime)
	log.SetOutput(io.MultiWriter(os.Stderr, &recent))
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	if len(os.Args) > 2 || (cmd != "" && cmd != "once" && cmd != "status") {
		fmt.Print(usage)
		if cmd == "help" || cmd == "-h" || cmd == "--help" {
			return
		}
		os.Exit(2)
	}
	s, err := loadSettings()
	if err != nil {
		log.Fatal(err)
	}
	if cmd == "status" {
		if err := s.printStatus(os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}

	if err := s.openData(s.data); err != nil {
		log.Fatalf("storage folder: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cmd == "once" {
		if !s.round(ctx, nil) {
			os.Exit(1)
		}
		return
	}

	now := make(chan os.Signal, 1)
	signal.Notify(now, syscall.SIGHUP)
	log.Printf("started, checking %s, storing in %s", everyText(s.interval), s.data)
	go s.serve(ctx)
	s.round(ctx, nil)
	for ctx.Err() == nil {
		only, wait := s.takeWanted(), time.Duration(0)
		if len(only) == 0 {
			only, wait = s.due(time.Now())
		}
		if only[""] {
			s.round(ctx, nil)
			continue
		}
		if len(only) > 0 {
			s.round(ctx, only)
			continue
		}
		// One backup at a time, so that new projects need not wait for all of them.
		if st, ok := s.healthDue(time.Now()); ok {
			if err := s.health(ctx, st); err != nil {
				log.Printf("ERROR %v", err)
			}
			continue
		}
		select {
		case <-ctx.Done():
		case <-now:
			log.Print("check requested")
			s.request("")
		case <-s.wake:
		case <-time.After(wait):
		}
	}
	log.Print("stopped")
}
