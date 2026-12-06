//go:build !windows

package fork

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aikins01/bort/internal/manifest"
)

// fakeDocker records every docker command and psql statement in one log,
// so tests can check the order of capture steps.
type fakeDocker struct {
	t      *testing.T
	mu     sync.Mutex
	log    []string
	failAt string
	// lockTimeouts makes the first n LOCK TABLE statements time out.
	lockTimeouts int
	onPause      func()
}

func (f *fakeDocker) record(entry string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, entry)
}

func (f *fakeDocker) entries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *fakeDocker) step(args []string) string {
	joined := strings.Join(args, " ")
	switch {
	case args[0] == "pause":
		return "pause"
	case args[0] == "unpause":
		return "unpause"
	case args[0] == "run" && args[1] == "-d" && strings.Contains(joined, "sleep"):
		return "helper"
	case strings.Contains(joined, "rsync"):
		return "rsync"
	case strings.Contains(joined, "pg_dump"):
		return "pg_dump"
	case strings.Contains(joined, "-prep"):
		return "prepare"
	}
	return args[0]
}

func (f *fakeDocker) Output(ctx context.Context, args ...string) ([]byte, error) {
	step := f.step(args)
	f.record(step)
	if step == "pause" && f.onPause != nil {
		f.onPause()
	}
	if step == f.failAt || step == "rsync" && f.failAt == "rsync2" && f.count("rsync") > 1 {
		return nil, fmt.Errorf("injected failure at %s", step)
	}
	switch step {
	case "helper":
		return []byte("helper-id\n"), nil
	case "cp":
		return nil, nil
	}
	return nil, nil
}

func (f *fakeDocker) Run(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	if strings.Contains(strings.Join(args, " "), "reflink") {
		return errors.New("no reflink")
	}
	_, err := f.Output(ctx, args...)
	return err
}

func (f *fakeDocker) count(step string) int {
	n := 0
	for _, entry := range f.entries() {
		if entry == step {
			n++
		}
	}
	return n
}

func (f *fakeDocker) session(ctx context.Context, args ...string) (lineSession, error) {
	f.record("psql-open")
	return &fakePsql{f: f}, nil
}

// fakePsql answers the capture's SQL the way psql -A -t would, followed by
// the echoed marker.
type fakePsql struct {
	f       *fakeDocker
	pending []string
	stderr  string
	closed  bool
}

func (p *fakePsql) Send(text string) error {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	sql, marker := lines[0], strings.TrimPrefix(lines[len(lines)-1], `\echo `)
	switch {
	case strings.HasPrefix(sql, "LOCK TABLE"):
		p.f.record("lock")
		if p.f.lockTimeouts > 0 {
			p.f.lockTimeouts--
			p.stderr = "ERROR:  canceling statement due to lock timeout"
			p.closed = true
			return nil
		}
	case strings.HasPrefix(sql, "SELECT pg_backend_pid()"):
		p.pending = append(p.pending, "4242")
	case strings.Contains(sql, "FROM pg_class"):
		p.pending = append(p.pending, "public.items")
	case strings.HasPrefix(sql, "SELECT pg_export_snapshot()"):
		p.f.record("export")
		if p.f.failAt == "export" {
			p.stderr = "ERROR:  injected"
			p.closed = true
			return nil
		}
		p.pending = append(p.pending, "00000003-0000001B-1|0/1A2B3C")
	case strings.HasPrefix(sql, "BEGIN"):
		p.f.record("begin")
	case strings.HasPrefix(sql, "COMMIT"):
		p.f.record("commit")
	}
	p.pending = append(p.pending, marker)
	return nil
}

func (p *fakePsql) ReadLine() (string, error) {
	if len(p.pending) == 0 || p.closed {
		return "", io.EOF
	}
	line := p.pending[0]
	p.pending = p.pending[1:]
	return line, nil
}

func (p *fakePsql) Close() error {
	if !p.closed {
		p.f.record("psql-close")
	}
	p.closed = true
	return nil
}

func (p *fakePsql) Stderr() string { return p.stderr }

func testEngine(t *testing.T, d docker) *Engine {
	t.Helper()
	e := newEngine(d, "unix:///fake.sock", "engine-test", t.TempDir())
	e.watchdogArgs = func(string) (string, []string) { return "sh", []string{"-c", "cat >/dev/null"} }
	e.sleep = func(context.Context, time.Duration) error { return nil }
	return e
}

func testSource() *sourceProject {
	return &sourceProject{
		Name: "shop",
		Services: map[string]*sourceService{
			"db":     {Name: "db", ContainerID: "db-id", ImageID: "sha256:pg", Kind: kindPostgres, Status: "running", DataTarget: "/var/lib/postgresql/data", Env: map[string]string{"POSTGRES_USER": "app", "POSTGRES_DB": "shop"}, Mounts: []manifest.Mount{{Type: "volume", Name: "shop_pgdata", Target: "/var/lib/postgresql/data"}}},
			"writer": {Name: "writer", ContainerID: "writer-id", ImageID: "sha256:w", Kind: kindWriter, Status: "running", Mounts: []manifest.Mount{{Type: "volume", Name: "shop_uploads", Target: "/uploads"}}},
		},
		externalUsers: map[string][]string{},
	}
}

func indexOf(log []string, step string) int {
	for i, entry := range log {
		if entry == step {
			return i
		}
	}
	return -1
}

func TestCaptureLocksAndRecordsBeforePause(t *testing.T) {
	d := &fakeDocker{t: t, failAt: "prepare"}
	e := testEngine(t, d)
	recordSeen := false
	d.onPause = func() {
		entries, _ := os.ReadDir(e.dir + "/freezes")
		for _, entry := range entries {
			var record FreezeRecord
			if strings.HasSuffix(entry.Name(), ".json") && readJSON(e.dir+"/freezes/"+entry.Name(), &record) == nil {
				recordSeen = record.WatchdogPID > 0 && len(record.Containers) == 1 && record.Containers[0] == "writer-id" &&
					len(record.Backends) == 1 && record.Backends[0].PID == 4242 && strings.HasPrefix(record.Backends[0].ApplicationName, "bort-capture-")
			}
		}
	}
	_, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "injected failure at prepare") {
		t.Fatalf("capture error = %v", err)
	}
	log := d.entries()
	if !recordSeen {
		t.Fatalf("no complete freeze record with the watchdog PID existed when writers were paused")
	}
	order := []string{"helper", "rsync", "begin", "lock", "pause", "export", "rsync", "unpause", "pg_dump", "commit", "prepare"}
	last := -1
	for _, step := range order {
		next := indexOf(log[last+1:], step)
		if next < 0 {
			t.Fatalf("step %q missing or out of order in %v", step, log)
		}
		last += next + 1
	}
	if n := d.count("pause"); n != 1 {
		t.Fatalf("pause ran %d times: %v", n, log)
	}
	entries, _ := os.ReadDir(e.dir + "/freezes")
	if len(entries) != 0 {
		t.Fatalf("freeze record left behind: %v", entries)
	}
}

func TestCaptureUnpausesOnEveryErrorAfterPause(t *testing.T) {
	for _, failAt := range []string{"pause", "export", "rsync2", "pg_dump"} {
		t.Run(failAt, func(t *testing.T) {
			d := &fakeDocker{t: t, failAt: failAt}
			e := testEngine(t, d)
			if _, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second}); err == nil {
				t.Fatal("capture succeeded despite an injected failure")
			}
			log := d.entries()
			pause, unpause := indexOf(log, "pause"), indexOf(log, "unpause")
			if pause < 0 || unpause < pause {
				t.Fatalf("writers were not unpaused after the failure: %v", log)
			}
			if d.count("unpause") != 1 {
				t.Fatalf("unpause ran %d times: %v", d.count("unpause"), log)
			}
			if closeAt := indexOf(log, "psql-close"); closeAt < 0 && failAt != "export" {
				t.Fatalf("the capture's Postgres session was left open: %v", log)
			}
		})
	}
}

func TestCaptureRetriesLockTimeoutsThenNamesBlockers(t *testing.T) {
	d := &fakeDocker{t: t, failAt: "prepare", lockTimeouts: 2}
	e := testEngine(t, d)
	var waits []time.Duration
	e.sleep = func(_ context.Context, wait time.Duration) error {
		waits = append(waits, wait)
		return nil
	}
	if _, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second}); err == nil || !strings.Contains(err.Error(), "prepare") {
		t.Fatalf("capture after two lock timeouts = %v, want it to reach prepare", err)
	}
	if len(waits) != 2 || waits[0] < 2*time.Second || waits[0] > 2500*time.Millisecond || waits[1] < 8*time.Second || waits[1] > 10*time.Second {
		t.Fatalf("lock retry waits = %v, want about 2s then 8s with jitter", waits)
	}
	if d.count("pause") != 1 || indexOf(d.entries(), "pause") < indexOf(d.entries(), "lock") {
		t.Fatalf("writers paused before the locks were held: %v", d.entries())
	}

	d = &fakeDocker{t: t, lockTimeouts: 10}
	e = testEngine(t, d)
	_, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
	var forkErr *Error
	if !errors.As(err, &forkErr) || forkErr.Code != "capture_lock_timeout" {
		t.Fatalf("capture with a held lock = %v, want capture_lock_timeout", err)
	}
	if d.count("lock") != len(lockRetrySchedule)+1 || d.count("pause") != 0 {
		t.Fatalf("lock attempts=%d pauses=%d, want %d attempts and no pause", d.count("lock"), d.count("pause"), len(lockRetrySchedule)+1)
	}
}

func TestPgSessionSplitsOutputAtMarkers(t *testing.T) {
	raw := &scriptedSession{lines: []string{"a|1", "", "b|2", "__bort_done_1__", "__bort_done_2__"}}
	p := &pgSession{s: raw}
	rows, err := p.query("SELECT 1;")
	if err != nil || strings.Join(rows, ",") != "a|1,b|2" {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if rows, err := p.query("SET x = 1;"); err != nil || len(rows) != 0 {
		t.Fatalf("statement without rows returned %v, %v", rows, err)
	}
	if !strings.HasSuffix(raw.sent[0], "\\echo __bort_done_1__\n") {
		t.Fatalf("marker not sent after the statement: %q", raw.sent[0])
	}
	timedOut := &pgSession{s: &scriptedSession{stderr: "ERROR:  canceling statement due to lock timeout"}}
	if _, err := timedOut.query("LOCK TABLE t IN ACCESS SHARE MODE;"); !errors.Is(err, errLockTimeout) {
		t.Fatalf("lock timeout error = %v", err)
	}
	failed := &pgSession{s: &scriptedSession{stderr: "ERROR:  relation \"t\" does not exist"}}
	if _, err := failed.query("LOCK TABLE t IN ACCESS SHARE MODE;"); err == nil || errors.Is(err, errLockTimeout) || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("other psql error = %v", err)
	}
}

type scriptedSession struct {
	lines  []string
	sent   []string
	stderr string
}

func (s *scriptedSession) Send(text string) error { s.sent = append(s.sent, text); return nil }
func (s *scriptedSession) ReadLine() (string, error) {
	if len(s.lines) == 0 {
		return "", io.EOF
	}
	line := s.lines[0]
	s.lines = s.lines[1:]
	return line, nil
}
func (s *scriptedSession) Close() error   { return nil }
func (s *scriptedSession) Stderr() string { return s.stderr }

func TestCaptureRefusesWhileAMigrationHoldsTheLiveLock(t *testing.T) {
	d := &fakeDocker{t: t}
	e := testEngine(t, d)
	e.liveLockPath = t.TempDir() + "/dokploy-live.lock"
	held, err := tryLock(e.liveLockPath, true)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
	var forkErr *Error
	if !errors.As(err, &forkErr) || forkErr.Code != "migration_in_progress" || len(d.entries()) != 0 {
		t.Fatalf("capture during a migration = %v, docker calls %v", err, d.entries())
	}
	held.Release()
	d.failAt = "prepare"
	if _, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second}); err == nil || !strings.Contains(err.Error(), "prepare") {
		t.Fatalf("capture after the migration released its lock = %v", err)
	}
}

func TestCaptureKeepsTheFreezeRecordWhenUnpauseFails(t *testing.T) {
	d := &fakeDocker{t: t, failAt: "unpause"}
	e := testEngine(t, d)
	if _, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second}); err == nil || !strings.Contains(err.Error(), "unpause") {
		t.Fatalf("capture with a failing unpause = %v", err)
	}
	entries, _ := os.ReadDir(e.dir + "/freezes")
	found := false
	for _, entry := range entries {
		found = found || strings.HasSuffix(entry.Name(), ".json")
	}
	if !found {
		t.Fatal("the freeze record was removed although a writer may still be paused; nothing could thaw it later")
	}
}

func TestReserveRefusesANameAnotherForkIsCreating(t *testing.T) {
	e := testEngine(t, &fakeDocker{t: t})
	if err := e.reserve(context.Background(), "try"); err != nil {
		t.Fatal(err)
	}
	err := e.reserve(context.Background(), "try")
	var forkErr *Error
	if !errors.As(err, &forkErr) || forkErr.Code != "fork_exists" || !strings.Contains(err.Error(), "being created") {
		t.Fatalf("second reservation = %v", err)
	}
	os.WriteFile(e.forkDir("try")+"/reserved", []byte(`{"pid": 999999999}`), 0o600)
	if err := e.reserve(context.Background(), "try"); err == nil || !strings.Contains(err.Error(), "bort discard try") {
		t.Fatalf("reservation over an interrupted fork = %v", err)
	}
}

func TestGarbageCollectionWaitsForAClone(t *testing.T) {
	e := testEngine(t, &fakeDocker{t: t})
	record := CaptureRecord{APIVersion: captureAPIVersion, ID: "c-1", SourceProject: "shop", Status: captureReady, Implicit: true}
	if err := e.writeCapture(record); err != nil {
		t.Fatal(err)
	}
	capture, lock, err := e.lockReadyCapture("c-1")
	if err != nil || capture.ID != "c-1" {
		t.Fatalf("lockReadyCapture = %v, %v", capture, err)
	}
	if e.gcCapture(context.Background(), "c-1") {
		t.Fatal("garbage collection removed a capture while a fork held its shared lock")
	}
	lock.Release()
	if !e.gcCapture(context.Background(), "c-1") {
		t.Fatal("garbage collection kept an unreferenced, unlocked implicit capture")
	}
	if _, _, err := e.lockReadyCapture("c-1"); err == nil {
		t.Fatal("a removed capture was handed to a fork")
	}
}
