//go:build !windows

package fork

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=alice@example.com", "-c", "user.name=Alice"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo makes a clone of a bare remote with one pushed commit.
func newRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
	repo := filepath.Join(root, "repo")
	runGit(t, root, "clone", "-q", remote, repo)
	os.WriteFile(filepath.Join(repo, "compose.yaml"), []byte("services: {}\n"), 0o644)
	os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-qm", "init")
	runGit(t, repo, "push", "-q", "origin", "main")
	return realPath(repo)
}

func TestDiscardRulesKeepWorkThatExistsNowhereElse(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	os.WriteFile(filepath.Join(repo, ".env"), []byte("TOKEN=x\n"), 0o600)
	os.WriteFile(filepath.Join(repo, "local.cfg"), []byte("debug\n"), 0o644)
	wt := filepath.Join(t.TempDir(), "worktree")
	base, err := addWorktree(ctx, repo, wt, "try")
	if err != nil {
		t.Fatal(err)
	}
	copied, err := copyIgnored(ctx, repo, wt, []string{filepath.Join(repo, ".env"), filepath.Join(repo, "local.cfg"), filepath.Join(repo, "compose.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(copied, ",") != ".env,local.cfg" {
		t.Fatalf("copied = %v, want the untracked and ignored paths only", copied)
	}
	record := WorkspaceRecord{Repo: repo, Path: wt, Branch: forkBranch("try"), BaseCommit: base, CopiedPaths: copied}
	keep := func(want string) {
		t.Helper()
		status, err := inspectWorktree(ctx, record)
		if err != nil {
			t.Fatal(err)
		}
		if got := status.keepReason(); want == "" && got != "" || want != "" && !strings.Contains(got, want) {
			t.Fatalf("keep reason = %q, want %q", got, want)
		}
	}
	keep("")

	os.WriteFile(filepath.Join(wt, "notes.txt"), []byte("draft\n"), 0o644)
	keep("uncommitted path(s) such as notes.txt")
	runGit(t, wt, "add", "notes.txt")
	runGit(t, wt, "commit", "-qm", "agent work")
	keep("1 commit(s) on no other branch or remote")
	if status, _ := inspectWorktree(ctx, record); status.Ahead != 1 {
		t.Fatalf("ahead = %d, want 1", status.Ahead)
	}
	runGit(t, wt, "push", "-q", "origin", forkBranch("try"))
	keep("")

	runGit(t, wt, "commit", "-q", "--allow-empty", "-m", "more")
	keep("1 commit(s)")
	runGit(t, repo, "merge", "-q", "--ff-only", forkBranch("try"))
	keep("")

	runGit(t, wt, "checkout", "-q", "--detach")
	runGit(t, wt, "commit", "-q", "--allow-empty", "-m", "detached work")
	keep("1 commit(s)")
	runGit(t, wt, "checkout", "-q", forkBranch("try"))
	keep("")

	runGit(t, repo, "worktree", "lock", wt)
	keep("locked")
	runGit(t, repo, "worktree", "unlock", wt)

	gone := record
	gone.Path = filepath.Join(t.TempDir(), "deleted-worktree")
	runGit(t, wt, "commit", "-q", "--allow-empty", "-m", "unpushed")
	keep("1 commit(s)")
	if status, _ := inspectWorktree(ctx, gone); status.Unique != 1 {
		t.Fatalf("with the worktree directory gone, unique commits = %d, want 1", status.Unique)
	}
	runGit(t, wt, "push", "-q", "origin", forkBranch("try"))

	if err := removeWorktree(ctx, record); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if branches := runGit(t, repo, "branch", "--list", forkBranch("try")); branches != "" {
		t.Fatalf("branch still exists: %q", branches)
	}
}
