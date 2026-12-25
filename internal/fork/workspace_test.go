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

// A fork must read what a link leads to, even where the worktree has no such
// file. Paths can overlap, and nothing outside the worktree may change.
func TestCopyIgnoredFollowsLinks(t *testing.T) {
	repo, wt := newRepo(t), filepath.Join(t.TempDir(), "worktree")
	// The worktree gets this link, and git no longer tracks it here.
	venv := t.TempDir()
	os.WriteFile(filepath.Join(venv, "mine"), []byte("mine"), 0o600)
	os.Symlink(venv, filepath.Join(repo, "venv"))
	os.Symlink(venv, filepath.Join(repo, "dir"))
	os.WriteFile(filepath.Join(repo, "tracked.env"), []byte("committed"), 0o600)
	os.WriteFile(filepath.Join(repo, "dropped.env"), []byte("committed"), 0o600)
	runGit(t, repo, "add", "venv", "dir", "tracked.env", "dropped.env")
	runGit(t, repo, "commit", "-qm", "files")
	runGit(t, repo, "rm", "-q", "--cached", "venv", "dropped.env")
	os.WriteFile(filepath.Join(repo, "dropped.env"), []byte("current"), 0o600)
	os.Remove(filepath.Join(repo, "dir"))
	os.Mkdir(filepath.Join(repo, "dir"), 0o755)
	os.WriteFile(filepath.Join(repo, "dir", "mine"), []byte("secret"), 0o600)
	os.WriteFile(filepath.Join(repo, "tracked.env"), []byte("uncommitted"), 0o600)
	os.Symlink(filepath.Join(repo, "tracked.env"), filepath.Join(repo, "local.env"))
	os.Symlink("local.env", filepath.Join(repo, "chain.env"))
	if _, err := addWorktree(context.Background(), repo, wt, "try"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(repo, "..", "shared.env"), []byte("outside"), 0o600)
	os.Symlink("../shared.env", filepath.Join(repo, ".env"))
	os.Mkdir(filepath.Join(repo, "conf"), 0o755)
	os.WriteFile(filepath.Join(repo, "conf", "app.env"), []byte("inside"), 0o400)
	os.Symlink("../../shared.env", filepath.Join(repo, "conf", "linked"))
	os.Symlink("conf/app.env", filepath.Join(repo, "next"))
	os.Symlink("next", filepath.Join(repo, "first"))
	os.Symlink("nowhere", filepath.Join(repo, "broken"))
	var paths []string
	for _, name := range []string{".env", "first", "broken", "local.env", "chain.env", "dropped.env", "venv", "dir/mine", "conf/app.env", "conf/linked", "conf"} {
		paths = append(paths, filepath.Join(repo, name))
	}
	if _, err := copyIgnored(context.Background(), repo, wt, paths); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{".env": "outside", "first": "inside", "local.env": "committed", "chain.env": "committed", "dropped.env": "current", "conf/app.env": "inside", "conf/linked": "outside", "venv/mine": "mine"} {
		if data, err := os.ReadFile(filepath.Join(wt, name)); err != nil || string(data) != want {
			t.Errorf("%s in the worktree = %q, %v, want %q", name, data, err, want)
		}
	}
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
