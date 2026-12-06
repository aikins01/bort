//go:build !windows

package fork

import (
	"bufio"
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
