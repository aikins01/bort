//go:build !windows

package fork

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(firstText(stderr.String(), err.Error())))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func firstText(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// Git lists the main checkout first, even from a detached linked worktree.
func checkoutRoots(ctx context.Context, dir string) (main, current string, err error) {
	root, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", nil
	}
	list, err := git(ctx, dir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", "", err
	}
	first, _, _ := strings.Cut(list, "\x00")
	return realPath(strings.TrimPrefix(first, "worktree ")), realPath(root), nil
}

// Some tools put linked worktrees inside the main checkout. Their projects
// and captures belong to those worktrees, not to the enclosing directory.
func inCheckout(dir, root string) (bool, error) {
	if dir == root {
		return true, nil
	}
	if !isWithin(dir, root) {
		return false, nil
	}
	for ; dir != root; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
			return false, err
		}
	}
	return true, nil
}

func forkBranch(name string) string { return "bort/" + name }

// Prefer the worktree's own file or link. An ignored alias may exist only in
// main, in which case the worktree can still supply its tracked target.
func (ws WorkspaceRecord) linkedPath(ctx context.Context, path string) string {
	if !filepath.IsAbs(path) || path == ws.Path {
		return path
	}
	if isWithin(path, ws.Path) {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return path
		}
		rel, _ := filepath.Rel(ws.Path, path)
		path = filepath.Join(ws.Repo, rel)
	}
	if path != ws.Repo && !isWithin(path, ws.Repo) {
		// Resolve a symlinked checkout prefix without losing a local
		// override for a file below it, even when that file is missing.
		prefix, rest := "/", strings.TrimPrefix(filepath.Clean(path), "/")
		for rest != "" {
			var part string
			part, rest, _ = strings.Cut(rest, "/")
			prefix = filepath.Join(prefix, part)
			info, err := os.Lstat(prefix)
			if err != nil {
				break
			}
			if info.Mode()&os.ModeSymlink != 0 {
				prefix = realPath(prefix)
			}
			if prefix == ws.Repo || isWithin(prefix, ws.Repo) || prefix == ws.Path || isWithin(prefix, ws.Path) {
				path = filepath.Join(prefix, rest)
				break
			}
		}
		if path == ws.Path || isWithin(path, ws.Path) || (path != ws.Repo && !isWithin(path, ws.Repo)) {
			return path
		}
	}
	rel, _ := filepath.Rel(ws.Repo, path)
	local := filepath.Join(ws.Path, rel)
	if _, err := os.Lstat(local); !os.IsNotExist(err) {
		return local
	}
	real := realPath(path)
	if real == path {
		return local
	}
	if real != ws.Path && !isWithin(real, ws.Path) {
		if real != ws.Repo && !isWithin(real, ws.Repo) {
			return local
		}
		target, _ := filepath.Rel(ws.Repo, real)
		real = filepath.Join(ws.Path, target)
	}
	if tracked, err := ws.trackedPath(ctx, rel); err != nil || tracked {
		return local
	}
	return real
}

// A missing ancestor can itself be a deleted tracked link. Check the index
// and HEAD so neither staged nor unstaged deletions get filled back in.
func (ws WorkspaceRecord) trackedPath(ctx context.Context, rel string) (bool, error) {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(ws.Path, dir)); !os.IsNotExist(err) {
			break
		}
		// Exclude descendants: a tracked sibling does not own this path.
		out, err := git(ctx, ws.Path, "--no-literal-pathspecs", "ls-files", "--with-tree=HEAD", "--", ":(literal)"+dir, ":(exclude,literal)"+dir+"/")
		if err != nil || out != "" {
			return out != "", err
		}
	}
	out, err := git(ctx, ws.Path, "--literal-pathspecs", "ls-files", "--with-tree=HEAD", "--", rel)
	return out != "", err
}

// addWorktree checks out a new branch at HEAD into the state directory,
// outside the repository, so a `.:/app` mount or a file watcher in the main
// checkout never sees it.
func addWorktree(ctx context.Context, repo, path, name string) (string, error) {
	base, err := git(ctx, repo, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if _, err := git(ctx, repo, "worktree", "add", "-b", forkBranch(name), path, base); err != nil {
		return "", err
	}
	return base, nil
}

// copyIgnored fills in paths that Git does not carry into the worktree. Only
// Bort-owned worktrees return paths for discard to exclude from dirty checks.
func (ws WorkspaceRecord) copyIgnored(ctx context.Context, paths []string) ([]string, error) {
	repo, worktree := ws.Repo, ws.Path
	tracked := func(rel string) bool {
		out, _ := git(ctx, repo, "ls-files", "--", rel)
		return out != ""
	}
	var copied []string
	seen := map[string]bool{}
	for _, path := range paths {
		path = filepath.Join(realPath(filepath.Dir(path)), filepath.Base(path))
		rel, err := filepath.Rel(repo, path)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") || seen[rel] || isWithin(worktree, path) || isWithin(path, worktree) || path == worktree {
			continue
		}
		if skipCopy(rel) || skipCopy(realPath(path)) {
			continue
		}
		seen[rel] = true
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		dst := filepath.Join(worktree, rel)
		if ws.Existing {
			if _, err := os.Lstat(dst); err == nil && !info.IsDir() {
				continue
			}
		}
		if throughLink(worktree, dst) || tracked(rel) {
			continue
		}
		if target := realPath(path); target != path && info.Mode().IsRegular() {
			path = target
			if targetRel, _ := filepath.Rel(repo, target); isWithin(target, repo) && tracked(targetRel) {
				own := filepath.Join(worktree, targetRel)
				if _, err := os.Stat(own); err == nil {
					path = own
				}
			}
		}
		if ws.Existing {
			owned, err := ws.trackedPath(ctx, rel)
			if err != nil {
				return copied, err
			}
			if owned {
				continue
			}
		}
		if err := ws.copyTree(path, rel); err != nil {
			return copied, fmt.Errorf("copy %s into the worktree: %w", rel, err)
		}
		if !ws.Existing {
			copied = append(copied, rel)
		}
	}
	return copied, nil
}

// throughLink reports whether a directory above path in the worktree is a
// link. A commit can hold a link where the main checkout has a directory, and
// a copy would then land in the user's own files.
func throughLink(worktree, path string) bool {
	for dir := filepath.Dir(path); isWithin(dir, worktree); dir = filepath.Dir(dir) {
		if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func skipCopy(path string) bool {
	path = "/" + strings.ToLower(path) + "/"
	return strings.Contains(path, "/node_modules/") || strings.Contains(path, "/.git/")
}

// A linked worktree may already contain local configuration. Never replace it.
func (ws WorkspaceRecord) copyTree(src, dst string) error {
	root, err := os.OpenRoot(ws.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	// A concurrent build must not see a partial file under a temporary name
	// that bypasses the worktree's .dockerignore rules.
	staging, err := os.MkdirTemp(filepath.Dir(ws.Path), ".bort-copy-*")
	if err != nil {
		return err
	}
	defer os.Remove(staging)
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if skipCopy(info.Name()) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		existing, err := root.Lstat(target)
		switch {
		case info.IsDir():
			if err == nil && !existing.IsDir() {
				return filepath.SkipDir
			}
			return root.MkdirAll(target, info.Mode().Perm())
		case err == nil && (ws.Existing || info.Mode()&os.ModeSymlink != 0):
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := root.Symlink(link, target); !os.IsExist(err) {
				return err
			}
		case info.Mode().IsRegular():
			if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := os.CreateTemp(staging, "file-*")
			if err != nil {
				return err
			}
			defer os.Remove(out.Name())
			if _, err := io.Copy(out, in); err != nil {
				out.Close()
				return err
			}
			if err := out.Chmod(info.Mode().Perm()); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			dir, err := root.Open(filepath.Dir(target))
			if err != nil {
				return err
			}
			defer dir.Close()
			if !ws.Existing {
				return unix.Renameat(unix.AT_FDCWD, out.Name(), int(dir.Fd()), filepath.Base(target))
			}
			// Parallel forks must see either the complete file or no file.
			if err := unix.Linkat(unix.AT_FDCWD, out.Name(), int(dir.Fd()), filepath.Base(target), 0); err != unix.EEXIST {
				return err
			}
		}
		return nil
	})
}

// worktreeStatus is what discard needs to decide whether the worktree holds
// work that exists nowhere else.
type worktreeStatus struct {
	Dirty  []string
	Ahead  int
	Unique int
	Locked bool
}

func inspectWorktree(ctx context.Context, record WorkspaceRecord) (worktreeStatus, error) {
	var status worktreeStatus
	// Commits on the fork's branch that no other branch or remote has,
	// counted from the repository so they still count when the worktree
	// directory is gone. The --branches exclusion matches short branch
	// names, not refs/heads/....
	if _, err := git(ctx, record.Repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+record.Branch); err == nil {
		unique, err := git(ctx, record.Repo, "rev-list", "--count", record.Branch, "--not", "--exclude="+record.Branch, "--branches", "--remotes")
		if err != nil {
			return status, err
		}
		fmt.Sscan(unique, &status.Unique)
		if ahead, err := git(ctx, record.Repo, "rev-list", "--count", record.BaseCommit+".."+record.Branch); err == nil {
			fmt.Sscan(ahead, &status.Ahead)
		}
	}
	if _, err := os.Stat(record.Path); err != nil {
		return status, nil
	}
	// A detached HEAD in the worktree can hold commits no branch has; they
	// are lost with the worktree's reflog.
	if head, err := git(ctx, record.Path, "rev-list", "--count", "HEAD", "--not", "--exclude="+record.Branch, "--branches", "--remotes"); err == nil {
		var n int
		fmt.Sscan(head, &n)
		if n > status.Unique {
			status.Unique = n
		}
	}
	porcelain, err := git(ctx, record.Path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return status, err
	}
	copied := map[string]bool{}
	for _, path := range record.CopiedPaths {
		copied[filepath.ToSlash(path)] = true
	}
	for _, line := range strings.Split(porcelain, "\n") {
		if len(line) < 4 {
			continue
		}
		path := strings.TrimSuffix(strings.Trim(line[3:], `"`), "/")
		if !coveredBy(path, copied) {
			status.Dirty = append(status.Dirty, path)
		}
	}
	list, err := git(ctx, record.Repo, "worktree", "list", "--porcelain")
	if err != nil {
		return status, err
	}
	want := realPath(record.Path)
	for _, block := range strings.Split(list, "\n\n") {
		lines := strings.Split(block, "\n")
		if realPath(strings.TrimPrefix(lines[0], "worktree ")) != want {
			continue
		}
		for _, line := range lines[1:] {
			if line == "locked" || strings.HasPrefix(line, "locked ") {
				status.Locked = true
			}
		}
	}
	return status, nil
}

func coveredBy(path string, copied map[string]bool) bool {
	for p := path; p != "." && p != "/" && p != ""; p = filepath.Dir(p) {
		if copied[p] {
			return true
		}
	}
	return false
}

// keepReason explains why discard must keep the worktree, or returns "".
func (s worktreeStatus) keepReason() string {
	var reasons []string
	if len(s.Dirty) > 0 {
		reasons = append(reasons, fmt.Sprintf("%d uncommitted path(s) such as %s", len(s.Dirty), s.Dirty[0]))
	}
	if s.Unique > 0 {
		reasons = append(reasons, fmt.Sprintf("%d commit(s) on no other branch or remote", s.Unique))
	}
	if s.Locked {
		reasons = append(reasons, "the worktree is locked")
	}
	return strings.Join(reasons, "; ")
}

func removeWorktree(ctx context.Context, record WorkspaceRecord) error {
	if record.Existing {
		return nil
	}
	if _, err := os.Stat(record.Path); err == nil {
		if _, err := git(ctx, record.Repo, "worktree", "remove", "--force", "--force", record.Path); err != nil {
			return err
		}
	}
	_, _ = git(ctx, record.Repo, "worktree", "prune")
	if _, err := git(ctx, record.Repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+record.Branch); err == nil {
		if _, err := git(ctx, record.Repo, "branch", "-D", record.Branch); err != nil {
			return err
		}
	}
	return nil
}
