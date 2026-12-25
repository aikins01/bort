//go:build !windows

// Package fork copies a running compose environment's code, definition and
// state into an isolated copy that can be used and then discarded.
//
// A fork needs no platform. Bort builds the images of a repository's fork from
// its own worktree, captures every store at one moment, prepares the capture
// once into sealed volumes, clones those volumes per fork, runs the copy on an
// internal network with its own ingress, and discards it. Docker labels and image names are the source of
// truth; records under the state directory are an index.
package fork

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aikins01/bort/internal/dockercli"
	"github.com/aikins01/bort/internal/dockerrun"
)

// Images run by fork helpers, pinned so an upstream rebuild cannot change
// behavior.
const (
	rsyncImage   = "instrumentisto/rsync-ssh:alpine3.23-r3@sha256:6cbad37c2fbdca4ac7ad9d1c1bb8990af9efd4dc76321b349935876cbb1e9e4a"
	traefikImage = "traefik:v3.6@sha256:31267173a15b4944e797a76ffd9c419707c8d8b32fe5b610f80cd0cfa05f372d"
)

const minDockerMajor = 28

// docker is what the engine needs from the docker CLI: the shared runner
// plus a streaming start for psql sessions.
type docker interface {
	dockerrun.Runner
	session(ctx context.Context, args ...string) (lineSession, error)
}

type localDocker struct{ dockerrun.Local }

func (l localDocker) session(ctx context.Context, args ...string) (lineSession, error) {
	return startProcessSession(ctx, l.Local, args...)
}

// Event is one progress line written to stderr as JSON with --json.
type Event struct {
	Event   string `json:"event"`
	Phase   string `json:"phase,omitempty"`
	Message string `json:"message,omitempty"`
	Capture string `json:"captureId,omitempty"`
	Bytes   int64  `json:"bytes,omitempty"`
}

// Options configure an Engine.
type Options struct {
	DockerPath string
	// LiveLockPath is the migration operation lock; fork commands refuse to
	// freeze while a migration holds it.
	LiveLockPath string
	// AllowHostReachable permits Docker older than 28, whose bridge cannot
	// isolate the gateway, so a fork may reach host-published ports.
	AllowHostReachable bool
	Progress           func(Event)
	// WatchdogCommand is the hidden CLI command that runs RunWatchdog.
	WatchdogCommand string
}

type Engine struct {
	docker       docker
	endpoint     string
	id           string
	platform     string
	dir          string
	liveLockPath string
	progress     func(Event)
	now          func() time.Time
	// watchdogArgs builds the command that runs the freeze watchdog.
	watchdogArgs func(recordPath string) (string, []string)
	// sleep waits between lock-timeout retries; tests replace it.
	sleep func(context.Context, time.Duration) error
	// monitorInterval is how often a capture looks for queries it blocks;
	// tests shorten it.
	monitorInterval time.Duration
	// freezeHold keeps writers frozen this much longer, so integration
	// tests can act mid-freeze. Set only by BORT_TEST_FREEZE_HOLD.
	freezeHold time.Duration
}

// Open resolves the Docker endpoint and engine and checks the Docker
// version, so every fork command starts from the same preflight.
func Open(ctx context.Context, opts Options) (*Engine, error) {
	path := opts.DockerPath
	if path == "" {
		path = "docker"
	}
	endpoint, err := dockercli.ResolveEndpoint(ctx, path, os.Environ())
	if err != nil {
		return nil, refuse("docker_endpoint", "%v", err)
	}
	runner := localDocker{dockerrun.Local{Path: path, Host: endpoint}}
	out, err := runner.Output(ctx, "version", "--format", "{{.Server.Version}} {{.Server.Os}}/{{.Server.Arch}}")
	if err != nil {
		return nil, refuse("docker_unavailable", "cannot reach Docker at %s: %v", endpoint, err)
	}
	version, platform, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	major, _ := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	if major < minDockerMajor && !opts.AllowHostReachable {
		return nil, refuse("docker_too_old", "Docker %s cannot isolate a fork from host ports; fork commands need Docker %d or later (pass --allow-host-reachable to accept the risk)", version, minDockerMajor)
	}
	idOut, err := runner.Output(ctx, "info", "--format", "{{.ID}}")
	if err != nil {
		return nil, refuse("docker_unavailable", "identify the Docker engine: %v", err)
	}
	id := strings.TrimSpace(string(idOut))
	if id == "" {
		return nil, refuse("docker_unavailable", "the Docker engine at %s has no stable ID", endpoint)
	}
	stateDir, err := defaultStateDir()
	if err != nil {
		return nil, err
	}
	engine := newEngine(runner, endpoint, id, stateDir)
	engine.platform = platform
	engine.liveLockPath = opts.LiveLockPath
	engine.freezeHold, _ = time.ParseDuration(os.Getenv("BORT_TEST_FREEZE_HOLD"))
	engine.watchdogArgs = func(recordPath string) (string, []string) {
		self, err := os.Executable()
		if err != nil {
			self = os.Args[0]
		}
		return self, []string{opts.WatchdogCommand, recordPath}
	}
	if opts.Progress != nil {
		engine.progress = opts.Progress
	}
	if err := os.MkdirAll(engine.dir, 0o700); err != nil {
		return nil, err
	}
	engine.reapFreezes(ctx, "")
	return engine, nil
}

func newEngine(d docker, endpoint, id, stateDir string) *Engine {
	return &Engine{
		docker:          d,
		endpoint:        endpoint,
		id:              id,
		dir:             engineDir(stateDir, id),
		progress:        func(Event) {},
		now:             time.Now,
		monitorInterval: time.Second,
		sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
	}
}

// JSONProgress writes each event as one JSON object per line.
func JSONProgress(w io.Writer) func(Event) {
	var mu sync.Mutex
	return func(e Event) {
		mu.Lock()
		defer mu.Unlock()
		data, _ := json.Marshal(e)
		fmt.Fprintln(w, string(data))
	}
}

// TextProgress writes each event as a short human line.
func TextProgress(w io.Writer) func(Event) {
	return func(e Event) {
		if e.Message != "" {
			fmt.Fprintf(w, "bort: %s\n", e.Message)
		}
	}
}

func (e *Engine) emit(event Event) { e.progress(event) }

func (e *Engine) phase(phase, message string) {
	e.emit(Event{Event: "phase", Phase: phase, Message: message})
}

// lockPath names the engine-wide lock files.
func (e *Engine) lockPath(name string) string {
	return e.dir + "/locks/" + safeSegment(name) + ".lock"
}

// withEngineLock holds the engine lock for one short decision: records, fork
// names, joins and garbage collection. It is never held during a freeze,
// copy, dump or clone.
func (e *Engine) withEngineLock(ctx context.Context, fn func() error) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	lock, err := waitLock(ctx, e.lockPath("engine"), true, nil)
	if err != nil {
		return fmt.Errorf("take the fork engine lock: %w", err)
	}
	defer lock.Release()
	return fn()
}

func (e *Engine) inspectJSON(ctx context.Context, value any, args ...string) error {
	out, err := e.docker.Output(ctx, args...)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, value)
}

func (e *Engine) labelled(ctx context.Context, kind, label string) ([]string, error) {
	var args []string
	switch kind {
	case "container":
		args = []string{"ps", "-aq", "--filter", "label=" + label}
	case "volume":
		args = []string{"volume", "ls", "-q", "--filter", "label=" + label}
	case "network":
		args = []string{"network", "ls", "-q", "--filter", "label=" + label}
	}
	out, err := e.docker.Output(ctx, args...)
	if err != nil {
		return nil, err
	}
	return trimLines(out), nil
}

func (e *Engine) createVolume(ctx context.Context, name string, labels map[string]string) error {
	args := []string{"volume", "create"}
	for _, key := range sortedKeys(labels) {
		args = append(args, "--label", key+"="+labels[key])
	}
	_, err := e.docker.Output(ctx, append(args, name)...)
	return err
}

// copyVolume clones src into dst with a one-shot helper that has no network.
func (e *Engine) copyVolume(ctx context.Context, src, dst string, labels map[string]string) error {
	// docker run would create a missing source as an empty volume and the
	// fork would silently start empty.
	if _, err := e.docker.Output(ctx, "volume", "inspect", src); err != nil {
		return fmt.Errorf("capture volume %s is missing: %w", src, err)
	}
	args := []string{"run", "--rm", "--network", "none"}
	for _, key := range sortedKeys(labels) {
		args = append(args, "--label", key+"="+labels[key])
	}
	args = append(args, "-v", src+":/from:ro", "-v", dst+":/to", rsyncImage)
	args = append(args, rsyncArgs("/from/", "/to/")...)
	return e.docker.Run(ctx, nil, nil, args...)
}

// rsyncArgs preserve owners, modes, hard links, ACLs and xattrs, except
// SELinux labels, which are host- and path-specific. rsync skips a file whose
// size and modification time match, and by default it compares whole seconds,
// so it would keep the old contents of a file that changed twice in a second.
func rsyncArgs(src, dst string) []string {
	return []string{"rsync", "-aHAX", "--numeric-ids", "--filter=-x security.selinux", "--delete", "--modify-window=-1", src, dst}
}

func (e *Engine) checkLiveLock() error {
	if e.liveLockPath == "" {
		return nil
	}
	held, err := lockHeld(e.liveLockPath)
	if err != nil {
		return fmt.Errorf("check the migration lock %s: %w", e.liveLockPath, err)
	}
	if held {
		return refuse("migration_in_progress", "a live migration holds %s; fork commands do not freeze containers during a migration", e.liveLockPath)
	}
	return nil
}
