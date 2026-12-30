package main

import (
	"compress/zlib"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The health check reads everything that is saved and compares it with its
// checksums, to find files that went bad on the disk. Git knows the checksums of
// all code. Those of release files are kept in checksums.json beside them, from
// the moment of the download; for older files the first health check notes them.

const healthEvery = 30 * day

const damagedEnd = ".damaged" // a bad file gets this name, so that a good one can be fetched

func sumsFile(rdir string) string { return filepath.Join(rdir, "checksums.json") }

func readSums(rdir string) (map[string]string, error) {
	sums := map[string]string{}
	err := readJSON(sumsFile(rdir), &sums)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return sums, err
}

// noteSum keeps the checksum of a file that was just downloaded. replaced tells
// that the file before it is now <name>.previous.
func noteSum(rdir, name, sum string, replaced bool) error {
	sums, err := readSums(rdir)
	if err != nil {
		sums = map[string]string{} // damaged: the next health check fills it again
	}
	if replaced {
		delete(sums, name+".previous")
		if old := sums[name]; old != "" {
			sums[name+".previous"] = old
		}
	}
	sums[name] = sum
	return writeJSON(sumsFile(rdir), sums)
}

// dropSums forgets files that the user deleted.
func dropSums(rdir string, names []string) error {
	sums, err := readSums(rdir)
	if err != nil || len(sums) == 0 {
		return err
	}
	for _, n := range names {
		delete(sums, n)
	}
	return writeJSON(sumsFile(rdir), sums)
}

// askHealth makes every backup due for a health check now.
func (s *settings) askHealth() {
	s.mu.Lock()
	s.healthAsked = time.Now().UTC().Truncate(time.Second)
	s.healthRest = time.Time{}
	s.mu.Unlock()
	s.wakeUp()
}

// healthDue finds a backup whose health check is due. Backups that are no longer
// tracked count too.
// It looks at the disk only when something can have changed: this runs every minute,
// and the disks of a NAS must be able to sleep in between.
func (s *settings) healthDue(now time.Time) (st state, due bool) {
	s.mu.Lock()
	rest := s.healthRest
	s.mu.Unlock()
	if now.Before(rest) {
		return state{}, false
	}
	defer func() {
		if !due {
			s.restHealth(now.Add(day))
		}
	}()
	states, err := readStates(s.dataDir())
	if err != nil {
		log.Printf("ERROR health check: %v", err)
		return state{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range states {
		tried := s.healthTried[st.Name]
		if st.LastCheck.IsZero() {
			continue
		}
		asked := s.healthAsked.After(st.HealthCheck) && s.healthAsked.After(tried)
		old := now.Sub(st.HealthCheck) >= healthEvery && now.Sub(tried) >= time.Hour
		// After a regular check a damaged file may be back.
		again := st.HealthProblem != "" && st.LastCheck.After(st.HealthCheck) && st.LastCheck.After(tried)
		if asked || old || again {
			return st, true
		}
	}
	return state{}, false
}

// restHealth sets when healthDue looks at the disk again; the zero time means at once.
func (s *settings) restHealth(until time.Time) {
	s.mu.Lock()
	s.healthRest = until
	s.mu.Unlock()
}

// health checks one backup and saves the result in its status.json.
func (s *settings) health(ctx context.Context, st state) error {
	s.mu.Lock()
	s.healthTried[st.Name] = time.Now().UTC().Truncate(time.Second)
	s.mu.Unlock()
	hostName, path, _ := strings.Cut(st.Name, "/")
	if hostName == "" || !safePath(path) {
		return fmt.Errorf("%s: health check: not a project name", st.Name)
	}
	p := project{host: s.allHosts()[hostName], hostName: hostName, path: path}
	dir := p.dir(s.dataDir())
	s.setWorking(p.name())
	defer s.setWorking("")
	defer s.setChecking(nil)
	log.Printf("%s: health check", p.name())
	start := time.Now()

	c := &checkup{s: s, ctx: ctx, name: p.name() + ": health check"}
	for _, repo := range []string{"repo.git", "wiki.git"} {
		if _, err := os.Stat(filepath.Join(dir, repo)); err == nil {
			c.code(filepath.Join(dir, repo), strings.TrimSuffix(repo, ".git"))
		}
	}
	releases, err := os.ReadDir(filepath.Join(dir, "releases"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.bad("releases: %v", err)
	}
	for _, r := range releases {
		if r.IsDir() && ctx.Err() == nil {
			c.release(p.host, filepath.Join(dir, "releases", r.Name()))
		}
	}
	if ctx.Err() != nil {
		return nil // stopped halfway, so it says nothing
	}

	statusFile := filepath.Join(dir, "status.json")
	if err := readJSON(statusFile, &st); err != nil {
		return fmt.Errorf("%s: health check: %w", p.name(), err)
	}
	before := st.HealthProblem
	var sent error
	st.HealthCheck = time.Now().UTC().Truncate(time.Second)
	st.HealthProblem = strings.Join(c.problems, "\n")
	if err := writeJSON(statusFile, st); err != nil {
		return fmt.Errorf("%s: health check: %w", p.name(), err)
	}
	if len(c.problems) == 0 {
		log.Printf("%s: health check: all fine, %s read in %s", p.name(), size(c.read), time.Since(start).Round(100*time.Millisecond))
		if before != "" {
			sent = s.sendNews(ctx, []string{p.name() + ": health check fine again"})
		}
	} else {
		log.Printf("ERROR %s: health check: %s", p.name(), strings.Join(c.problems, "; "))
		if st.HealthProblem != before {
			sent = s.sendNews(ctx, []string{p.name() + ": DAMAGED FILES found: " + strings.Join(c.problems, "; ")})
		}
	}
	if sent != nil {
		log.Printf("ERROR notification: %v", sent)
	}
	if c.fetch {
		return s.checkSoon(p) // gets the damaged files again
	}
	return nil
}

// checkup collects what one health check finds.
type checkup struct {
	s        *settings
	ctx      context.Context
	name     string
	problems []string
	read     int64
	fetch    bool // a file can be fetched again
}

func (c *checkup) bad(format string, a ...any) {
	const most = 20
	if c.ctx.Err() != nil {
		return // stopped, nothing is wrong
	}
	if len(c.problems) < most {
		c.problems = append(c.problems, fmt.Sprintf(format, a...))
	} else if len(c.problems) == most {
		c.problems = append(c.problems, "and more")
	}
}

func (c *checkup) tell(what string, percent int) {
	c.s.setChecking(&progress{What: c.name, Detail: what, Percent: percent})
}

// sum reads a file and returns its checksum.
func (c *checkup) sum(path string, h hash.Hash, unpack bool) (string, error) {
	if err := c.ctx.Err(); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	var r io.Reader = &counted{r: stoppable{c.ctx, f}, total: fi.Size(), start: time.Now(), what: c.name,
		tell: func(p *progress) { p.Detail = realName(filepath.Base(path)) + ", " + p.Detail; c.s.setChecking(p) }}
	if unpack {
		z, err := zlib.NewReader(r)
		if err != nil {
			return "", err
		}
		defer z.Close()
		r = z
	}
	c.read += fi.Size()
	_, err = io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil)), err
}

type stoppable struct {
	ctx context.Context
	r   io.Reader
}

func (s stoppable) Read(b []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.r.Read(b)
}

// code checks a git folder. "git fsck" alone will not do: it also complains about
// harmless oddities in old commits, which are the same in the original.
func (c *checkup) code(dir, what string) {
	packs, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.idx"))
	for i, idx := range packs {
		c.tell(fmt.Sprintf("%s, pack %d of %d", what, i+1, len(packs)), i*100/len(packs))
		if fi, err := os.Stat(strings.TrimSuffix(idx, ".idx") + ".pack"); err == nil {
			c.read += fi.Size()
		}
		if _, err := git(c.ctx, nil, dir, "", "verify-pack", idx); err != nil {
			c.bad("%s: damaged: %v", what, err)
		}
	}
	// Single objects are named after their checksum.
	loose, _ := filepath.Glob(filepath.Join(dir, "objects", "[0-9a-f][0-9a-f]", "*"))
	for _, path := range loose {
		id := filepath.Base(filepath.Dir(path)) + filepath.Base(path)
		var h hash.Hash
		switch len(id) {
		case 40:
			h = sha1.New()
		case 64:
			h = sha256.New()
		default:
			continue // left over from a stop halfway
		}
		if got, err := c.sum(path, h, true); err != nil || got != id {
			c.bad("%s: damaged object %s", what, id)
		}
	}
	filepath.WalkDir(filepath.Join(dir, "lfs", "objects"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && len(d.Name()) == 64 {
			if got, err := c.sum(path, sha256.New(), false); err != nil || got != d.Name() {
				c.bad("%s: damaged large file %s", what, d.Name())
			}
		}
		return c.ctx.Err()
	})
	c.tell(what+", looking for missing parts", -1)
	if _, err := git(c.ctx, nil, dir, "", "fsck", "--connectivity-only", "--no-dangling", "--no-reflogs", "--no-progress"); err != nil {
		c.bad("%s: incomplete: %v", what, err)
	}
}

// release checks the files of one release. A damaged file is put aside.
func (c *checkup) release(h *host, rdir string) {
	tag := realName(filepath.Base(rdir))
	sums, err := readSums(rdir)
	if err != nil {
		c.bad("release %s: its checksums cannot be read and are made again: %v", tag, err)
		sums = map[string]string{}
	}
	done := map[string]string{}
	readJSON(filepath.Join(rdir, "downloaded.json"), &done)

	// Some sites tell the checksum too, which helps with files from before checksums.json.
	told := map[string]string{}
	var raw json.RawMessage
	if err := readJSON(filepath.Join(rdir, "release.json"), &raw); err == nil && h != nil {
		if r, _, err := h.parseRelease(raw); err == nil {
			for _, a := range r.assets {
				if name := fileName(a.name); a.sha256 != "" && done[name] == a.id {
					told[name] = strings.ToLower(a.sha256)
				}
			}
		}
	}

	files, err := os.ReadDir(filepath.Join(rdir, "files"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.bad("release %s: %v", tag, err)
		return
	}
	there := map[string]bool{}
	for _, f := range files {
		there[f.Name()] = true
	}
	changed, forget := false, false
	lost := func(name string) {
		delete(sums, name)
		delete(done, name)
		changed, forget, c.fetch = true, true, true
	}
	for _, f := range files {
		name := f.Name()
		if good, is := strings.CutSuffix(name, damagedEnd); is {
			if !there[good] {
				c.bad("release %s: %s is damaged, and no good copy came back", tag, realName(good))
			}
			continue
		}
		if !f.Type().IsRegular() || strings.HasSuffix(name, ".part") {
			continue
		}
		path := filepath.Join(rdir, "files", name)
		got, err := c.sum(path, sha256.New(), false)
		if c.ctx.Err() != nil {
			return
		}
		if err != nil { // perhaps only for now, so the file stays where it is
			c.bad("release %s: %s cannot be read: %v", tag, realName(name), err)
			continue
		}
		want := sums[name]
		if want == "" {
			want = told[name]
		}
		if want != "" && got != want {
			c.bad("release %s: %s is damaged", tag, realName(name))
			if err := os.Rename(path, path+damagedEnd); err != nil {
				c.bad("release %s: %v", tag, err)
				continue
			}
			lost(name)
		} else if sums[name] == "" {
			sums[name], changed = got, true
		}
	}
	for _, name := range sortedKeys(sums) {
		if there[name] {
			continue
		}
		if strings.HasSuffix(name, ".previous") { // removed with an old nightly
			delete(sums, name)
			changed = true
			continue
		}
		c.bad("release %s: %s is gone", tag, realName(name))
		lost(name)
	}
	if forget {
		if err := writeJSON(filepath.Join(rdir, "downloaded.json"), done); err != nil {
			c.bad("release %s: %v", tag, err)
		}
	}
	if changed {
		if err := writeJSON(sumsFile(rdir), sums); err != nil {
			c.bad("release %s: %v", tag, err)
		}
	}
}
