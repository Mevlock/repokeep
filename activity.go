package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// logKeep holds the newest log lines for the web page.
type logKeep struct {
	mu    sync.Mutex
	lines []string
	last  int // number of the newest line, counted from the start
}

const logLines = 1000

var recent logKeep

// Write takes over one log entry. The log package calls it once per entry.
func (k *logKeep) Write(b []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.lines = append(k.lines, strings.TrimRight(string(b), "\n"))
	if over := len(k.lines) - logLines; over > 0 {
		k.lines = append([]string(nil), k.lines[over:]...)
	}
	k.last++
	return len(b), nil
}

// since returns the lines after number n.
func (k *logKeep) since(n int) ([]string, int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if n < 0 || n > k.last { // from before a restart
		n = 0
	}
	count := min(k.last-n, len(k.lines))
	return append([]string{}, k.lines[len(k.lines)-count:]...), k.last
}

// progress is the transfer that is going on now.
type progress struct {
	What    string `json:"what"`
	Detail  string `json:"detail"`
	Percent int    `json:"percent"` // -1 = not known
}

func (s *settings) setProgress(p *progress) {
	s.mu.Lock()
	s.moving = p
	if p != nil {
		s.used.old.Store(true)
	}
	s.updating = s.updating || p != nil // only new things are transferred
	s.mu.Unlock()
}

// isUpdating tells whether something new is coming in for a project right now.
func (s *settings) isUpdating(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updating && strings.EqualFold(s.current, name)
}

// setChecking shows what a health check reads. That brings in nothing new.
func (s *settings) setChecking(p *progress) {
	s.mu.Lock()
	s.moving = p
	s.mu.Unlock()
}

// counted reports how far a download is, a few times a second.
type counted struct {
	r           io.Reader
	n, total    int64
	start, told time.Time
	what        string
	tell        func(*progress)
}

func (c *counted) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	if now := time.Now(); now.Sub(c.told) > 300*time.Millisecond {
		c.told = now
		p := &progress{What: c.what, Percent: -1, Detail: size(c.n)}
		if c.total > 0 {
			p.Percent = int(min(100, c.n*100/c.total))
			p.Detail += " of " + size(c.total)
		}
		p.Detail += ", " + speed(c.n, now.Sub(c.start))
		c.tell(p)
	}
	return n, err
}

func size(n int64) string {
	switch {
	case n >= 1<<40:
		return fmt.Sprintf("%.2f TB", float64(n)/(1<<40))
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
}

func speed(n int64, d time.Duration) string {
	return size(int64(float64(n)/max(d.Seconds(), 0.001))) + "/s"
}

type gitProgressKey struct{}

// withGitProgress lets git commands below ctx tell how far they are.
func withGitProgress(ctx context.Context, tell func(text string, percent int)) context.Context {
	return context.WithValue(ctx, gitProgressKey{}, tell)
}

// gitErrors collects what git says, and hands on its progress lines instead of keeping them.
type gitErrors struct {
	kept bytes.Buffer
	part []byte
	tell func(text string, percent int)
}

var percentText = regexp.MustCompile(`(\d+)% \(`)

func (g *gitErrors) Write(b []byte) (int, error) {
	g.part = append(g.part, b...)
	for {
		i := bytes.IndexAny(g.part, "\r\n")
		if i < 0 {
			return len(b), nil
		}
		g.line(string(g.part[:i]))
		g.part = g.part[i+1:]
	}
}

func (g *gitErrors) line(l string) {
	if m := percentText.FindStringSubmatch(l); m != nil {
		if g.tell != nil {
			n, _ := strconv.Atoi(m[1])
			g.tell(strings.TrimSpace(strings.TrimPrefix(l, "remote: ")), n)
		}
	} else if l = strings.TrimSpace(l); l != "" {
		g.kept.WriteString(l + "\n")
	}
}

func (g *gitErrors) String() string {
	return g.kept.String() + string(g.part)
}

func (s *settings) serveActivity(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.FormValue("after"))
	var out struct {
		Last     int       `json:"last"`
		Lines    []string  `json:"lines"`
		Working  string    `json:"working"`
		Updating bool      `json:"updating"`
		Now      *progress `json:"now"`
	}
	out.Lines, out.Last = recent.since(n)
	s.mu.Lock()
	out.Working, out.Updating, out.Now = s.current, s.updating, s.moving
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
