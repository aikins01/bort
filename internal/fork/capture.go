//go:build !windows

package fork

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aikins01/bort/internal/pgdump"
)

type captureOptions struct {
	MaxFreeze             time.Duration
	AcceptExternalWriters bool
	Implicit              bool
}

// freezeGrace is how long past --max-freeze the watchdog waits before it
// thaws on its own, so Bort's own deadline handling runs first.
const freezeGrace = 5 * time.Second

// lockRetrySchedule spaces retries after a Postgres lock timeout. Nothing is
// frozen while waiting, so retries cost production nothing.
var lockRetrySchedule = []time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Second}

var errRedisSaveReplaced = errors.New("an automatic Redis save replaced the capture's RDB file before it was copied")

func newCaptureID() string {
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return "c-" + hex.EncodeToString(buf)
}

// captureVolumes lists the named volumes the running services mount, except
// store data volumes, which are captured logically.
func captureVolumes(src *sourceProject, anonymous map[string]bool, id string) []CaptureVolume {
	seen := map[string]bool{}
	var volumes []CaptureVolume
	for _, name := range sortedKeys(src.Services) {
		service := src.Services[name]
		skip := service.DataTarget
		for _, mount := range service.Mounts {
			if mount.Type != "volume" || mount.Name == "" || anonymous[mount.Name] || mount.Target == skip || seen[mount.Name] {
				continue
			}
			seen[mount.Name] = true
			volumes = append(volumes, CaptureVolume{Key: mount.Name, Source: mount.Name})
		}
	}
	for i := range volumes {
		volumes[i].Capture = fmt.Sprintf("bort-cap-%s-v%d", id, i)
	}
	return volumes
}

// capture takes an aligned capture of src and prepares it, retrying once if
// an automatic Redis save raced the copy. It returns the capture's shared
// lock, held since before the capture record existed, so garbage collection
// never sees the capture unlocked before the caller clones it.
func (e *Engine) capture(ctx context.Context, src *sourceProject, anonymous map[string]bool, opts captureOptions) (CaptureRecord, *fileLock, error) {
	if err := e.checkLiveLock(); err != nil {
		return CaptureRecord{}, nil, err
	}
	e.reapFreezes(ctx)
	var refused []string
	for _, name := range sortedKeys(src.Services) {
		service := src.Services[name]
		if service.Status != "paused" {
			continue
		}
		// The scan predates the reap above, which may have thawed it.
		if out, err := e.docker.Output(ctx, "inspect", "-f", "{{.State.Status}}", service.ContainerID); err == nil && strings.TrimSpace(string(out)) == "running" {
			service.Status = "running"
			continue
		}
		refused = append(refused, name)
	}
	if len(refused) > 0 {
		return CaptureRecord{}, nil, refuse("writer_paused", "services %s in %s are already paused, possibly by another capture; unpause them before forking", strings.Join(refused, ", "), src.Name)
	}
	for attempt := 0; ; attempt++ {
		record, lock, err := e.captureOnce(ctx, src, anonymous, opts)
		if errors.Is(err, errRedisSaveReplaced) && attempt == 0 {
			e.phase("capture.retry", "retrying the capture once: "+err.Error())
			continue
		}
		return record, lock, err
	}
}

func (e *Engine) captureOnce(ctx context.Context, src *sourceProject, anonymous map[string]bool, opts captureOptions) (CaptureRecord, *fileLock, error) {
	id := newCaptureID()
	lock, err := tryLock(e.lockPath("capture-"+id), false)
	if err != nil {
		return CaptureRecord{}, nil, err
	}
	record, err := e.captureLocked(ctx, id, src, anonymous, opts)
	if err != nil {
		lock.Release()
		_ = os.Remove(e.lockPath("capture-" + id))
		return CaptureRecord{}, nil, err
	}
	return record, lock, nil
}

func (e *Engine) captureLocked(ctx context.Context, id string, src *sourceProject, anonymous map[string]bool, opts captureOptions) (CaptureRecord, error) {
	record := CaptureRecord{
		APIVersion:    captureAPIVersion,
		ID:            id,
		SourceProject: src.Name,
		Status:        captureCapturing,
		Implicit:      opts.Implicit,
		CreatedAt:     e.now().UTC(),
		Volumes:       captureVolumes(src, anonymous, id),
	}
	if !opts.AcceptExternalWriters {
		for _, volume := range record.Volumes {
			if users := src.externalUsers[volume.Source]; len(users) > 0 {
				return CaptureRecord{}, refuse("external_writers", "volume %s is also mounted by %s outside %s, which Bort cannot freeze; pass --accept-external-writers to copy it anyway", volume.Source, strings.Join(users, ", "), src.Name)
			}
		}
	}
	if err := os.MkdirAll(e.captureDir(id), 0o700); err != nil {
		return CaptureRecord{}, err
	}
	if err := e.writeCapture(record); err != nil {
		return CaptureRecord{}, err
	}
	e.emit(Event{Event: "phase", Phase: "capture", Capture: id, Message: fmt.Sprintf("capturing %s as %s", src.Name, id)})
	if err := e.runCapture(ctx, src, &record, opts); err != nil {
		record.Status = captureFailed
		record.Error = err.Error()
		_ = e.writeCapture(record)
		e.removeCaptureResources(context.WithoutCancel(ctx), id)
		return CaptureRecord{}, err
	}
	record.Status = captureReady
	if err := e.writeCapture(record); err != nil {
		return CaptureRecord{}, err
	}
	return record, nil
}

// pgCapture is one Postgres store's open capture transaction.
type pgCapture struct {
	service *sourceService
	session *pgSession
	pid     int
	app     string
	cleanup func()
	done    bool
}

func (p *pgCapture) close() {
	if !p.done {
		p.session.close()
		p.done = true
	}
	if p.cleanup != nil {
		p.cleanup()
		p.cleanup = nil
	}
}

type redisCapture struct {
	service    *sourceService
	dir        string
	dbfilename string
	appendonly bool
	lastSave   int64
}

func (e *Engine) runCapture(ctx context.Context, src *sourceProject, record *CaptureRecord, opts captureOptions) error {
	labels := map[string]string{labelCapture: record.ID}
	var writers, pgServices, redisServices []*sourceService
	for _, name := range sortedKeys(src.Services) {
		service := src.Services[name]
		switch service.Kind {
		case kindPostgres:
			pgServices = append(pgServices, service)
		case kindRedis:
			redisServices = append(redisServices, service)
		default:
			writers = append(writers, service)
		}
	}

	// First copy pass while production runs. The helper is started now so
	// its start-up stays out of the freeze.
	helper := ""
	if len(record.Volumes) > 0 {
		args := []string{"run", "-d", "--rm", "--network", "none", "--label", labelCapture + "=" + record.ID}
		for i, volume := range record.Volumes {
			if err := e.createVolume(ctx, volume.Capture, labels); err != nil {
				return err
			}
			args = append(args, "-v", volume.Source+":/src/"+strconv.Itoa(i)+":ro", "-v", volume.Capture+":/dst/"+strconv.Itoa(i))
		}
		args = append(args, "--entrypoint", "sleep", rsyncImage, "infinity")
		out, err := e.docker.Output(ctx, args...)
		if err != nil {
			return fmt.Errorf("start the capture helper: %w", err)
		}
		helper = strings.TrimSpace(string(out))
		defer func() { _, _ = e.docker.Output(context.WithoutCancel(ctx), "rm", "-f", helper) }()
		record.Reflink = e.probeReflink(ctx, helper)
		e.phase("capture.first-pass", fmt.Sprintf("copying %d volume(s) while %s runs", len(record.Volumes), src.Name))
		if err := e.copyPass(ctx, helper, len(record.Volumes)); err != nil {
			return fmt.Errorf("first copy pass: %w", err)
		}
	}

	// Postgres locks, still while production runs. On every return path
	// Bort ends its own sessions first and only then releases the watchdog,
	// so a kill in between still leaves the watchdog to end them.
	var pgs []*pgCapture
	var watchdog *watchdogHandle
	thawFailed := false
	defer func() {
		for _, pg := range pgs {
			pg.close()
		}
		if thawFailed {
			watchdog.abandon()
		} else {
			watchdog.done()
		}
	}()
	for _, service := range pgServices {
		pg, err := e.openPgCapture(ctx, service, record.ID)
		if err != nil {
			return err
		}
		pgs = append(pgs, pg)
	}
	var rediss []*redisCapture
	for _, service := range redisServices {
		rc, err := e.prepareRedisCapture(ctx, service)
		if err != nil {
			return err
		}
		rediss = append(rediss, rc)
	}

	// Arm the watchdog, then freeze the writers.
	freeze := FreezeRecord{APIVersion: freezeAPIVersion, CaptureID: record.ID, Endpoint: e.endpoint, Deadline: e.now().Add(opts.MaxFreeze + freezeGrace).UTC()}
	for _, writer := range writers {
		freeze.Containers = append(freeze.Containers, writer.ContainerID)
	}
	for _, pg := range pgs {
		creds := pg.service.pgCreds()
		freeze.Backends = append(freeze.Backends, BackendSession{Container: pg.service.ContainerID, PID: pg.pid, ApplicationName: pg.app, User: creds.User, Database: creds.Database})
	}
	freeze.BortPID = os.Getpid()
	freezePath := e.freezePath(record.ID)
	if err := writeJSONAtomic(freezePath, freeze); err != nil {
		return err
	}
	defer func() {
		if !thawFailed {
			_ = os.Remove(freezePath)
			_ = os.Remove(freezePath + ".log")
		}
	}()
	watchdog, err := e.armWatchdog(freezePath)
	if err != nil {
		return err
	}
	freeze.WatchdogPID = watchdog.pid()
	if err := writeJSONAtomic(freezePath, freeze); err != nil {
		return err
	}

	e.phase("capture.freeze", fmt.Sprintf("pausing %d writer(s)", len(writers)))
	frozen := false
	// thaw unpauses each writer on its own, so one that already runs does
	// not stop the others. Only when all run does the watchdog stand down;
	// otherwise the freeze record stays and the watchdog is abandoned, so it
	// thaws them itself.
	thaw := func() error {
		if !frozen {
			return nil
		}
		frozen = false
		var errs []error
		for _, id := range freeze.Containers {
			if _, err := e.docker.Output(context.WithoutCancel(ctx), "unpause", id); err != nil && !strings.Contains(err.Error(), "is not paused") {
				errs = append(errs, err)
			}
		}
		if err := errors.Join(errs...); err != nil {
			thawFailed = true
			return err
		}
		watchdog.thawed()
		return nil
	}
	defer func() { _ = thaw() }()
	if len(freeze.Containers) > 0 {
		frozen = true
		if _, err := e.docker.Output(ctx, append([]string{"pause"}, freeze.Containers...)...); err != nil {
			return fmt.Errorf("pause writers: %w", err)
		}
	}
	frozenAt := e.now()
	record.FrozenAt = frozenAt.UTC()

	// Fix the moment.
	for i, pg := range pgs {
		rows, err := pg.session.query("SELECT pg_export_snapshot() || '|' || pg_current_wal_lsn();")
		if err != nil || len(rows) != 1 {
			return fmt.Errorf("export the Postgres snapshot for %s: %v", pg.service.Name, err)
		}
		snapshot, lsn, _ := strings.Cut(rows[0], "|")
		record.Stores = append(record.Stores, CaptureStore{Service: pg.service.Name, Kind: kindPostgres, ImageID: pg.service.ImageID, Target: pg.service.DataTarget, Snapshot: snapshot, WALLSN: lsn, Capture: fmt.Sprintf("bort-cap-%s-pg%d", record.ID, i)})
	}
	for i, rc := range rediss {
		if _, err := e.redis(ctx, rc.service, "BGSAVE"); err != nil {
			return fmt.Errorf("start the Redis save for %s: %w", rc.service.Name, err)
		}
		record.Stores = append(record.Stores, CaptureStore{Service: rc.service.Name, Kind: kindRedis, ImageID: rc.service.ImageID, Target: rc.service.DataTarget, Capture: fmt.Sprintf("bort-cap-%s-redis%d", record.ID, i)})
	}

	if e.freezeHold > 0 {
		if err := e.sleep(ctx, e.freezeHold); err != nil {
			return err
		}
	}

	// Second copy pass, within the freeze deadline.
	if helper != "" {
		passCtx, cancel := context.WithDeadline(ctx, frozenAt.Add(opts.MaxFreeze))
		err := e.copyPass(passCtx, helper, len(record.Volumes))
		cancel()
		if err != nil {
			if errors.Is(passCtx.Err(), context.DeadlineExceeded) {
				return refuse("freeze_exceeded", "the second copy pass did not finish within --max-freeze %s, so the writers were thawed; raise --max-freeze or move bulky data out of the frozen volumes", opts.MaxFreeze)
			}
			return fmt.Errorf("second copy pass: %w", err)
		}
	}
	thawErr := thaw()
	record.FreezeMs = e.now().Sub(frozenAt).Milliseconds()
	var after FreezeRecord
	if readJSON(freezePath, &after) == nil && after.ThawedBy != "" {
		return errWatchdogThawed
	}
	if thawErr != nil {
		return fmt.Errorf("unpause writers: %w", thawErr)
	}
	e.phase("capture.thaw", fmt.Sprintf("writers resumed after %d ms", record.FreezeMs))

	// After the thaw: dump each Postgres from its exported snapshot.
	for i, pg := range pgs {
		store := &record.Stores[i]
		store.Dump = filepath.Join(e.captureDir(record.ID), "pg-"+safeSegment(pg.service.Name)+".dump")
		if err := e.dumpPostgres(ctx, pg, store.Snapshot, store.Dump); err != nil {
			return err
		}
	}
	for i, rc := range rediss {
		store := &record.Stores[len(pgs)+i]
		lastSave, err := e.finishRedisCapture(ctx, rc, filepath.Join(e.captureDir(record.ID), "redis-"+safeSegment(rc.service.Name)+".rdb"))
		if err != nil {
			return err
		}
		store.Dump = filepath.Join(e.captureDir(record.ID), "redis-"+safeSegment(rc.service.Name)+".rdb")
		store.LastSave = lastSave
	}
	for _, pg := range pgs {
		pg.close()
	}

	if err := e.prepare(ctx, src, record, rediss); err != nil {
		return err
	}
	record.SizeBytes = e.measureVolumes(ctx, record)
	return nil
}

func (e *Engine) copyPass(ctx context.Context, helper string, count int) error {
	var wg sync.WaitGroup
	errs := make([]error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			args := append([]string{"exec", helper}, rsyncArgs("/src/"+strconv.Itoa(i)+"/", "/dst/"+strconv.Itoa(i)+"/")...)
			errs[i] = e.docker.Run(ctx, nil, nil, args...)
		}(i)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// probeReflink tries a copy-on-write copy inside the helper, which on a Mac
// runs inside the Docker VM. Without reflink every clone is a full copy.
func (e *Engine) probeReflink(ctx context.Context, helper string) bool {
	err := e.docker.Run(ctx, nil, nil, "exec", helper, "sh", "-c", "f=/dst/0/.bort-reflink; : > $f && cp --reflink=always $f $f.2; rc=$?; rm -f $f $f.2; exit $rc")
	return err == nil
}

func (e *Engine) openPgCapture(ctx context.Context, service *sourceService, captureID string) (*pgCapture, error) {
	creds := service.pgCreds()
	app := "bort-capture-" + captureID
	for attempt := 0; ; attempt++ {
		args := []string{"exec", "-i"}
		cleanup := func() {}
		if creds.Password != "" {
			path, done, err := stagePgpass(ctx, e.docker, service.ContainerID, e.dir, creds.Password)
			if err != nil {
				return nil, err
			}
			cleanup = func() { _ = done() }
			args = append(args, "-e", "PGPASSFILE="+path)
		}
		args = append(args, service.ContainerID, "psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-U", creds.User, "-d", creds.Database)
		raw, err := e.docker.session(ctx, args...)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("open a Postgres session in %s: %w", service.Name, err)
		}
		pg := &pgCapture{service: service, session: &pgSession{s: raw}, app: app, cleanup: cleanup}
		err = pg.lock()
		if err == nil {
			return pg, nil
		}
		pg.close()
		if !errors.Is(err, errLockTimeout) {
			return nil, fmt.Errorf("lock tables in %s: %w", service.Name, err)
		}
		if attempt >= len(lockRetrySchedule) {
			blockers := e.pgBlockers(ctx, service)
			return nil, refuse("capture_lock_timeout", "could not lock the tables in %s after %d attempts; blocked by: %s", service.Name, attempt+1, blockers)
		}
		wait := jitter(lockRetrySchedule[attempt])
		e.phase("capture.lock-retry", fmt.Sprintf("tables in %s are locked; retrying in %s", service.Name, wait.Round(time.Second)))
		if err := e.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// lock lists the tables outside any transaction, then opens a REPEATABLE
// READ transaction that locks them all before its first SELECT. The
// snapshot is taken by the first SELECT, during the freeze, while these
// locks keep DDL from changing the tables before pg_dump reads them.
func (p *pgCapture) lock() error {
	if _, err := p.session.query(fmt.Sprintf("SET application_name = %s; SET idle_in_transaction_session_timeout = 0; SET lock_timeout = '2s';", quoteLiteral(p.app))); err != nil {
		return err
	}
	rows, err := p.session.query("SELECT pg_backend_pid();")
	if err != nil || len(rows) != 1 {
		return fmt.Errorf("read the backend PID: %v", err)
	}
	p.pid, _ = strconv.Atoi(rows[0])
	tables, err := p.session.query(`SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%' ORDER BY 1;`)
	if err != nil {
		return err
	}
	if _, err := p.session.query("BEGIN ISOLATION LEVEL REPEATABLE READ;"); err != nil {
		return err
	}
	if len(tables) > 0 {
		if _, err := p.session.query("LOCK TABLE " + strings.Join(tables, ", ") + " IN ACCESS SHARE MODE;"); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) pgBlockers(ctx context.Context, service *sourceService) string {
	creds := service.pgCreds()
	out, err := e.docker.Output(ctx, "exec", service.ContainerID, "psql", "-X", "-q", "-A", "-t", "-U", creds.User, "-d", creds.Database, "-c",
		`SELECT DISTINCT a.pid || ' (' || coalesce(nullif(a.application_name, ''), a.usename) || '): ' || left(regexp_replace(a.query, '\s+', ' ', 'g'), 120) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid JOIN pg_class c ON c.oid = l.relation WHERE l.granted AND l.mode = 'AccessExclusiveLock' AND c.relkind IN ('r', 'p') AND a.pid <> pg_backend_pid()`)
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	if lines := trimLines(out); len(lines) > 0 {
		return strings.Join(lines, "; ")
	}
	return "no session holds an exclusive table lock any more"
}

func (e *Engine) dumpPostgres(ctx context.Context, pg *pgCapture, snapshot, path string) error {
	e.phase("capture.dump", "dumping "+pg.service.Name+" from the exported snapshot")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := pgDump(ctx, e.docker, pg.service.ContainerID, pg.service.pgCreds(), snapshot, e.dir, file); err != nil {
		return fmt.Errorf("dump %s: %w", pg.service.Name, err)
	}
	if _, err := pg.session.query("COMMIT;"); err != nil {
		return fmt.Errorf("end the capture transaction in %s: %w", pg.service.Name, err)
	}
	return file.Sync()
}

func (e *Engine) redis(ctx context.Context, service *sourceService, args ...string) (string, error) {
	out, err := e.docker.Output(ctx, append([]string{"exec", service.ContainerID, "redis-cli"}, args...)...)
	text := strings.TrimSpace(string(out))
	if err == nil && (strings.HasPrefix(text, "ERR") || strings.HasPrefix(text, "NOAUTH")) {
		err = errors.New(text)
	}
	if err != nil && strings.Contains(err.Error(), "NOAUTH") {
		return "", refuse("redis_auth", "Redis in %s requires a password; release 1 captures Redis without AUTH only", service.Name)
	}
	return text, err
}

func redisInfo(text string) map[string]string {
	info := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			info[key] = value
		}
	}
	return info
}

// prepareRedisCapture waits for any background save to finish and records
// LASTSAVE, so the capture's own save can be told apart.
func (e *Engine) prepareRedisCapture(ctx context.Context, service *sourceService) (*redisCapture, error) {
	rc := &redisCapture{service: service}
	for _, key := range []string{"dir", "dbfilename", "appendonly"} {
		out, err := e.redis(ctx, service, "CONFIG", "GET", key)
		if err != nil {
			return nil, fmt.Errorf("read Redis %s in %s: %w", key, service.Name, err)
		}
		lines := trimLines([]byte(out))
		if len(lines) != 2 {
			return nil, fmt.Errorf("read Redis %s in %s: unexpected reply %q", key, service.Name, out)
		}
		switch key {
		case "dir":
			rc.dir = lines[1]
		case "dbfilename":
			rc.dbfilename = lines[1]
		case "appendonly":
			rc.appendonly = lines[1] == "yes"
		}
	}
	deadline := e.now().Add(60 * time.Second)
	for {
		out, err := e.redis(ctx, service, "INFO", "persistence")
		if err != nil {
			return nil, err
		}
		// BGSAVE refuses while any child runs, including an AOF rewrite.
		if info := redisInfo(out); info["rdb_bgsave_in_progress"] != "1" && info["aof_rewrite_in_progress"] != "1" {
			break
		}
		if e.now().After(deadline) {
			return nil, refuse("redis_busy", "Redis in %s was still saving after 60s", service.Name)
		}
		if err := e.sleep(ctx, 200*time.Millisecond); err != nil {
			return nil, err
		}
	}
	out, err := e.redis(ctx, service, "LASTSAVE")
	if err != nil {
		return nil, err
	}
	rc.lastSave, _ = strconv.ParseInt(out, 10, 64)
	return rc, nil
}

// finishRedisCapture waits for the capture's BGSAVE, copies the RDB file and
// checks that no later save replaced it before the copy.
func (e *Engine) finishRedisCapture(ctx context.Context, rc *redisCapture, path string) (int64, error) {
	deadline := e.now().Add(10 * time.Minute)
	var saved int64
	for {
		out, err := e.redis(ctx, rc.service, "INFO", "persistence")
		if err != nil {
			return 0, err
		}
		info := redisInfo(out)
		saved, _ = strconv.ParseInt(info["rdb_last_save_time"], 10, 64)
		// BGSAVE replied only after forking its child, so the first poll
		// that sees no save in progress means ours finished.
		if info["rdb_bgsave_in_progress"] != "1" {
			if info["rdb_last_bgsave_status"] != "ok" {
				return 0, fmt.Errorf("the Redis save in %s failed", rc.service.Name)
			}
			break
		}
		if e.now().After(deadline) {
			return 0, fmt.Errorf("the Redis save in %s did not finish", rc.service.Name)
		}
		if err := e.sleep(ctx, 100*time.Millisecond); err != nil {
			return 0, err
		}
	}
	if _, err := e.docker.Output(ctx, "cp", rc.service.ContainerID+":"+strings.TrimRight(rc.dir, "/")+"/"+rc.dbfilename, path); err != nil {
		return 0, fmt.Errorf("copy the Redis save from %s: %w", rc.service.Name, err)
	}
	out, err := e.redis(ctx, rc.service, "LASTSAVE")
	if err != nil {
		return 0, err
	}
	if now, _ := strconv.ParseInt(out, 10, 64); now != saved {
		return 0, errRedisSaveReplaced
	}
	return saved, nil
}

func (e *Engine) measureVolumes(ctx context.Context, record *CaptureRecord) int64 {
	var names []string
	for _, volume := range record.Volumes {
		names = append(names, volume.Capture)
	}
	for _, store := range record.Stores {
		names = append(names, store.Capture)
	}
	if len(names) == 0 {
		return 0
	}
	args := []string{"run", "--rm", "--network", "none", "--label", labelCapture + "=" + record.ID}
	var paths []string
	for i, name := range names {
		args = append(args, "-v", name+":/v/"+strconv.Itoa(i)+":ro")
		paths = append(paths, "/v/"+strconv.Itoa(i))
	}
	args = append(args, "--entrypoint", "du", rsyncImage, "-sk")
	out, err := e.docker.Output(ctx, append(args, paths...)...)
	if err != nil {
		return 0
	}
	var total int64
	for _, line := range trimLines(out) {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			kb, _ := strconv.ParseInt(fields[0], 10, 64)
			total += kb * 1024
		}
	}
	return total
}

// removeCaptureResources deletes everything labelled with the capture.
func (e *Engine) removeCaptureResources(ctx context.Context, id string) {
	if ids, _ := e.labelled(ctx, "container", labelCapture+"="+id); len(ids) > 0 {
		_, _ = e.docker.Output(ctx, append([]string{"rm", "-f"}, ids...)...)
	}
	if names, _ := e.labelled(ctx, "volume", labelCapture+"="+id); len(names) > 0 {
		_, _ = e.docker.Output(ctx, append([]string{"volume", "rm", "-f"}, names...)...)
	}
}

func jitter(d time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d/4)+1))
	if err != nil {
		return d
	}
	return d + time.Duration(n.Int64())
}

var (
	stagePgpass = pgdump.StagePgpass
	pgDump      = pgdump.Dump
)
