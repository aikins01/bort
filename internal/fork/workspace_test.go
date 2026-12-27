//go:build !windows

package fork

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	ws := WorkspaceRecord{Repo: repo, Path: wt}
	if _, err := ws.copyIgnored(context.Background(), paths); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{".env": "outside", "first": "inside", "local.env": "committed", "chain.env": "committed", "dropped.env": "current", "conf/app.env": "inside", "conf/linked": "outside", "venv/mine": "mine"} {
		if data, err := os.ReadFile(filepath.Join(wt, name)); err != nil || string(data) != want {
			t.Errorf("%s in the worktree = %q, %v, want %q", name, data, err, want)
		}
	}
}

func TestDetachedWorktreeKeepsLocalFiles(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	wt := filepath.Join(repo, ".worktrees", "task one")
	runGit(t, repo, "worktree", "add", "--detach", wt)
	for _, dir := range []string{filepath.Join(repo, "config", "node_modules"), filepath.Join(wt, "config")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	main, current, err := checkoutRoots(ctx, filepath.Join(wt, "config"))
	nested, nestedErr := inCheckout(wt, repo)
	local, localErr := inCheckout(filepath.Join(repo, "config"), repo)
	if err != nil || main != repo || current != wt || nested || !local || nestedErr != nil || localErr != nil {
		t.Fatalf("checkout roots: %q, %q, %v", main, current, err)
	}
	for file, value := range map[string]string{
		filepath.Join(repo, "config", "node_modules", "package"): "dependency",
		filepath.Join(repo, "config", ".env"):                    "source",
		filepath.Join(repo, "config", "missing.env"):             "needed",
		filepath.Join(wt, "config", ".env"):                      "local",
	} {
		if err := os.WriteFile(file, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ws := WorkspaceRecord{Repo: repo, Path: wt, Existing: true}
	config := filepath.Join(repo, "config")
	alias := filepath.Join(repo, "dev.env")
	if err := os.Symlink("config/.env", alias); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "main")
	if err := os.Symlink(repo, external); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".", "config"} {
		if got := ws.linkedPath(ctx, filepath.Join(external, rel)); got != filepath.Join(wt, rel) {
			t.Fatalf("external alias for %s mapped to %s", rel, got)
		}
	}
	if got := ws.linkedPath(ctx, alias); got != filepath.Join(wt, "config", ".env") {
		t.Fatalf("missing alias mapped to %s", got)
	}
	override := filepath.Join(wt, "dev.env")
	if err := os.WriteFile(override, []byte("override"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ws.linkedPath(ctx, alias); got != override {
		t.Fatalf("local override mapped to %s", got)
	}
	runGit(t, wt, "add", "-f", "dev.env")
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if got := ws.linkedPath(ctx, alias); got != override {
		t.Fatalf("index-only deletion mapped to %s", got)
	}
	runGit(t, wt, "commit", "-qm", "track override")
	runGit(t, wt, "rm", "dev.env")
	if got := ws.linkedPath(ctx, filepath.Join(external, "dev.env")); got != override {
		t.Fatalf("tracked deletion mapped to %s", got)
	}
	if err := os.Symlink(wt, filepath.Join(repo, "current")); err != nil {
		t.Fatal(err)
	}
	if got := ws.linkedPath(ctx, filepath.Join(external, "current", "config")); got != filepath.Join(wt, "config") {
		t.Fatalf("nested worktree alias mapped to %s", got)
	}
	if err := os.Symlink("config", filepath.Join(wt, "current")); err != nil {
		t.Fatal(err)
	}
	runGit(t, wt, "add", "-f", "current")
	t.Setenv("GIT_LITERAL_PATHSPECS", "1")
	if err := os.Remove(filepath.Join(wt, "current")); err != nil {
		t.Fatal(err)
	}
	if got := ws.linkedPath(ctx, filepath.Join(external, "current", "config")); got != filepath.Join(wt, "current", "config") {
		t.Fatalf("ignored deleted parent link: %s", got)
	}
	if err := os.Remove(filepath.Join(repo, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "current"), 0o755); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(repo, "current", ".env")
	if err := os.WriteFile(child, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkDeletedLink := func() {
		t.Helper()
		if _, err := ws.copyIgnored(ctx, []string{child}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(wt, "current")); !os.IsNotExist(err) {
			t.Fatalf("replaced a deleted link: %v", err)
		}
	}
	checkDeletedLink()
	runGit(t, wt, "commit", "-qm", "track parent link")
	runGit(t, wt, "rm", "current")
	checkDeletedLink()
	outside := t.TempDir()
	for _, target := range []string{config, t.TempDir()} {
		link := filepath.Join(outside, "alias")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		want := link
		if target == config {
			want = filepath.Join(wt, "config")
		}
		if got := ws.linkedPath(ctx, link); got != want {
			t.Fatalf("alias to %s mapped to %s, want %s", target, got, want)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ws.copyIgnored(ctx, []string{config, filepath.Join(config, "node_modules", "package")}); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{".env": "local", "missing.env": "needed"} {
		if got, err := os.ReadFile(filepath.Join(wt, "config", file)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", file, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(wt, "config", "node_modules")); !os.IsNotExist(err) {
		t.Errorf("node_modules: %v", err)
	}
	runGit(t, wt, "add", "-f", "config/.env")
	if err := os.Remove(filepath.Join(wt, "config", ".env")); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.copyIgnored(ctx, []string{config, filepath.Join(config, ".env")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt, "config", ".env")); !os.IsNotExist(err) {
		t.Fatalf("restored a tracked deletion: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(wt, "config")); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.copyIgnored(ctx, []string{filepath.Join(config, "missing.env")}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(wt, "config", "missing.env")); err != nil || string(data) != "needed" {
		t.Fatalf("missing file next to tracked deletion: %q, %v", data, err)
	}
}

func TestWorkspaceCaptureSelection(t *testing.T) {
	e := testEngine(t, nil)
	now := time.Unix(1700000000, 0)
	e.now = func() time.Time { return now }
	full := CaptureRecord{ID: "full", APIVersion: captureAPIVersion, Status: captureReady, SourceProject: "shop", SourceDir: "/shop", FrozenAt: now, CreatedAt: now,
		Stores: []CaptureStore{{Service: "cache", Kind: kindRedis, Target: "/data", RedisDir: "/data"}}, Volumes: []CaptureVolume{{Source: "shop_files"}}}
	other := full
	other.ID, other.SourceDir, other.CreatedAt = "other", "/other", now.Add(time.Second)
	for _, c := range []CaptureRecord{full, other} {
		if err := e.writeCapture(c); err != nil {
			t.Fatal(err)
		}
	}
	if c := e.youngestCapture("shop", "/shop", time.Minute, time.Time{}); c == nil || c.ID != full.ID {
		t.Fatalf("selected another checkout: %+v", c)
	}
	rendered := renderedCompose{"services": map[string]any{"cache": map[string]any{}, "web": map[string]any{"volumes": []any{map[string]any{"type": "volume", "source": "files", "target": "/files"}}}}, "volumes": map[string]any{"files": map[string]any{"name": "shop_files"}}}
	missing, wrong := full, full
	missing.ID, missing.Volumes = "missing", nil
	wrong.ID, wrong.Stores = "wrong", []CaptureStore{{Service: "cache", Kind: kindPostgres}}
	for _, c := range []CaptureRecord{missing, wrong} {
		if err := e.writeCapture(c); err != nil {
			t.Fatal(err)
		}
	}
	c, lock, err := e.lockCompatibleCapture([]CaptureRecord{missing, wrong, full}, rendered, []string{"cache", "web"}, map[string]string{"cache": kindRedis})
	defer lock.Release()
	if err != nil || c.ID != full.ID {
		t.Fatalf("expected complete capture: %+v, %v", c, err)
	}
	pg := full
	pg.ID = "postgres"
	pg.Stores = []CaptureStore{{Service: "db", Kind: kindPostgres, Target: "/data", PGData: "/data/old", Databases: []CaptureDatabase{{Name: "shop"}}}}
	if err := e.writeCapture(pg); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/data/new", "/data2/new"} {
		config := renderedCompose{"services": map[string]any{"db": map[string]any{"environment": map[string]any{"PGDATA": path}}}}
		got, lock, err := e.lockCompatibleCapture([]CaptureRecord{pg}, config, []string{"db"}, map[string]string{"db": kindPostgres})
		lock.Release()
		if path == "/data/new" {
			if err != nil || got.ID != pg.ID {
				t.Fatalf("restore inside mount: %v, %v", got, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "PGDATA="+path) {
			t.Fatalf("outside mount: %v", err)
		}
	}
	held, err := tryLock(e.lockPath("capture-"+pg.ID), true)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	olderLayout := pg
	olderLayout.ID = "different"
	olderLayout.Stores = []CaptureStore{{Service: "db", Kind: kindPostgres, Target: "/different"}}
	config := parseRendered(t, `{"services":{"db":{"environment":{"PGDATA":"/data/new"}}}}`)
	_, lock, err = e.lockCompatibleCapture([]CaptureRecord{olderLayout, pg}, config, []string{"db"}, map[string]string{"db": kindPostgres})
	lock.Release()
	if problem, ok := err.(*Error); !ok || problem.Code != "capture_busy" {
		t.Fatalf("compatible capture locked: %v", err)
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
	record := WorkspaceRecord{Repo: repo, Path: wt, Branch: forkBranch("try"), BaseCommit: base}
	copied, err := record.copyIgnored(ctx, []string{filepath.Join(repo, ".env"), filepath.Join(repo, "local.cfg"), filepath.Join(repo, "compose.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(copied, ",") != ".env,local.cfg" {
		t.Fatalf("copied = %v, want the untracked and ignored paths only", copied)
	}
	record.CopiedPaths = copied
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
