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

// repoRoot returns the main checkout containing dir, or "" when dir is not
// in a git work tree.
func repoRoot(ctx context.Context, dir string) string {
	root, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return realPath(root)
}

func forkBranch(name string) string { return "bort/" + name }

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

// copyIgnored copies paths that git does not carry into the worktree, such
// as .env files, and returns them relative to the repository. A link to a file
// becomes a copy of that file, in the worktree's version if git tracks it.
func copyIgnored(ctx context.Context, repo, worktree string, paths []string) ([]string, error) {
	tracked := func(rel string) bool {
		out, _ := git(ctx, repo, "ls-files", "--", rel)
		return out != ""
	}
	var copied []string
	seen := map[string]bool{}
	for _, path := range paths {
		path = filepath.Join(realPath(filepath.Dir(path)), filepath.Base(path))
		rel, err := filepath.Rel(repo, path)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") || seen[rel] {
			continue
		}
		seen[rel] = true
		info, err := os.Stat(path)
		if err != nil || tracked(rel) {
			continue
		}
		dst := filepath.Join(worktree, rel)
		if throughLink(worktree, dst) {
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
		if err := copyTree(path, dst); err != nil {
			return copied, fmt.Errorf("copy %s into the worktree: %w", rel, err)
		}
		copied = append(copied, rel)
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

// copyTree copies src over dst. It never writes through a link in dst, which
// may lead to the user's own files, and a link in src replaces nothing.
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		existing, err := os.Lstat(target)
		switch {
		case info.IsDir():
			if err == nil && !existing.IsDir() {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, info.Mode().Perm())
		case info.Mode()&os.ModeSymlink != 0:
			if err == nil {
				return nil
			}
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			defer in.Close()
			// Paths can overlap, and a read-only copy cannot be rewritten.
			_ = os.Remove(target)
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, in); err != nil {
				out.Close()
				return err
			}
			return out.Close()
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
