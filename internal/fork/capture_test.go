//go:build !windows

package fork

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	// rsyncExits is the exit code of the nth rsync, counted from 1.
	rsyncExits map[int]int
	// lockTimeouts makes the first n LOCK TABLE statements time out.
	lockTimeouts int
	// roleChanges makes the first n role listings after the thaw differ
	// from the snapshot's.
	roleChanges int
	// lost is a line that lostFrom, one of the inventory queries, returns in
	// the snapshot but not in the copy.
	lostFrom, lost string
	// unpauseErr is what every unpause fails with.
	unpauseErr error
	// server replaces what a healthy server answers to serverQuery.
	server string
	// identity replaces what it answers to identityQuery.
	identity string
	onPause  func()
	onDump   func()
	onEnd    func()
	// newTable and newExtension appear between the locks and the snapshot.
	newTable, newExtension bool
	// blocked makes the monitor see a blocked query from the first
	// dump on, and monitorDies makes its session fail to end the capture.
	blocked, monitorDies bool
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
	case args[0] == "volume":
		// Its owner label holds the state directory, which is named after the test.
		return "volume"
	case args[0] == "run" && args[1] == "-d" && strings.Contains(joined, "sleep"):
		return "helper"
	case strings.Contains(joined, "rsync"):
		return "rsync"
	case strings.Contains(joined, "pg_dumpall"):
		return "pg_dumpall"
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
	if step == "pg_dump" && f.onDump != nil {
		f.onDump()
	}
	if strings.Contains(strings.Join(args, " "), "pg_terminate_backend") {
		f.record("end-sessions")
	}
	if step == f.failAt || step == "rsync" && f.failAt == "rsync2" && f.count("rsync") > 1 {
		return nil, fmt.Errorf("injected failure at %s", step)
	}
	if code := f.rsyncExits[f.count("rsync")]; step == "rsync" && code != 0 {
		return nil, fmt.Errorf("docker exec rsync: %w", exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run())
	}
	if step == "unpause" && f.unpauseErr != nil {
		return nil, f.unpauseErr
	}
	joined := strings.Join(args, " ")
	switch {
	case step == "helper":
		return []byte("helper-id\n"), nil
	case strings.Contains(joined, serverQuery):
		if f.server == "unreadable" {
			return nil, errors.New("injected failure at serverQuery")
		}
		if f.server != "" {
			return []byte(f.server), nil
		}
		return []byte("free|90\nlocks|3200\n"), nil
	case strings.Contains(joined, identityQuery):
		if f.identity != "" {
			return []byte(f.identity), nil
		}
		return []byte("true|170000\n"), nil
	case strings.Contains(joined, databasesQuery):
		return []byte("template1\nshop\n"), nil
	case f.lost != "" && strings.Contains(joined, f.lostFrom) && strings.Contains(joined, " db-id "):
		return []byte(f.lost + "\n"), nil
	case strings.Contains(joined, rolesQuery) && f.roleChanges > 0:
		f.roleChanges--
		return []byte("role new\n"), nil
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
	began   bool
	pending []string
	stderr  string
	closed  bool
}

func (p *fakePsql) Send(text string) error {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	sql, marker := strings.Join(lines[:len(lines)-1], "\n"), strings.TrimPrefix(lines[len(lines)-1], `\echo `)
	// The first SELECT in the transaction takes the snapshot, so it must be
	// the export during the freeze.
	if p.began && strings.Contains(sql, "SELECT") {
		if !strings.HasPrefix(sql, "SELECT pg_export_snapshot()") {
			p.f.t.Errorf("a query took the snapshot before the freeze: %s", sql)
		}
		p.began = false
	}
	switch {
	case strings.Contains(sql, "pg_blocking_pids"):
		count := "0"
		if p.f.blocked && p.f.count("pg_dump") > 0 {
			count = "1"
		}
		p.pending = append(p.pending, count)
	case strings.HasPrefix(sql, "SELECT pg_terminate_backend"):
		p.f.record("monitor-ends-sessions")
		if p.f.onEnd != nil {
			p.f.onEnd()
		}
		if p.f.monitorDies {
			p.closed = true
			return nil
		}
	case strings.HasPrefix(sql, "LOCK TABLE"):
		p.f.record("lock")
		if p.f.lockTimeouts > 0 {
			p.f.lockTimeouts--
			p.stderr = "ERROR:  canceling statement due to lock timeout"
			p.closed = true
			return nil
		}
	case p.f.lost != "" && strings.HasPrefix(sql, strings.TrimSpace(p.f.lostFrom)):
		p.pending = append(p.pending, p.f.lost)
	case strings.HasPrefix(sql, databasesQuery):
		p.pending = append(p.pending, "template1", "shop")
	case strings.HasPrefix(sql, strings.TrimSpace(extensionsQuery)):
		if p.f.newExtension && p.f.count("pause") > 0 {
			p.pending = append(p.pending, "citext belongs to role dev")
		}
	case strings.HasPrefix(sql, "SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class"):
		p.pending = append(p.pending, "public.items")
		if p.f.newTable && p.f.count("pause") > 0 {
			p.pending = append(p.pending, "public.newer")
		}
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
		p.began = true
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
					len(record.Backends) == 1 && record.Backends[0].Container == "db-id" && strings.HasPrefix(record.Backends[0].ApplicationName, "bort-capture-")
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
	order := []string{"helper", "rsync", "begin", "lock", "begin", "lock", "pause", "export", "export", "rsync", "unpause", "pg_dumpall", "pg_dump", "commit", "pg_dump", "commit", "prepare"}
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
	for _, failAt := range []string{"pause", "export", "rsync2", "pg_dumpall", "pg_dump"} {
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
			// The fake counts a session that dies at the export as closed.
			want := d.count("psql-open")
			if failAt == "export" {
				want--
			}
			if d.count("psql-close") != want {
				t.Fatalf("a Postgres session of the capture was left open: %v", log)
			}
		})
	}
}

func TestCaptureAllowsSkippedFilesOnlyWhileWritersRun(t *testing.T) {
	for _, test := range []struct {
		pass, code int
		want       string
	}{
		{1, 24, "injected failure at prepare"},
		{1, 23, "injected failure at prepare"},
		{1, 11, "first copy pass"},
		{2, 24, "second copy pass"},
		{2, 23, "second copy pass"},
	} {
		d := &fakeDocker{t: t, failAt: "prepare", rsyncExits: map[int]int{test.pass: test.code}}
		e := testEngine(t, d)
		reported := false
		e.progress = func(event Event) {
			reported = reported || strings.Contains(event.Message, fmt.Sprintf("exit status %d", test.code))
		}
		_, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("rsync exit %d in pass %d = %v, want %q", test.code, test.pass, err, test.want)
		}
		if want := test.pass == 1 && test.code == 23; reported != want {
			t.Errorf("rsync exit %d in pass %d reported as progress = %t, want %t", test.code, test.pass, reported, want)
		}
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

func freezeRecords(e *Engine) []string {
	records, _ := filepath.Glob(e.dir + "/freezes/*.json")
	return records
}

func TestCaptureFailsButLeavesNoFreezeRecordWhenAWriterIsGone(t *testing.T) {
	for _, message := range []string{"Error response from daemon: No such container: writer-id", "Error response from daemon: Container writer-id is not paused"} {
		e := testEngine(t, &fakeDocker{t: t, unpauseErr: errors.New(message)})
		_, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
		var forkErr *Error
		if !errors.As(err, &forkErr) || forkErr.Code != "writer_not_frozen" || !strings.Contains(err.Error(), "writer") {
			t.Fatalf("%s: capture = %v, want writer_not_frozen: the writer may have written during the copy", message, err)
		}
		if left := freezeRecords(e); len(left) != 0 {
			t.Fatalf("%s: freeze record left although nothing is paused: %v", message, left)
		}
	}
}

func TestReapKeepsARecordUntilNothingIsPaused(t *testing.T) {
	d := &fakeDocker{t: t, unpauseErr: errors.New("Cannot connect to the Docker daemon")}
	e := testEngine(t, d)
	if err := writeJSONAtomic(e.freezePath("c-old"), FreezeRecord{APIVersion: freezeAPIVersion, CaptureID: "c-old", SourceProject: "shop", Containers: []string{"writer-id"}}); err != nil {
		t.Fatal(err)
	}
	e.reapFreezes(context.Background(), "")
	if len(freezeRecords(e)) != 1 {
		t.Fatal("the record was removed although the writer may still be paused")
	}
	d.unpauseErr = nil

	// Another capture of shop may have frozen the same writer.
	held, err := tryLock(e.lockPath("source-shop"), true)
	if err != nil {
		t.Fatal(err)
	}
	before := d.count("unpause")
	e.reapFreezes(context.Background(), "")
	e.reapFreezes(context.Background(), "other")
	if d.count("unpause") != before || len(freezeRecords(e)) != 1 {
		t.Fatal("reaped a record while another capture held its source lock")
	}
	e.reapFreezes(context.Background(), "shop")
	if d.count("unpause") != before+1 || len(freezeRecords(e)) != 0 {
		t.Fatalf("the lock holder did not reap its own source's record: %v", freezeRecords(e))
	}
	held.Release()

	d.unpauseErr = errors.New("Error response from daemon: No such container: writer-id")
	if err := writeJSONAtomic(e.freezePath("c-gone"), FreezeRecord{APIVersion: freezeAPIVersion, CaptureID: "c-gone", SourceProject: "shop", Containers: []string{"writer-id"}}); err != nil {
		t.Fatal(err)
	}
	e.reapFreezes(context.Background(), "")
	if len(freezeRecords(e)) != 0 {
		t.Fatal("a record for a removed container was kept")
	}
}

func TestReapKeepsARecordUntilItsSessionsEnd(t *testing.T) {
	d := &fakeDocker{t: t, failAt: "container"}
	e := testEngine(t, d)
	record := FreezeRecord{APIVersion: freezeAPIVersion, CaptureID: "c-old", SourceProject: "shop", Backends: []BackendSession{{Container: "db-id", ApplicationName: "bort-capture-c-old"}}}
	if err := writeJSONAtomic(e.freezePath("c-old"), record); err != nil {
		t.Fatal(err)
	}
	e.reapFreezes(context.Background(), "")
	if len(freezeRecords(e)) != 1 {
		t.Fatal("the record was removed although the capture's sessions may still hold locks")
	}
	d.failAt = ""
	e.reapFreezes(context.Background(), "")
	if len(freezeRecords(e)) != 0 {
		t.Fatal("the record outlived the sessions it names")
	}
}

func TestCaptureRefusesAServerItCannotCopyInFull(t *testing.T) {
	for code, server := range map[string]string{
		"postgres_tablespace":      "free|90\ntablespace|fast\n",
		"postgres_closed_database": "free|90\nclosed|archive\n",
		"postgres_alter_system":    "free|90\naltersystem|work_mem\n",
		"postgres_alter_role_all":  "free|90\nallroles|work_mem\n",
		"postgres_first_user":      "free|90\nbootstrap|postgres\n",
		// The fake server has two databases, so five connections are too few.
		"postgres_connections": "free|5\n",
		// Each has one table, so one lock is too few.
		"postgres_locks": "free|90\nlocks|1\n",
	} {
		d := &fakeDocker{t: t, server: server}
		_, _, err := testEngine(t, d).capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
		var forkErr *Error
		if !errors.As(err, &forkErr) || forkErr.Code != code || d.count("pause") != 0 {
			t.Errorf("capture = %v after %d freezes, want %s before any freeze", err, d.count("pause"), code)
		}
	}
}

func TestCaptureRefusesAnUnsupportedUserOrVersion(t *testing.T) {
	for identity, code := range map[string]string{
		"false|170000\n": "postgres_not_superuser",
		"true|100023\n":  "postgres_version",
		"true|90624\n":   "postgres_version",
	} {
		// serverQuery fails on such a server, so the refusal must come first.
		d := &fakeDocker{t: t, identity: identity, server: "unreadable"}
		_, _, err := testEngine(t, d).capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
		var forkErr *Error
		if !errors.As(err, &forkErr) || forkErr.Code != code || d.count("pause") != 0 {
			t.Errorf("capture of a server answering %q = %v, want %s", identity, err, code)
		}
	}
}

func TestCaptureEndsItsSessionsWhenItBlocksTheApp(t *testing.T) {
	for _, monitorDies := range []bool{false, true} {
		d := &fakeDocker{t: t, blocked: true, monitorDies: monitorDies}
		e := testEngine(t, d)
		e.monitorInterval = time.Millisecond
		// With no free connection on the server only the monitor's own
		// session can end the others.
		ended := "monitor-ends-sessions"
		if monitorDies {
			ended = "end-sessions"
		}
		d.failAt = "pg_dump"
		d.onDump = func() {
			for deadline := time.Now().Add(5 * time.Second); d.count(ended) == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Errorf("monitorDies=%v: nothing ended the capture's sessions", monitorDies)
					return
				}
			}
		}
		_, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
		var forkErr *Error
		if !errors.As(err, &forkErr) || forkErr.Code != "capture_lock_timeout" {
			t.Errorf("monitorDies=%v: capture that blocked the app = %v, want capture_lock_timeout", monitorDies, err)
		}
	}
}

func TestFailedDumpEndsItsSessionsBeforeForgettingThem(t *testing.T) {
	d := &fakeDocker{t: t, failAt: "pg_dump"}
	e := testEngine(t, d)
	d.onDump = func() {
		var record FreezeRecord
		if records := freezeRecords(e); len(records) != 1 || readJSON(records[0], &record) != nil || len(record.Containers) != 0 || len(record.Backends) != 1 {
			t.Errorf("freeze record during the dump = %+v, want the open sessions and no thawed writer", record)
		}
	}
	d.onEnd = func() {
		if len(freezeRecords(e)) != 1 {
			t.Error("the freeze record was removed before the sessions ended; if Bort dies in between, nothing ends them")
		}
	}
	if _, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second}); err == nil {
		t.Fatal("capture succeeded despite a failed dump")
	}
	if dumps, _ := filepath.Glob(e.dir + "/captures/*/*.dump"); len(dumps) != 0 {
		t.Errorf("the failed dump still takes up disk: %v", dumps)
	}
	if d.count("monitor-ends-sessions") != 1 || len(freezeRecords(e)) != 0 {
		t.Fatalf("a pg_dump may still hold its locks: %v", d.entries())
	}
}

func TestFailedDumpKeepsTheRecordWhenItsSessionsStay(t *testing.T) {
	d := &fakeDocker{t: t, failAt: "pg_dump", monitorDies: true}
	e := testEngine(t, d)
	// By the time the fallback connects, Docker fails too.
	d.onEnd = func() { d.failAt = "container" }
	if _, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second}); err == nil {
		t.Fatal("capture succeeded despite a failed dump")
	}
	if len(freezeRecords(e)) != 1 {
		t.Fatal("the record was removed although a pg_dump may still hold its locks")
	}
}

func TestCaptureRetriesWhenATableEscapedItsLocks(t *testing.T) {
	d := &fakeDocker{t: t, newTable: true}
	_, _, err := testEngine(t, d).capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
	// The retry sees the table from the start, so it gets past the check.
	if d.count("pause") != 2 || errors.Is(err, errServerChanged) {
		t.Fatalf("capture with a table made after the locks = %v after %d freezes, want one retry", err, d.count("pause"))
	}
}

func TestCaptureChecksExtensionsAgainInTheSnapshot(t *testing.T) {
	d := &fakeDocker{t: t, newExtension: true}
	_, _, err := testEngine(t, d).capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
	var forkErr *Error
	if !errors.As(err, &forkErr) || forkErr.Code != "postgres_extension" || d.count("pause") != 1 {
		t.Fatalf("capture with an extension made after the check = %v after %d freezes, want the retry to refuse it", err, d.count("pause"))
	}
}

func TestCaptureRefusesACopyThatDiffersFromTheSource(t *testing.T) {
	for lost, query := range map[string]string{
		"relation app.orders (owner=app)":     objectsQuery,
		"role reporter (super=f)":             rolesQuery,
		"database analytics (owner=reporter)": databaseDetailsQuery,
	} {
		d := &fakeDocker{t: t, lostFrom: query, lost: lost}
		_, _, err := testEngine(t, d).capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
		var forkErr *Error
		if !errors.As(err, &forkErr) || forkErr.Code != "copy_incomplete" || !strings.Contains(err.Error(), "missing "+lost) {
			t.Errorf("capture whose copy lacks %s = %v, want copy_incomplete naming it", lost, err)
		}
	}
}

func TestCaptureRetriesOnceWhenRolesChange(t *testing.T) {
	d := &fakeDocker{t: t, failAt: "prepare", roleChanges: 1}
	if _, _, err := testEngine(t, d).capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second}); err == nil || !strings.Contains(err.Error(), "prepare") {
		t.Fatalf("capture after one role change = %v, want the retry to reach prepare", err)
	}
	d = &fakeDocker{t: t, roleChanges: 2}
	_, _, err := testEngine(t, d).capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second})
	var forkErr *Error
	if !errors.As(err, &forkErr) || forkErr.Code != "postgres_changed" || d.count("pause") != 2 {
		t.Fatalf("capture while roles keep changing = %v after %d freezes", err, d.count("pause"))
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

func TestOlderCaptureWithoutPostgresDirectoryIsRefused(t *testing.T) {
	e := testEngine(t, &fakeDocker{t: t})
	record := CaptureRecord{APIVersion: captureAPIVersion, ID: "c-old", Status: captureReady, Stores: []CaptureStore{{Kind: kindPostgres, Databases: []CaptureDatabase{{Name: "shop"}}}}}
	if err := e.writeCapture(record); err != nil {
		t.Fatal(err)
	}
	_, lock, err := e.lockReadyCapture(record.ID)
	var problem *Error
	if lock != nil || !errors.As(err, &problem) || problem.Code != "capture_incomplete" {
		t.Fatalf("capture without PGDATA: lock %v, error %v", lock, err)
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
	if removed, _ := e.gcCapture(context.Background(), "c-1"); removed {
		t.Fatal("garbage collection removed a capture while a fork held its shared lock")
	}
	lock.Release()
	if removed, err := e.gcCapture(context.Background(), "c-1"); !removed {
		t.Fatalf("garbage collection kept an unreferenced, unlocked implicit capture: %v", err)
	}
	if _, _, err := e.lockReadyCapture("c-1"); err == nil {
		t.Fatal("a removed capture was handed to a fork")
	}
}

// volumeDocker is an engine that holds one volume per capture, labelled with
// its owner. forks maps a capture to the fork whose volume was cloned from it.
type volumeDocker struct {
	*fakeDocker
	owners, forks map[string]string
	inUse         string
	onRemove      func(id string)
	created       [][]string
}

func (d *volumeDocker) Output(ctx context.Context, args ...string) ([]byte, error) {
	if args[0] == "volume" && args[1] == "create" {
		d.created = append(d.created, args)
	}
	if args[0] != "volume" || args[1] != "ls" && args[1] != "rm" {
		return d.fakeDocker.Output(ctx, args...)
	}
	if args[1] == "rm" {
		for _, id := range args[2:] {
			if id == d.inUse {
				return nil, errors.New("volume is in use")
			}
			if _, ok := d.owners[id]; !ok {
				return nil, fmt.Errorf("no such volume: %s", id)
			}
			delete(d.owners, id)
			if d.onRemove != nil {
				d.onRemove(id)
			}
		}
		return nil, nil
	}
	filter := args[slices.Index(args, "--filter")+1]
	label, id, exact := strings.Cut(strings.TrimPrefix(filter, "label="), "=")
	if label == labelForkCapture {
		return []byte(d.forks[id] + "\n"), nil
	}
	var out string
	for _, volume := range sortedKeys(d.owners) {
		switch {
		case exact && volume == id:
			out += volume + "\n"
		case !exact && strings.Contains(args[len(args)-1], `"`+labelCaptureOwner+`"`):
			out += fmt.Sprintf("%s %q\n", volume, d.owners[volume])
		case !exact:
			out += volume + "\n"
		}
	}
	return []byte(out), nil
}

func TestPruneRemovesOnlyItsOwnUnusedCaptures(t *testing.T) {
	d := &volumeDocker{
		fakeDocker: &fakeDocker{t: t},
		owners:     map[string]string{"c-mine": "", "c-forked": "", "c-cloning": "", "c-other": ""},
		forks:      map[string]string{"c-forked": "try"},
		inUse:      "c-mine",
	}
	e := testEngine(t, d)
	for _, id := range []string{"c-mine", "c-forked", "c-cloning"} {
		if err := e.writeCapture(CaptureRecord{APIVersion: captureAPIVersion, ID: id, SourceProject: "shop", Status: captureReady}); err != nil {
			t.Fatal(err)
		}
	}
	_, cloning, err := e.lockReadyCapture("c-cloning")
	if err != nil {
		t.Fatal(err)
	}
	defer cloning.Release()

	// A capture Docker could not remove must stay findable but unusable.
	if removed, err := e.Prune(context.Background()); err == nil || len(removed) != 0 {
		t.Fatalf("prune of a volume in use = %v, %v, want an error", removed, err)
	}
	if _, lock, err := e.lockReadyCapture("c-mine"); err == nil {
		lock.Release()
		t.Fatal("a half-removed capture was handed to a fork")
	}

	d.inUse = ""
	removed, err := e.Prune(context.Background())
	if err != nil || strings.Join(removed, ",") != "c-mine" {
		t.Fatalf("second prune = %v, %v, want c-mine", removed, err)
	}
	if got := strings.Join(sortedKeys(d.owners), ","); got != "c-cloning,c-forked,c-other" {
		t.Fatalf("captures left = %s", got)
	}
	for id, want := range map[string]bool{"c-mine": false, "c-forked": true, "c-cloning": true} {
		if _, ok, err := e.readCapture(id); ok != want || err != nil {
			t.Errorf("record of %s exists = %t, %v, want %t", id, ok, err, want)
		}
	}
}

func TestPruneWorksWhenItsRecordCannotBeWritten(t *testing.T) {
	for _, inUse := range []string{"", "c-1"} {
		d := &volumeDocker{fakeDocker: &fakeDocker{t: t}, owners: map[string]string{"c-1": ""}, inUse: inUse}
		e := testEngine(t, d)
		// A directory in the record's place fails the write, as a full disk would.
		path := filepath.Join(e.captureDir("c-1"), "capture.json")
		if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		err := e.deleteCapture(context.Background(), CaptureRecord{APIVersion: captureAPIVersion, ID: "c-1", Status: captureReady})
		if failed := err != nil; failed != (inUse != "") || len(d.owners) != len(inUse)/len("c-1") {
			t.Errorf("deleteCapture with %q in use = %v, volumes left %v", inUse, err, d.owners)
		}
		if inUse != "" && !strings.Contains(err.Error(), "`bort captures prune --orphans c-1`") {
			t.Errorf("the error does not say how to finish: %v", err)
		}
		// What is left must not be offered to a fork as a ready capture.
		if _, err := os.Stat(e.captureDir("c-1")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the record outlived a removal that could not mark it: %v", err)
		}
	}
}

func TestCaptureVolumesNameTheirOwner(t *testing.T) {
	d := &volumeDocker{fakeDocker: &fakeDocker{t: t, failAt: "prepare"}, owners: map[string]string{}}
	e := testEngine(t, d)
	if _, _, err := e.capture(context.Background(), testSource(), nil, captureOptions{MaxFreeze: 10 * time.Second}); err == nil {
		t.Fatal("the injected prepare failure was ignored")
	}
	if len(d.created) != 2 {
		t.Fatalf("created volumes %v, want a copied one and a prepared one", d.created)
	}
	for _, args := range d.created {
		if joined := strings.Join(args, " "); !strings.Contains(joined, "--label bort.capture.owner=") || !strings.Contains(joined, ":"+e.dir+" ") {
			t.Errorf("volume create %v does not name the state directory", args)
		}
	}
}

func TestPruneOrphansRemovesOnlyNamedUnusedCaptures(t *testing.T) {
	d := &volumeDocker{fakeDocker: &fakeDocker{t: t}, owners: map[string]string{}, forks: map[string]string{"c-forked": "try"}}
	e := testEngine(t, d)
	live := newEngine(d, "", "engine-test", t.TempDir())
	unreadable := newEngine(d, "", "engine-test", t.TempDir())
	// A file where the captures directory belongs makes the lookup fail
	// without showing whether the record is gone.
	if err := os.MkdirAll(unreadable.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unreadable.dir, "captures"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for id, owner := range map[string]*Engine{"c-mine": e, "c-live": live} {
		if err := owner.writeCapture(CaptureRecord{APIVersion: captureAPIVersion, ID: id, Status: captureCapturing}); err != nil {
			t.Fatal(err)
		}
		d.owners[id] = owner.captureLabels(id)[labelCaptureOwner]
	}
	d.owners["c-unreadable"] = unreadable.captureLabels("c-unreadable")[labelCaptureOwner]
	d.owners["c-moved"] = "laptop:/gone/engine-test"
	d.owners["c-gone"] = "laptop:/gone/engine-test"
	d.owners["c-forked"] = "laptop:/gone/engine-test"
	d.owners["c-old"] = ""
	// A state directory that moved still records captures labelled with its
	// old path.
	if err := e.writeCapture(CaptureRecord{APIVersion: captureAPIVersion, ID: "c-renamed", Status: captureReady}); err != nil {
		t.Fatal(err)
	}
	d.owners["c-renamed"] = "laptop:/gone/engine-test"
	d.owners["c-stuck"] = "laptop:/gone/engine-test"
	d.inUse = "c-stuck"

	orphans, err := e.Orphans(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, orphan := range orphans {
		listed = append(listed, fmt.Sprintf("%s blocked=%t", orphan.ID, orphan.Blocked != ""))
	}
	if got := strings.Join(listed, ","); got != "c-forked blocked=true,c-gone blocked=false,c-moved blocked=false,c-old blocked=false,c-stuck blocked=false,c-unreadable blocked=true" {
		t.Fatalf("Orphans = %s", got)
	}

	removed, err := e.PruneOrphans(context.Background(), []string{"c-gone", "c-gone", "c-old", "c-mine", "c-live", "c-renamed", "c-forked", "c-forked", "c-unreadable", "c-stuck", "c-typo"})
	if err == nil || strings.Join(removed, ",") != "c-gone,c-old" {
		t.Fatalf("PruneOrphans = %v, %v", removed, err)
	}
	for _, want := range []string{
		"capture c-mine was kept: it is not orphaned, " + e.dir,
		"capture c-live was kept: it is not orphaned, " + live.dir,
		"capture c-renamed was kept: it is not orphaned, " + e.dir,
		"capture c-forked was kept: used by fork try",
		"capture c-unreadable was kept: its record cannot be checked",
		"remove capture c-stuck: volume is in use",
		"no volumes of a capture c-typo",
	} {
		if strings.Count(err.Error(), want) != 1 {
			t.Errorf("the error does not say once %q: %v", want, err)
		}
	}
	if got := strings.Join(sortedKeys(d.owners), ","); got != "c-forked,c-live,c-mine,c-moved,c-renamed,c-stuck,c-unreadable" {
		t.Fatalf("captures left = %s", got)
	}
}

func TestPruneOrphansKeepsACaptureAForkStartedUsing(t *testing.T) {
	d := &volumeDocker{fakeDocker: &fakeDocker{t: t}, owners: map[string]string{"c-1": "", "c-2": ""}, forks: map[string]string{}}
	d.onRemove = func(string) { d.forks["c-2"] = "try" }
	removed, err := testEngine(t, d).PruneOrphans(context.Background(), []string{"c-1", "c-2"})
	if err == nil || strings.Join(removed, ",") != "c-1" || !strings.Contains(err.Error(), "used by fork try") {
		t.Fatalf("PruneOrphans = %v, %v, want c-2 kept for the fork", removed, err)
	}
}

func TestDiscardLeavesAForkThatIsBeingCreated(t *testing.T) {
	e := testEngine(t, &fakeDocker{t: t})
	lock, err := e.lockFork("try")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(e.forkRecordPath("try"), ForkRecord{APIVersion: forkAPIVersion, Name: "try", Endpoint: e.endpoint}); err != nil {
		t.Fatal(err)
	}
	var forkErr *Error
	if _, err := e.Discard(context.Background(), "try", false); !errors.As(err, &forkErr) || forkErr.Code != "fork_busy" {
		t.Fatalf("discard during creation = %v, want fork_busy", err)
	}
	if _, ok, _ := e.readFork("try"); !ok {
		t.Fatal("discard removed a fork that is being created")
	}
	if _, err := e.Fork(context.Background(), ForkOptions{Name: "try", Path: t.TempDir()}); !errors.As(err, &forkErr) || forkErr.Code != "fork_busy" {
		t.Fatalf("second fork during creation = %v, want fork_busy", err)
	}
	lock.Release()
	if _, err := e.Discard(context.Background(), "try", false); err != nil {
		t.Fatalf("discard after creation ended: %v", err)
	}
}

func TestDiscardReportsACaptureItCouldNotRemove(t *testing.T) {
	d := &volumeDocker{fakeDocker: &fakeDocker{t: t}, owners: map[string]string{"c-1": ""}, inUse: "c-1"}
	e := testEngine(t, d)
	if err := e.writeCapture(CaptureRecord{APIVersion: captureAPIVersion, ID: "c-1", Status: captureReady, Implicit: true}); err != nil {
		t.Fatal(err)
	}
	record := ForkRecord{APIVersion: forkAPIVersion, Name: "try", Endpoint: e.endpoint, State: StateInfo{CaptureID: "c-1"}}
	if err := writeJSONAtomic(e.forkRecordPath("try"), record); err != nil {
		t.Fatal(err)
	}
	result, err := e.Discard(context.Background(), "try", false)
	if err != nil || result.CaptureRemoved != "" || !strings.Contains(result.CaptureError, "volume is in use; run `bort captures prune` to retry") {
		t.Fatalf("Discard = %+v, %v", result, err)
	}
}
