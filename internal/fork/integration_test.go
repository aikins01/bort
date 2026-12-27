//go:build !windows

package fork

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aikins01/bort/internal/dockercli"
	"github.com/aikins01/bort/internal/dockerrun"
)

// These tests run Bort against real Docker with the stack in
// testdata/shop. Set BORT_DOCKER_TESTS=1 to run them.

type stack struct {
	t       *testing.T
	bort    string
	repo    string
	state   string
	project string
}

func newStack(t *testing.T) *stack {
	if os.Getenv("BORT_DOCKER_TESTS") != "1" {
		t.Skip("set BORT_DOCKER_TESTS=1 to run fork tests against real Docker")
	}
	root := t.TempDir()
	s := &stack{t: t, bort: filepath.Join(root, "bort"), repo: filepath.Join(root, "shop"), state: filepath.Join(root, "state"), project: fmt.Sprintf("bortit%d", time.Now().UnixNano()%1_000_000)}
	build := exec.Command("go", "build", "-o", s.bort, "../../cmd/bort")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build bort: %v\n%s", err, out)
	}
	os.MkdirAll(s.repo, 0o755)
	data, err := os.ReadFile("testdata/shop/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(s.repo, "compose.yaml"), data, 0o644)
	runGit(t, s.repo, "init", "-q", "-b", "main")
	runGit(t, s.repo, "add", ".")
	runGit(t, s.repo, "commit", "-qm", "shop")
	s.compose("up", "-d", "--build", "--wait")
	t.Cleanup(func() {
		out, _ := s.run(nil, "forks", "--json")
		var views []View
		_ = json.Unmarshal(out, &views)
		for _, view := range views {
			_, _ = s.run(nil, "discard", view.Name, "--force-worktree")
		}
		_, _ = s.run(nil, "captures", "prune")
		s.compose("down", "-v", "-t", "1")
	})
	s.waitRows(5)
	return s
}

func (s *stack) compose(args ...string) string {
	s.t.Helper()
	cmd := exec.Command("docker", append([]string{"compose", "-p", s.project}, args...)...)
	cmd.Dir = s.repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("docker compose %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (s *stack) run(stderr io.Writer, args ...string) ([]byte, error) {
	cmd := exec.Command(s.bort, args...)
	cmd.Dir = s.repo
	cmd.Env = append(os.Environ(), "BORT_STATE_DIR="+s.state)
	cmd.Stderr = stderr
	return cmd.Output()
}

func (s *stack) fork(name string, extra ...string) View {
	s.t.Helper()
	var stderr strings.Builder
	out, err := s.run(&stderr, append([]string{"fork", ".", "--name", name, "--json"}, extra...)...)
	if err != nil {
		s.t.Fatalf("bort fork %s: %v\nstdout: %s\nstderr: %s", name, err, out, stderr.String())
	}
	var view View
	if err := json.Unmarshal(out, &view); err != nil {
		s.t.Fatalf("parse fork output: %v\n%s", err, out)
	}
	return view
}

func dockerOut(t *testing.T, args ...string) string {
	t.Helper()
	// Stdout only: docker run prints image pulls on stderr.
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		var stderr []byte
		if exit, ok := err.(*exec.ExitError); ok {
			stderr = exit.Stderr
		}
		t.Fatalf("docker %v: %v\n%s%s", args, err, out, stderr)
	}
	return strings.TrimSpace(string(out))
}

func container(t *testing.T, project, service string) string {
	return dockerOut(t, "ps", "-aq", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service="+service)
}

func (s *stack) waitRows(n int) {
	deadline := time.Now().Add(60 * time.Second)
	for {
		out, _ := exec.Command("docker", "exec", container(s.t, s.project, "db"), "psql", "-U", "app", "-d", "shop", "-Atc", "select count(*) from items").Output()
		var count int
		fmt.Sscan(string(out), &count)
		if count >= n {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("the writer produced only %d rows", count)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func lines(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasSuffix(line, ".tmp") {
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out
}

func missing(from, in []string) []string {
	set := map[string]bool{}
	for _, item := range in {
		set[item] = true
	}
	var out []string
	for _, item := range from {
		if !set[item] {
			out = append(out, item)
		}
	}
	return out
}

func TestIntegrationForkIsAlignedIsolatedAndDiscardable(t *testing.T) {
	s := newStack(t)
	view := s.fork("it-a")
	if view.State.Source != "capture" || view.State.CaptureID == "" || view.Status != "running" {
		t.Fatalf("fork view = %+v", view)
	}
	project := forkProject("it-a")

	t.Run("writers stay consistent and Redis matches Postgres", func(t *testing.T) {
		dockerOut(t, "stop", "-t", "1", container(t, project, "writer"))
		rows := lines(dockerOut(t, "exec", container(t, project, "db"), "psql", "-U", "app", "-d", "shop", "-Atc", "select id from items"))
		files := lines(dockerOut(t, "run", "--rm", "-v", "bort-fork-it-a-uploads:/u:ro", "alpine:3", "ls", "/u"))
		keys := lines(dockerOut(t, "exec", container(t, project, "cache"), "redis-cli", "smembers", "items"))
		if len(rows) < 5 {
			t.Fatalf("fork has %d rows; the capture lost data", len(rows))
		}
		if gap := missing(rows, files); len(gap) > 0 {
			t.Fatalf("%d rows point at files the fork does not have, e.g. %s", len(gap), gap[0])
		}
		// The writer stores the file before the row, so the capture moment
		// and the fork's own stopped writer can each leave one file ahead.
		if extra := missing(files, rows); len(extra) > 2 {
			t.Fatalf("%d files have no row: %v\nnewest row %s\nfork writer log:\n%s", len(extra), extra, rows[len(rows)-1], dockerOut(t, "logs", container(t, project, "writer")))
		}
		if gap := missing(keys, rows); len(gap) > 0 {
			t.Fatalf("%d Redis members have no row, e.g. %s", len(gap), gap[0])
		}
		if extra := missing(rows, keys); len(extra) > 2 {
			t.Fatalf("%d rows have no Redis member", len(extra))
		}
	})

	t.Run("ingress answers by Host header", func(t *testing.T) {
		var web, db ServiceView
		for _, service := range view.Services {
			switch service.Name {
			case "web":
				web = service
			case "db":
				db = service
			}
		}
		if web.Connect.Port == 0 || web.URL != fmt.Sprintf("http://web.it-a.localhost:%d", web.Connect.Port) || db.Connect.Port == 0 || db.Connect.User != "app" {
			t.Fatalf("connection details = %+v %+v", web, db)
		}
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", web.Connect.Port), nil)
		req.Host = web.Connect.HostHeader
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(body), "Hostname:") {
			t.Fatalf("ingress reply %d: %s", resp.StatusCode, body)
		}
		out := dockerOut(t, "run", "--rm", "--network", "host", "postgres:17-alpine", "sh", "-c",
			fmt.Sprintf("PGPASSWORD=secret psql -h host.docker.internal -p %d -U app -d shop -Atc 'select 1' 2>/dev/null || PGPASSWORD=secret psql -h 127.0.0.1 -p %d -U app -d shop -Atc 'select 1'", db.Connect.Port, db.Connect.Port))
		if out != "1" {
			t.Fatalf("Postgres through the ingress answered %q", out)
		}
	})

	t.Run("no way out", func(t *testing.T) {
		published := dockerOut(t, "port", container(t, s.project, "web"), "80/tcp")
		port := published[strings.LastIndex(published, ":")+1:]
		script := `for t in "$@"; do if nc -z -w2 "${t%:*}" "${t##*:}" 2>/dev/null; then echo "OPEN $t"; fi; done`
		targets := []string{"host.docker.internal:" + port, "172.17.0.1:" + port, "192.168.65.254:" + port, "1.1.1.1:443", "example.com:80", container(t, s.project, "web") + ":80"}
		dockerOut(t, "start", container(t, project, "writer"))
		out, _ := exec.Command("docker", append([]string{"exec", container(t, project, "writer"), "sh", "-c", script, "probe"}, targets...)...).CombinedOutput()
		if strings.Contains(string(out), "OPEN") {
			t.Fatalf("the fork reached outside its network:\n%s", out)
		}
		inside, _ := exec.Command("docker", "exec", container(t, project, "writer"), "nc", "-z", "-w2", "db", "5432").CombinedOutput()
		if strings.Contains(string(inside), "refused") {
			t.Fatalf("the fork cannot reach its own database: %s", inside)
		}
	})

	t.Run("a Docker-provider Traefik never routes to the fork", func(t *testing.T) {
		name := "bortit-traefik-" + s.project
		dockerOut(t, "run", "-d", "--name", name, "-v", "/var/run/docker.sock:/var/run/docker.sock:ro", "-p", "127.0.0.1::8080", traefikImage,
			"--providers.docker=true", "--providers.docker.exposedbydefault=true", "--api.insecure=true")
		defer exec.Command("docker", "rm", "-f", name).Run()
		published := dockerOut(t, "port", name, "8080/tcp")
		var services string
		for i := 0; i < 40; i++ {
			resp, err := http.Get("http://" + published + "/api/http/services")
			if err == nil {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				services = string(body)
				if strings.Contains(services, s.project) {
					break
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		if !strings.Contains(services, s.project) {
			t.Fatalf("the stand-in Traefik never saw the source stack: %s", services)
		}
		if strings.Contains(services, "bort-fork") {
			t.Fatalf("the stand-in Traefik routes to the fork: %s", services)
		}
	})

	t.Run("a second fork joins the capture and discard collects it", func(t *testing.T) {
		second := s.fork("it-b")
		if second.State.CaptureID != view.State.CaptureID {
			t.Fatalf("second workspace fork took capture %s, want to reuse %s", second.State.CaptureID, view.State.CaptureID)
		}
		for _, name := range []string{"it-a", "it-b"} {
			out, err := s.run(nil, "discard", name, "--json")
			if err != nil {
				t.Fatalf("discard %s: %v %s", name, err, out)
			}
		}
		if left := dockerOut(t, "volume", "ls", "-q", "--filter", "label=bort.capture="+view.State.CaptureID); left != "" {
			t.Fatalf("capture volumes left after the last fork: %s", left)
		}
		if left := dockerOut(t, "ps", "-aq", "--filter", "label=bort.fork"); left != "" {
			t.Fatalf("fork containers left: %s", left)
		}
		if state := dockerOut(t, "inspect", "-f", "{{.State.Status}}", container(t, s.project, "writer")); state != "running" {
			t.Fatalf("source writer is %s after discard", state)
		}
	})
}

func (s *stack) sql(database, script string) {
	s.t.Helper()
	cmd := exec.Command("docker", "exec", "-i", container(s.t, s.project, "db"), "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", "app", "-d", database)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		s.t.Fatalf("psql: %v\n%s", err, out)
	}
}

func (s *stack) forkError(name string, extra ...string) Error {
	s.t.Helper()
	out, err := s.run(nil, append([]string{"fork", ".", "--name", name, "--json"}, extra...)...)
	var reply struct{ Error Error }
	if json.Unmarshal(out, &reply) != nil || err == nil {
		s.t.Fatalf("fork %s = %v %s, want a refusal", name, err, out)
	}
	return reply.Error
}

func TestIntegrationForkUpgradesPostgres(t *testing.T) {
	if os.Getenv("BORT_DOCKER_TESTS") != "1" {
		t.Skip("set BORT_DOCKER_TESTS=1 to run fork tests against real Docker")
	}
	root := t.TempDir()
	s := &stack{t: t, bort: filepath.Join(root, "bort"), repo: filepath.Join(root, "app"), state: filepath.Join(root, "state"), project: fmt.Sprintf("upgrade%d", time.Now().UnixNano())}
	if err := os.Mkdir(s.repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", s.bort, "../../cmd/bort").CombinedOutput(); err != nil {
		t.Fatalf("build bort: %v\n%s", err, out)
	}
	const newer = "postgres:18.6-alpine"
	for _, image := range []string{newer, "alpine:3"} {
		if exec.Command("docker", "image", "inspect", image).Run() != nil {
			dockerOut(t, "pull", image)
		}
	}
	if err := os.WriteFile(filepath.Join(s.repo, "version"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := func(image, target string) {
		config := fmt.Sprintf(`services:
  db:
    image: %s
    environment: {POSTGRES_USER: app, POSTGRES_PASSWORD: secret, POSTGRES_DB: shop}
    volumes: ["data:%s"]
    healthcheck:
      test: ["CMD", "pg_isready", "-h", "127.0.0.1", "-U", "app", "-d", "shop"]
      interval: 1s
      retries: 30
  app:
    build:
      context: .
      dockerfile_inline: |
        FROM alpine:3
        COPY version /version
    entrypoint: ["sh", "-c", "trap 'exit 0' TERM; while :; do sleep 1; done"]
    depends_on:
      db: {condition: service_healthy}
volumes: {data: {}}
`, image, target)
		if err := os.WriteFile(filepath.Join(s.repo, "compose.yaml"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		s.compose("up", "-d", "--build", "--wait")
	}
	t.Cleanup(func() { s.compose("down", "-v", "--rmi", "local", "-t", "1") })
	start("postgres:17.10-alpine", "/var/lib/postgresql/data")
	s.sql("shop", `CREATE ROLE reader; CREATE ROLE member VALID UNTIL '2030-01-01 12:00:00+02'; GRANT reader TO member; CREATE TABLE items (i int); INSERT INTO items VALUES (42); GRANT SELECT ON items TO reader; CREATE DATABASE extra OWNER reader;`)
	s.sql("extra", `CREATE TABLE more (n int); INSERT INTO more VALUES (73);`)
	fork := func(suffix string, args ...string) View {
		name := s.project + suffix
		t.Cleanup(func() { s.run(nil, "discard", name, "--force-worktree") })
		return s.fork(name, args...)
	}
	check := func(view View) {
		t.Helper()
		db := container(t, view.Project, "db")
		if got := dockerOut(t, "exec", db, "psql", "-U", "app", "-d", "shop", "-qAtc", "SET ROLE member; SELECT current_setting('server_version_num')::int / 10000, i FROM items"); got != "18|42" {
			t.Fatalf("version and granted row = %q", got)
		}
		if got := dockerOut(t, "exec", db, "psql", "-U", "app", "-d", "extra", "-Atc", "SELECT pg_get_userbyid(datdba), n FROM pg_database, more WHERE datname = 'extra'"); got != "reader|73" {
			t.Fatalf("second database owner and row = %q", got)
		}
	}
	first := fork("direct", "--image", "db="+newer, "--image", "app=alpine:3")
	check(first)
	if got := dockerOut(t, "inspect", "-f", "{{.Image}}", container(t, first.Project, "app")); got != dockerOut(t, "image", "inspect", "-f", "{{.Id}}", "alpine:3") {
		t.Fatalf("app did not use the replacement image: %s", got)
	}
	state := "capture:" + first.State.CaptureID
	s.sql("shop", `INSERT INTO items VALUES (58)`)
	runGit(t, s.repo, "init", "-q", "-b", "main")
	runGit(t, s.repo, "add", ".")
	runGit(t, s.repo, "commit", "-qm", "app")
	checkRebuild := func(from *stack, ws View) {
		t.Helper()
		check(ws)
		db := container(t, ws.Project, "db")
		dockerOut(t, "exec", db, "psql", "-U", "app", "-d", "shop", "-c", "INSERT INTO items VALUES (99)")
		if err := os.WriteFile(filepath.Join(ws.Workspace.Path, "version"), []byte("two"), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := from.run(os.Stderr, "rebuild", ws.Name, "app"); err != nil {
			t.Fatalf("rebuild: %v %s", err, out)
		}
		if dockerOut(t, "exec", container(t, ws.Project, "app"), "cat", "/version") != "two" || dockerOut(t, "exec", db, "psql", "-U", "app", "-d", "shop", "-Atc", "SELECT max(i) FROM items") != "99" {
			t.Fatal("rebuild did not keep the upgraded fork's data and run the new code")
		}
	}
	checkRebuild(s, fork("workspace", "--state", state, "--max-capture-age", "0", "--image", "db="+newer))
	linked := *s
	linked.repo = filepath.Join(root, "linked")
	runGit(t, s.repo, "worktree", "add", "-b", "task", linked.repo)
	name := s.project + "linked"
	t.Cleanup(func() { linked.run(nil, "discard", name, "--force-worktree") })
	ws := linked.fork(name, "--state", state, "--image", "db="+newer)
	if ws.Workspace == nil || ws.Workspace.Path != realPath(linked.repo) || !ws.Workspace.DiscardKeepsWorktree {
		t.Fatalf("expected linked worktree, got %+v", ws.Workspace)
	}
	checkRebuild(&linked, ws)
	// A fresh 18 server has none of the 17 capture's data. Even without
	// --image, the new server cannot start on the capture's physical files.
	s.compose("down", "-v", "-t", "1")
	start(newer, "/var/lib/postgresql")
	runGit(t, s.repo, "commit", "-qam", "upgrade")
	check(fork("reuse", "--state", state))
	const dataDir = "/var/lib/postgresql/linked"
	config := filepath.Join(linked.repo, "compose.yaml")
	data, err := os.ReadFile(filepath.Join(s.repo, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(strings.Replace(string(data), "environment: {", "environment: {PGDATA: "+dataDir+", ", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	moved := s.project + "moved"
	t.Cleanup(func() { linked.run(nil, "discard", moved, "--force-worktree") })
	restored := linked.fork(moved, "--state", state)
	check(restored)
	if got := dockerOut(t, "exec", container(t, restored.Project, "db"), "psql", "-U", "app", "-d", "shop", "-Atc", "SHOW data_directory"); got != dataDir {
		t.Fatalf("restored data directory = %q", got)
	}
	dumps, err := filepath.Glob(filepath.Join(s.state, "engine-*", "captures", first.State.CaptureID, "*.dump"))
	if err != nil || len(dumps) == 0 {
		t.Fatalf("missing database dumps: %v", err)
	}
	if err := os.Remove(dumps[0]); err != nil {
		t.Fatal(err)
	}
	failed := s.project + "missing"
	out, err := s.run(nil, "fork", "--name", failed, "--state", state, "--no-build", "--json")
	var reply struct{ Error Error }
	if err == nil || json.Unmarshal(out, &reply) != nil || reply.Error.Code != "capture_incomplete" || !strings.Contains(reply.Error.Message, "restore db") {
		t.Fatalf("missing dump: %v %s", err, out)
	}
	if left := dockerOut(t, "ps", "-aq", "--filter", "label=bort.fork="+failed); left != "" {
		t.Errorf("failed restore left containers %s", left)
	}
	if left := dockerOut(t, "volume", "ls", "-q", "--filter", "label=bort.fork="+failed); left != "" {
		t.Errorf("failed restore left volumes %s", left)
	}
	s.compose("down", "-v", "-t", "1")
	if err := os.WriteFile(config, []byte(`services:
  db:
    image: postgres:18.6-alpine
    environment: {POSTGRES_PASSWORD: secret}
  app:
    image: alpine:3
    environment: {POSTGRES_PASSWORD: secret}
  old:
    image: postgres:18.6-alpine
    command: [sleep, infinity]
`), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := s.project + "empty"
	t.Cleanup(func() { linked.run(nil, "discard", empty, "--force-worktree") })
	id := dockerOut(t, "image", "inspect", "-f", "{{.Id}}", newer)
	view := linked.fork(empty, "--state", "empty", "--image", "db="+id, "--image", "app="+newer, "--image", "old=alpine:3")
	if len(view.Services) != 2 || view.Services[0].Name != "app" || view.Services[1].Name != "db" {
		t.Fatalf("replacement routes: %+v", view.Services)
	}
	for _, service := range view.Services {
		if service.Kind != kindPostgres || service.Connect.Port == 0 {
			t.Fatalf("missing Postgres endpoint: %+v", service)
		}
	}
}

func TestIntegrationExistingWorktree(t *testing.T) {
	if os.Getenv("BORT_DOCKER_TESTS") != "1" {
		t.Skip("set BORT_DOCKER_TESTS=1 to run fork tests against real Docker")
	}
	t.Setenv("SELECTED", "")
	if err := os.Unsetenv("SELECTED"); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	name := fmt.Sprintf("wt%d", time.Now().UnixNano())
	s := stack{t: t, repo: newRepo(t), project: name, state: filepath.Join(root, "state"), bort: filepath.Join(root, "bort")}
	if out, err := exec.Command("go", "build", "-o", s.bort, "../../cmd/bort").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	write := func(dir, path, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(s.repo, "compose.yaml", `services:
  cache:
    image: redis:7-alpine
    command: [redis-server, --appendonly, "yes"]
    volumes: [data:/data]
  worker:
    image: alpine:3
    command: [sleep, infinity]
volumes:
  data:
`)
	write(s.repo, ".gitignore", "service.env\ndev.env\n.env\n")
	write(s.repo, "extra.yaml", "services:\n  worker:\n    environment:\n      SELECTED: ${SELECTED:?missing dev.env}\n")
	write(s.repo, "dev.env", "SELECTED=dev\n")
	runGit(t, s.repo, "add", "extra.yaml")
	runGit(t, s.repo, "commit", "-qam", "stack")
	linked := s
	linked.repo = filepath.Join(root, "linked")
	runGit(t, s.repo, "worktree", "add", "-b", "task", linked.repo)
	if got := linked.forkError(name); got.Code != "no_running_stack" {
		t.Fatalf("without a stack: %+v", got)
	}
	t.Cleanup(func() {
		for _, fork := range []string{name, name + "b"} {
			_, _ = linked.run(nil, "discard", fork, "--force-worktree")
		}
		s.compose("down", "-v", "-t", "1")
	})
	s.compose("-f", "compose.yaml", "-f", "extra.yaml", "--env-file", "dev.env", "up", "-d", "--wait")
	redis := func(project string, args ...string) string {
		t.Helper()
		id := container(t, project, "cache")
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if out, err := exec.Command("docker", "exec", id, "redis-cli", "ping").Output(); err == nil && strings.TrimSpace(string(out)) == "PONG" {
				return dockerOut(t, append([]string{"exec", id, "redis-cli"}, args...)...)
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("Redis in %s did not become ready", project)
		return ""
	}
	if got := redis(name, "set", "marker", name); got != "OK" {
		t.Fatal(got)
	}
	write(linked.repo, "compose.yaml", `services:
  cache:
    image: redis:7-alpine
    command: [redis-server, --appendonly, "yes"]
    volumes: [data:/data]
  worker:
    build:
      context: .
      dockerfile_inline: |
        FROM alpine:3
        COPY version /version
    env_file: service.env
    command: [sleep, infinity]
volumes:
  data:
`)
	write(linked.repo, "version", "one")
	if got := linked.forkError(name); !strings.Contains(got.Message, "service.env") {
		t.Fatalf("missing service config: %+v", got)
	}
	write(s.repo, "service.env", "FROM_MAIN=yes\n")
	view := linked.fork(name)
	if view.Workspace == nil || view.Workspace.Path != realPath(linked.repo) || view.Workspace.Branch != "task" || !view.Workspace.DiscardKeepsWorktree || view.State.Source != "capture" {
		t.Fatalf("fork = %+v", view)
	}
	check := func(fork, version string) {
		t.Helper()
		worker := container(t, forkProject(fork), "worker")
		if got := dockerOut(t, "exec", worker, "sh", "-c", `echo "$SELECTED:$FROM_MAIN:$(cat /version)"`); got != "dev:yes:"+version {
			t.Fatalf("worker: %q", got)
		}
		if got := redis(forkProject(fork), "get", "marker"); got != name {
			t.Fatalf("missing source key: %q", got)
		}
	}
	check(name, "one")
	write(linked.repo, "version", "two")
	if out, err := linked.run(os.Stderr, "rebuild", name, "worker"); err != nil {
		t.Fatalf("rebuild: %v %s", err, out)
	}
	check(name, "two")
	s.compose("down", "-v", "-t", "1")
	if err := os.Remove(filepath.Join(linked.repo, "dev.env")); err != nil {
		t.Fatal(err)
	}
	definition, err := os.ReadFile(filepath.Join(linked.repo, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mount := range []string{"tmpfs: [/data]", "tmpfs: [/data/appendonlydir]", "configs: [{source: sample, target: /data/dump.rdb}]", "secrets: [{source: sample, target: /data/dump.rdb}]"} {
		config := strings.Replace(string(definition), "volumes: [data:/data]", mount, 1)
		write(linked.repo, "compose.yaml", config+"configs:\n  sample: {file: version}\nsecrets:\n  sample: {file: version}\n")
		if got := linked.forkError(name+"b", "--state", "capture:"+view.State.CaptureID); got.Code != "overlapping_mount" {
			t.Fatalf("%s: %+v", mount, got)
		}
	}
	for _, option := range []string{"--dbfilename, other.rdb", "--appenddirname, other-aof"} {
		write(linked.repo, "compose.yaml", strings.Replace(string(definition), "redis-server,", "redis-server, "+option+",", 1))
		if got := linked.forkError(name+"b", "--state", "capture:"+view.State.CaptureID); got.Code != "redis_config_changed" {
			t.Fatalf("changed Redis %s: %+v", option, got)
		}
	}
	write(linked.repo, "compose.yaml", string(definition))
	if other := linked.fork(name+"b", "--max-capture-age", "1h"); other.State.CaptureID != view.State.CaptureID {
		t.Fatalf("did not reuse capture: %+v", other.State)
	}
	check(name+"b", "two")
	for _, args := range [][]string{{"discard", name}, {"discard", name + "b", "--force-worktree"}} {
		if out, err := linked.run(os.Stderr, args...); err != nil || !strings.Contains(string(out), "kept existing worktree") {
			t.Fatalf("discard: %v %s", err, out)
		}
		if branch := runGit(t, linked.repo, "branch", "--show-current"); branch != "task" {
			t.Fatalf("branch: %s", branch)
		}
		if got, err := os.ReadFile(filepath.Join(linked.repo, "compose.yaml")); err != nil || string(got) != string(definition) {
			t.Fatalf("discard changed local edits: %s, %v", got, err)
		}
	}
	write(linked.repo, "compose.yaml", strings.Replace(string(definition), "data:/data", "./redis-data:/data", 1))
	if got := linked.forkError(name, "--state", "empty"); got.Code != "writable_bind" {
		t.Fatalf("empty store with writable bind: %+v", got)
	}
	write(linked.repo, "compose.yaml", "services:\n  cache:\n    image: alpine:3\n    volumes: [./storage:/data]\n")
	if got := linked.forkError(name, "--state", "empty", "--image", "cache=redis:7-alpine"); got.Code != "writable_bind" {
		t.Fatalf("replacement store with writable bind: %+v", got)
	}
	runGit(t, linked.repo, "checkout", "--detach", "--force")
	if err := os.Remove(filepath.Join(linked.repo, "version")); err != nil {
		t.Fatal(err)
	}
	if got := linked.forkError(name); got.Code != "no_running_stack" {
		t.Fatalf("after discard: %+v", got)
	}
	if view := linked.fork(name, "--state", "empty"); view.State.Source != "empty" || view.Workspace.Branch != "HEAD" || view.Workspace.Dirty || !view.Workspace.DiscardKeepsWorktree {
		t.Fatalf("explicit empty: %+v", view.State)
	}
}

func TestIntegrationForkCopiesTheWholePostgresServer(t *testing.T) {
	s := newStack(t)
	s.sql("shop", `
CREATE ROLE owner1;
CREATE ROLE reporter LOGIN PASSWORD 'reporter-pw' CONNECTION LIMIT 3;
GRANT owner1 TO reporter;
ALTER ROLE reporter SET work_mem = '8MB';
GRANT SELECT ON items TO reporter;
CREATE DATABASE "odd = name" OWNER owner1;
REVOKE CONNECT ON DATABASE "odd = name" FROM PUBLIC;
ALTER DATABASE "odd = name" SET timezone = 'Africa/Accra';`)
	// Postgres's dump tools get both of these wrong on their own: a dropped
	// public schema and a read-only database.
	s.sql("dbname='odd = name'", `CREATE SCHEMA core; CREATE TABLE core.a (i int); ALTER TABLE core.a OWNER TO owner1; INSERT INTO core.a VALUES (42); GRANT USAGE ON SCHEMA core TO reporter; DROP SCHEMA public;`)
	s.sql("shop", `ALTER DATABASE "odd = name" SET default_transaction_read_only = on;`)
	s.fork("it-server")
	db := container(t, forkProject("it-server"), "db")
	query := func(user, database, sql string) string {
		return dockerOut(t, "exec", "-e", "PGPASSWORD=reporter-pw", db, "psql", "-X", "-At", "-h", "db", "-U", user, "-d", database, "-c", sql)
	}
	for _, check := range []struct{ user, database, sql, want string }{
		{"reporter", "shop", "SELECT count(*) > 0 FROM items", "t"},
		{"reporter", "shop", "SHOW work_mem", "8MB"},
		{"reporter", "shop", "SELECT rolconnlimit FROM pg_roles WHERE rolname = 'reporter'", "3"},
		{"reporter", "dbname='odd = name'", "SELECT i FROM core.a", "42"},
		{"reporter", "dbname='odd = name'", "SELECT count(*) FROM pg_namespace WHERE nspname = 'public'", "0"},
		{"reporter", "dbname='odd = name'", "SHOW timezone", "Africa/Accra"},
		{"reporter", "shop", "SELECT pg_get_userbyid(datdba) || ' ' || has_database_privilege('public', oid, 'CONNECT') FROM pg_database WHERE datname = 'odd = name'", "owner1 false"},
	} {
		if got := query(check.user, check.database, check.sql); got != check.want {
			t.Errorf("%s in the fork's %s = %q, want %q", check.sql, check.database, got, check.want)
		}
	}
	if out, err := exec.Command("docker", "exec", "-e", "PGPASSWORD=reporter-pw", db, "psql", "-U", "reporter", "-d", "shop", "-c", "DELETE FROM items").CombinedOutput(); err == nil || !strings.Contains(string(out), "permission denied") {
		t.Errorf("reporter could delete rows in the fork: %v %s", err, out)
	}

	s.sql("shop", `ALTER SYSTEM SET work_mem = '9MB';`)
	if _, err := s.run(nil, "discard", "it-server", "--force-worktree"); err != nil {
		t.Fatal(err)
	}
	if got := s.forkError("it-settings"); got.Code != "postgres_alter_system" || !strings.Contains(got.Message, "work_mem") {
		t.Errorf("fork with an ALTER SYSTEM setting = %+v", got)
	}
	s.sql("shop", `ALTER SYSTEM RESET work_mem;`)
	s.sql("shop", `CREATE EXTENSION hstore; CREATE ROLE dev CREATEDB; GRANT CREATE ON DATABASE shop TO dev; SET ROLE dev; CREATE EXTENSION citext;`)
	if got := s.forkError("it-extension"); got.Code != "postgres_extension" || !strings.Contains(got.Message, "citext belongs to role dev") || strings.Contains(got.Message, "hstore") {
		t.Errorf("fork with an extension another role owns = %+v", got)
	}
	s.sql("shop", `ALTER DATABASE "odd = name" ALLOW_CONNECTIONS false;`)
	if got := s.forkError("it-closed"); got.Code != "postgres_closed_database" || !strings.Contains(got.Message, "odd = name") {
		t.Errorf("fork with a closed database = %+v", got)
	}
	if state := dockerOut(t, "inspect", "-f", "{{.State.Status}}", container(t, s.project, "writer")); state != "running" {
		t.Errorf("source writer is %s after a refusal", state)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(data []byte) (int, error) { return f(data) }

// listUploads does not fail, as ls does, when the writer renames a file.
const listUploads = `cd /uploads && printf '%s\n' *`

func TestIntegrationForkRunsItsOwnCode(t *testing.T) {
	s := newStack(t)
	replace := func(from, to string) {
		t.Helper()
		path := filepath.Join(s.repo, "compose.yaml")
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), from) {
			t.Fatalf("no %q in compose.yaml: %v", from, err)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(data), from, to, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, s.repo, "commit", "-qam", to)
	}
	sourceImage := dockerOut(t, "image", "inspect", "-f", "{{.Id}}", s.project+"-writer")

	// The writer now starts from the image of a service that does not run,
	// which reads a secret defined only in the untracked .env file.
	if err := os.WriteFile(filepath.Join(s.repo, ".env"), []byte("TOKEN=hush-"+s.project+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The base also copies a committed file, which a rebuild reads again.
	if err := os.WriteFile(filepath.Join(s.repo, "code.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, s.repo, "add", "code.txt")
	replace("        FROM alpine:3\n", "        FROM "+s.project+"/base\n")
	replace("  web:\n", `  Base:
    image: `+s.project+`/base
    profiles: [build]
    build:
      context: .
      secrets: [token]
      dockerfile_inline: |
        FROM alpine:3
        RUN --mount=type=secret,id=token cp /run/secrets/token /version # `+s.project+`
        COPY code.txt /code
  web:
`)
	replace("volumes:\n  pgdata:", "secrets:\n  token:\n    environment: TOKEN\nvolumes:\n  pgdata:")
	// It also reads the secret while it runs.
	replace("      - uploads:/uploads\n", "      - uploads:/uploads\n    secrets: [token]\n")
	captured := lines(dockerOut(t, "exec", container(t, s.project, "writer"), "sh", "-c", listUploads))
	view := s.fork("it-code")
	project := forkProject("it-code")
	if got := dockerOut(t, "exec", container(t, project, "writer"), "cat", "/version"); got != "hush-"+s.project {
		t.Fatalf("the fork's writer has /version %q, want the secret its base was built with", got)
	}
	if got := dockerOut(t, "exec", container(t, project, "writer"), "cat", "/run/secrets/token"); got != "hush-"+s.project {
		t.Fatalf("the fork's writer reads the secret %q", got)
	}
	if lost := missing(captured, lines(dockerOut(t, "exec", container(t, project, "writer"), "sh", "-c", listUploads))); len(lost) > 0 {
		t.Fatalf("the new code does not see %d captured files", len(lost))
	}
	if len(view.Warnings) != 0 {
		t.Errorf("warnings = %v", view.Warnings)
	}

	// New code in the fork's worktree runs on the data the fork already has.
	sql := func(query string) string {
		return dockerOut(t, "exec", container(t, project, "db"), "psql", "-U", "app", "-d", "shop", "-Atc", query)
	}
	sql("insert into items(id) values ('fork-only')")
	db := container(t, project, "db")
	if err := os.WriteFile(filepath.Join(view.Workspace.Path, "code.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	reply, err := s.run(&stderr, "rebuild", "it-code", "Base", "--json")
	var rebuilt RebuildResult
	if err != nil || json.Unmarshal(reply, &rebuilt) != nil {
		t.Fatalf("bort rebuild: %v\n%s\n%s", err, reply, stderr.String())
	}
	if fmt.Sprint(rebuilt.Built, rebuilt.Restarted) != "[Base writer] [writer]" {
		t.Errorf("rebuild built %v and restarted %v, want Base and writer built and the writer restarted", rebuilt.Built, rebuilt.Restarted)
	}
	if got := dockerOut(t, "exec", container(t, project, "writer"), "cat", "/code"); got != "v2" {
		t.Errorf("after the rebuild the writer has /code %q, want v2", got)
	}
	if got := sql("select count(*) from items where id = 'fork-only'"); got != "1" || container(t, project, "db") != db {
		t.Errorf("the rebuild replaced the database or lost its row: %s rows", got)
	}
	if lost := missing(captured, lines(dockerOut(t, "exec", container(t, project, "writer"), "sh", "-c", listUploads))); len(lost) > 0 {
		t.Errorf("after the rebuild the writer does not see %d captured files", len(lost))
	}
	if now := dockerOut(t, "image", "inspect", "-f", "{{.Id}}", s.project+"-writer"); now != sourceImage {
		t.Error("the fork's build moved the source's image tag")
	}
	if _, err := s.run(nil, "discard", "it-code"); err != nil {
		t.Fatal(err)
	}
	if left := dockerOut(t, "image", "ls", "-q", "--filter", "reference=bort-fork-it-code"); left != "" {
		t.Errorf("discard left the fork's image %s", left)
	}

	replace("cp /run/secrets/token /version", "echo compiler-said-no && false")
	var progress strings.Builder
	out, _ := s.run(&progress, "fork", ".", "--name", "it-broken", "--json")
	var failure struct{ Error Error }
	if err := json.Unmarshal(out, &failure); err != nil {
		t.Fatalf("parse %s: %v", out, err)
	}
	refusal := failure.Error
	if refusal.Code != "build_failed" || !strings.Contains(refusal.Message, " compiler-said-no\n") {
		t.Fatalf("broken build = %+v, want build_failed with the build's output", refusal)
	}
	if strings.Contains(progress.String(), `"captureId"`) {
		t.Errorf("a broken build still captured the source:\n%s", progress.String())
	}
	// Hold the source lock, so the fork waits after its build until a service
	// has stopped.
	replace("echo compiler-said-no && false", "true")
	locks, _ := filepath.Glob(filepath.Join(s.state, "*", "locks", "source-"+s.project+".lock"))
	if len(locks) != 1 {
		t.Fatalf("source locks = %v", locks)
	}
	lock, err := tryLock(locks[0], true)
	if err != nil {
		t.Fatal(err)
	}
	web := container(t, s.project, "web")
	stopWeb := writerFunc(func(line []byte) (int, error) {
		if strings.Contains(string(line), `"event":"waiting"`) {
			defer lock.Release()
			// Fatalf must not be called here, outside the test's goroutine.
			if out, err := exec.Command("docker", "stop", "-t", "1", web).CombinedOutput(); err != nil {
				t.Errorf("stop web: %v\n%s", err, out)
			}
		}
		return len(line), nil
	})
	out, _ = s.run(stopWeb, "fork", ".", "--name", "it-changed", "--json")
	if !strings.Contains(string(out), `"source_changed"`) || !strings.Contains(string(out), "web in "+s.project) {
		t.Fatalf("a service stopped during the build = %s, want source_changed naming it", out)
	}

	if view := s.fork("it-old", "--no-build"); len(view.Warnings) != 1 || !strings.Contains(view.Warnings[0], "writer") {
		t.Errorf("warnings with --no-build = %v, want one naming the writer", view.Warnings)
	}
}

func TestIntegrationSecondPassCatchesSameSecondChange(t *testing.T) {
	if os.Getenv("BORT_DOCKER_TESTS") != "1" {
		t.Skip("set BORT_DOCKER_TESTS=1 to run fork tests against real Docker")
	}
	helper := dockerOut(t, "run", "-d", "--rm", "--network", "none", "-v", "/src/0", "-v", "/dst/0", "--entrypoint", "sleep", rsyncImage, "infinity")
	t.Cleanup(func() { dockerOut(t, "rm", "-f", "-v", helper) })
	endpoint, err := dockercli.ResolveEndpoint(context.Background(), "docker", os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	e := testEngine(t, localDocker{dockerrun.Local{Host: endpoint}})
	pass := func(change string, writersRun bool) {
		t.Helper()
		dockerOut(t, "exec", helper, "sh", "-c", change)
		if err := e.copyPass(context.Background(), helper, 1, writersRun); err != nil {
			t.Fatal(err)
		}
	}
	// Two versions of one size from the same second, the later one renamed into
	// place, as when an app rewrites a small state file.
	pass("cd /src/0; until echo old > state; sleep 0.02; echo new > next; [ $(stat -c %Y state) = $(stat -c %Y next) ]; do :; done", true)
	pass("cd /src/0; mv next state; echo x > added", false)
	if got := dockerOut(t, "exec", helper, "sh", "-c", "cd /dst/0; ls; cat state"); got != "added\nstate\nnew" {
		t.Fatalf("copy after the second pass = %q", got)
	}
}

func TestIntegrationWatchdogThawsWhenBortIsKilled(t *testing.T) {
	s := newStack(t)
	cmd := exec.Command(s.bort, "fork", ".", "--name", "it-kill", "--json", "--max-freeze", "30s")
	cmd.Dir = s.repo
	cmd.Env = append(os.Environ(), "BORT_STATE_DIR="+s.state, "BORT_TEST_FREEZE_HOLD=20s")
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), `"capture.freeze"`) {
			break
		}
	}
	writer := container(t, s.project, "writer")
	waitState(t, writer, "paused", 5*time.Second)
	// Bort is now holding the freeze; a held TRUNCATE must be blocked by the
	// capture's table locks.
	out, _ := exec.Command("docker", "exec", container(t, s.project, "db"), "psql", "-U", "app", "-d", "shop", "-c", "SET lock_timeout = '1s'; TRUNCATE items").CombinedOutput()
	if !strings.Contains(string(out), "lock timeout") {
		t.Fatalf("TRUNCATE was not blocked by the capture's locks: %s", out)
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()
	waitState(t, writer, "running", 10*time.Second)
	deadline := time.Now().Add(10 * time.Second)
	for {
		sessions := dockerOut(t, "exec", container(t, s.project, "db"), "psql", "-U", "app", "-d", "shop", "-Atc", "select count(*) from pg_stat_activity where application_name like 'bort-capture-%'")
		if sessions == "0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s capture session(s) remain after the watchdog ran", sessions)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestIntegrationLockContentionRetriesThenSucceeds(t *testing.T) {
	s := newStack(t)
	db := container(t, s.project, "db")
	holder := exec.Command("docker", "exec", db, "psql", "-U", "app", "-d", "shop", "-c", "BEGIN; LOCK TABLE items IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(9); COMMIT;")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer holder.Wait()
	time.Sleep(500 * time.Millisecond)
	var stderr strings.Builder
	out, err := s.run(&stderr, "fork", ".", "--name", "it-lock", "--json")
	if err != nil {
		t.Fatalf("fork under lock contention failed: %v\n%s\n%s", err, out, stderr.String())
	}
	if !strings.Contains(stderr.String(), "capture.lock-retry") {
		t.Fatalf("the capture never had to retry; the lock holder did not overlap:\n%s", stderr.String())
	}
}

// The app's queries on a table queue behind a schema change that waits for the
// capture, so the capture must give way long before its dumps would finish.
func TestIntegrationCaptureGivesWayToASchemaChange(t *testing.T) {
	s := newStack(t)
	cmd := exec.Command(s.bort, "fork", ".", "--name", "it-ddl", "--json", "--max-freeze", "40s")
	cmd.Dir = s.repo
	cmd.Env = append(os.Environ(), "BORT_STATE_DIR="+s.state, "BORT_TEST_FREEZE_HOLD=20s")
	var stdout strings.Builder
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitState(t, container(t, s.project, "writer"), "paused", 60*time.Second)
	s.sql("shop", "ALTER TABLE items ADD COLUMN extra int")
	_ = cmd.Wait()
	var reply struct{ Error Error }
	if err := json.Unmarshal([]byte(stdout.String()), &reply); err != nil || reply.Error.Code != "capture_lock_timeout" {
		t.Fatalf("fork during a schema change = %v %s, want capture_lock_timeout", err, stdout.String())
	}
}

// A pg_dump keeps running in the container when Bort dies, and holds its
// table locks until something ends it.
func TestIntegrationKillingBortEndsItsRunningDump(t *testing.T) {
	s := newStack(t)
	s.sql("shop", "CREATE TABLE big AS SELECT i, repeat(md5(i::text), 8) AS pad FROM generate_series(1, 1500000) i")
	cmd := exec.Command(s.bort, "fork", ".", "--name", "it-dump", "--json")
	cmd.Dir = s.repo
	cmd.Env = append(os.Environ(), "BORT_STATE_DIR="+s.state)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	db := container(t, s.project, "db")
	sessions := func(where string) string {
		return dockerOut(t, "exec", db, "psql", "-U", "app", "-d", "shop", "-Atc", "SELECT count(*) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND "+where)
	}
	for deadline := time.Now().Add(60 * time.Second); sessions("state = 'active' AND query LIKE 'COPY public.big %'") == "0"; {
		if time.Now().After(deadline) {
			t.Fatal("the capture never dumped the big table")
		}
	}
	// A stopped client cannot finish, so only Bort's cleanup can end the dump.
	dockerOut(t, "exec", db, "pkill", "-STOP", "pg_dump")
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		left := sessions("(application_name LIKE 'bort-capture-%' OR query LIKE 'COPY public.big %')")
		if left == "0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s session(s) of the killed capture remain", left)
		}
	}
}

func waitState(t *testing.T, id, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		state := dockerOut(t, "inspect", "-f", "{{.State.Status}}", id)
		if state == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("container %s is %s, want %s", id, state, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
