package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// gitCommand prepares one git command in dir. The token travels in the environment only,
// so it is never on a command line, in an address or in a file.
func gitCommand(ctx context.Context, h *host, dir string, args ...string) *exec.Cmd {
	conf := [][2]string{
		{"safe.directory", "*"}, // the volume may belong to another user id
		{"http.lowSpeedLimit", "1000"},
		{"http.lowSpeedTime", "120"},
		{"core.longPaths", "true"},
		{"gc.autoDetach", "false"},
		{"maintenance.autoDetach", "false"},
	}
	if h != nil && h.token != "" {
		user := "x-access-token"
		if h.kind != github { // Forgejo takes any user name with a token
			user = "oauth2"
		}
		cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + h.token))
		conf = append(conf, [2]string{"http." + h.web + "/.extraHeader", "Authorization: Basic " + cred})
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(conf)))
	for i, c := range conf {
		cmd.Env = append(cmd.Env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, c[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, c[1]))
	}
	// Ask git to stop first, so it can clean up its lock files.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 8 * time.Second
	return cmd
}

// git runs one git command in dir and returns its output.
func git(ctx context.Context, h *host, dir, stdin string, args ...string) (string, error) {
	cmd := gitCommand(ctx, h, dir, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out bytes.Buffer
	var errOut gitErrors
	errOut.tell, _ = ctx.Value(gitProgressKey{}).(func(string, int))
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errOut.String())
		if len(msg) > 500 {
			msg = "..." + msg[len(msg)-500:]
		}
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.ReplaceAll(msg, "\n", " | "))
	}
	return out.String(), nil
}

// refs returns name -> object for everything below prefix, without the prefix.
func refs(ctx context.Context, dir, prefix string) (map[string]string, error) {
	out, err := git(ctx, nil, dir, "", "for-each-ref", "--format=%(objectname) %(refname)", prefix)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if id, name, ok := strings.Cut(line, " "); ok {
			m[strings.TrimPrefix(name, prefix)] = id
		}
	}
	return m, nil
}

// syncGit makes dir a mirror of the branches and tags at address.
//
// Nothing that was ever backed up gets lost: when the other side deletes or
// rewrites a branch or tag, the old one is first kept as refs/kept/<time>/...
func syncGit(ctx context.Context, h *host, address, dir string) ([]string, error) {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		if _, err := git(ctx, nil, dir, "", "init", "--bare", "--quiet", "."); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if err := clearLocks(dir); err != nil {
		return nil, err
	}
	if _, err := git(ctx, nil, dir, "", "config", "remote.origin.url", address); err != nil {
		return nil, err
	}

	// Fetch to the side first. The mirror itself changes only after old work is kept.
	if _, err := git(ctx, h, dir, "", "fetch", "--progress", "--prune", "--no-tags", "origin",
		"+refs/heads/*:refs/incoming/heads/*", "+refs/tags/*:refs/incoming/tags/*"); err != nil {
		return nil, err
	}
	incoming, err := refs(ctx, dir, "refs/incoming/")
	if err != nil {
		return nil, err
	}
	have := map[string]string{}
	for _, kind := range []string{"heads/", "tags/"} {
		m, err := refs(ctx, dir, "refs/"+kind)
		if err != nil {
			return nil, err
		}
		for name, id := range m {
			have[kind+name] = id
		}
	}

	var keep, remove, update strings.Builder
	var changes []string
	stamp := time.Now().UTC().Format("20060102T150405Z")
	keepRef := func(name, id string) { fmt.Fprintf(&keep, "update refs/kept/%s/%s %s\n", stamp, name, id) }
	for _, name := range sortedKeys(have) {
		if _, still := incoming[name]; !still {
			keepRef(name, have[name])
			fmt.Fprintf(&remove, "delete refs/%s\n", name)
			changes = append(changes, short(name)+" deleted there (kept here)")
		}
	}
	for _, name := range sortedKeys(incoming) {
		id, old := incoming[name], have[name]
		if id == old {
			continue
		}
		fmt.Fprintf(&update, "update refs/%s %s\n", name, id)
		switch {
		case old == "":
			changes = append(changes, "new "+short(name))
		case strings.HasPrefix(name, "heads/") && isAncestor(ctx, dir, old, id):
			n, err := git(ctx, nil, dir, "", "rev-list", "--count", old+".."+id)
			if err != nil {
				return nil, err
			}
			changes = append(changes, fmt.Sprintf("%s +%s commits", short(name), strings.TrimSpace(n)))
		default:
			keepRef(name, old)
			changes = append(changes, short(name)+" rewritten (old one kept)")
		}
	}
	// Three steps in this order: a stop halfway leaves old work reachable, and a
	// branch "a" is gone before a new branch "a/b" needs its place.
	for _, step := range []string{keep.String(), remove.String(), update.String()} {
		if step == "" {
			continue
		}
		if _, err := git(ctx, nil, dir, step, "update-ref", "--stdin"); err != nil {
			return nil, err
		}
	}

	if err := syncHead(ctx, h, dir); err != nil {
		return changes, err
	}
	if len(changes) > 4 {
		changes = append(changes[:3:3], fmt.Sprintf("%d more branch/tag changes", len(changes)-3))
	}
	return changes, syncLFS(ctx, h, dir)
}

// isAncestor treats any problem as "no", which keeps the old work.
func isAncestor(ctx context.Context, dir, old, new string) bool {
	_, err := git(ctx, nil, dir, "", "merge-base", "--is-ancestor", old, new)
	return err == nil
}

// syncHead copies the default branch, so a clone of the backup opens the right one.
func syncHead(ctx context.Context, h *host, dir string) error {
	out, err := git(ctx, h, dir, "", "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "ref:" && strings.HasPrefix(f[1], "refs/heads/") {
			_, err := git(ctx, nil, dir, "", "symbolic-ref", "HEAD", f[1])
			return err
		}
	}
	return nil // an empty project has no default branch yet
}

// syncLFS also gets large files. Without them the backup would hold only pointers.
func syncLFS(ctx context.Context, h *host, dir string) error {
	if _, err := git(ctx, nil, dir, "", "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		return nil // empty project
	}
	if _, err := git(ctx, nil, dir, "", "grep", "-q", "filter=lfs", "HEAD", "--", ".gitattributes", "**/.gitattributes"); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil // not used
		}
		return err
	}
	_, err := git(ctx, h, dir, "", "lfs", "fetch", "--all", "origin")
	return err
}

// clearLocks removes lock files left by a power cut. Only one repokeep runs per
// backup folder, so no lock can be in use here, and no branch name ends in .lock.
func clearLocks(dir string) error {
	for _, name := range []string{"HEAD.lock", "config.lock", "packed-refs.lock", "shallow.lock", "gc.pid"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return filepath.WalkDir(filepath.Join(dir, "refs"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".lock") {
			err = os.Remove(path)
		}
		return err
	})
}

func short(ref string) string {
	if t, ok := strings.CutPrefix(ref, "tags/"); ok {
		return "tag " + t
	}
	return "branch " + strings.TrimPrefix(ref, "heads/")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
