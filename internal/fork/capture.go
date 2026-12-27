//go:build !windows

package fork

import (
	"context"
	"crypto/rand"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
// an automatic Redis save, or a change to Postgres databases or roles, raced
// the copy. It returns the capture's shared lock, held since before the
// capture record existed, so garbage collection never sees the capture
// unlocked before the caller clones it.
func (e *Engine) capture(ctx context.Context, src *sourceProject, anonymous map[string]bool, opts captureOptions) (CaptureRecord, *fileLock, error) {
	if err := e.checkLiveLock(); err != nil {
		return CaptureRecord{}, nil, err
	}
	e.reapFreezes(ctx, src.Name)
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
		if (errors.Is(err, errRedisSaveReplaced) || errors.Is(err, errServerChanged)) && attempt == 0 {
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
		SourceDir:     realPath(src.WorkingDir),
		ConfigFiles:   src.ConfigFiles,
		EnvFiles:      src.EnvFiles,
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
		// The failed record stays, so a prune removes what this could not.
		_ = e.removeCaptureResources(context.WithoutCancel(ctx), id)
		return CaptureRecord{}, err
	}
	record.Status = captureReady
	if err := e.writeCapture(record); err != nil {
		return CaptureRecord{}, err
	}
	return record, nil
}

// pgCapture is one Postgres server's open capture: a session and transaction
// in each database, because a snapshot is only valid in its own database.
type pgCapture struct {
	service   *sourceService
	databases []*pgDatabase
	app       string
	cleanup   func()
	inventory pgInventory
	monitor   *pgMonitor
	closed    bool
}

type pgDatabase struct {
	name     string
	session  *pgSession
	tables   []string
	snapshot string
	done     bool
}

func (d *pgDatabase) close() {
	if !d.done {
		d.session.close()
		d.done = true
	}
}

// backend is how to find and end every session of the capture on this server.
func (p *pgCapture) backend() BackendSession {
	creds := p.service.pgCreds()
	return BackendSession{Container: p.service.ContainerID, ApplicationName: p.app, User: creds.User, Database: creds.Database}
}

func (p *pgCapture) close() {
	if p.closed {
		return
	}
	p.closed = true
	if p.monitor != nil {
		p.monitor.close()
	}
	for _, db := range p.databases {
		db.close()
	}
	if p.cleanup != nil {
		p.cleanup()
	}
}

type redisCapture struct {
	service    *sourceService
	dir        string
	dbfilename string
	appendonly bool
	lastSave   int64
}

func (e *Engine) runCapture(ctx context.Context, src *sourceProject, record *CaptureRecord, opts captureOptions) (err error) {
	labels := e.captureLabels(record.ID)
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
		if err := e.copyPass(ctx, helper, len(record.Volumes), true); err != nil {
			return fmt.Errorf("first copy pass: %w", err)
		}
	}

	// Postgres locks, still while production runs. On every return path
	// Bort ends its own sessions first and only then removes the freeze
	// record and releases the watchdog, so a kill in between still leaves
	// the watchdog to end them.
	var pgs []*pgCapture
	var watchdog *watchdogHandle
	freezePath := e.freezePath(record.ID)
	thawFailed := false
	defer func() {
		settled := !thawFailed
		for _, pg := range pgs {
			if err != nil && !pg.closed {
				pg.monitor.halt()
				if !thawFailed {
					err = pg.monitor.explain(pg.service.Name, err)
				}
				// A failed dump can leave its pg_dump running in the container.
				if pg.monitor.end(ctx, e, pg.backend()) != nil {
					settled = false
				}
			}
			pg.close()
		}
		if !settled {
			watchdog.abandon()
			return
		}
		_ = os.Remove(freezePath)
		_ = os.Remove(freezePath + ".log")
		watchdog.done()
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
	freeze := FreezeRecord{APIVersion: freezeAPIVersion, CaptureID: record.ID, SourceProject: src.Name, Endpoint: e.endpoint, Deadline: e.now().Add(opts.MaxFreeze + freezeGrace).UTC()}
	for _, writer := range writers {
		freeze.Containers = append(freeze.Containers, writer.ContainerID)
	}
	for _, pg := range pgs {
		freeze.Backends = append(freeze.Backends, pg.backend())
	}
	freeze.BortPID = os.Getpid()
	if err := writeJSONAtomic(freezePath, freeze); err != nil {
		return err
	}
	watchdog, err = e.armWatchdog(freezePath)
	if err != nil {
		return err
	}
	freeze.WatchdogPID = watchdog.pid()
	if err := writeJSONAtomic(freezePath, freeze); err != nil {
		return err
	}

	e.phase("capture.freeze", fmt.Sprintf("pausing %d writer(s)", len(writers)))
	frozen := false
	// escaped holds writers that were no longer paused when Bort thawed.
	var escaped []string
	// thaw unpauses each writer on its own, so one that already runs or is
	// gone does not stop the others. Only when none stays paused does the
	// watchdog stand down; otherwise the freeze record stays and the
	// watchdog is abandoned, so it thaws them itself.
	thaw := func() error {
		if !frozen {
			return nil
		}
		frozen = false
		var errs []error
		for _, id := range freeze.Containers {
			_, err := e.docker.Output(context.WithoutCancel(ctx), "unpause", id)
			if notPaused(err) {
				escaped = append(escaped, id)
			} else if err != nil {
				errs = append(errs, err)
			}
		}
		if err := errors.Join(errs...); err != nil {
			thawFailed = true
			return err
		}
		watchdog.thawed()
		// If Bort and the watchdog are both killed from here on, a later
		// command must not resume what the user has paused since.
		updateFreeze(freezePath, func(record *FreezeRecord) { record.Containers = nil })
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
		lsn := ""
		for _, db := range pg.databases {
			rows, err := db.session.query("SELECT pg_export_snapshot() || '|' || pg_current_wal_lsn();")
			if err != nil || len(rows) != 1 {
				return fmt.Errorf("export the Postgres snapshot for %s/%s: %v", pg.service.Name, db.name, err)
			}
			db.snapshot, lsn, _ = strings.Cut(rows[0], "|")
			// A table made since the locks were taken is in the snapshot but
			// not locked. Truncating it after the thaw would empty it in the
			// dump, because TRUNCATE ignores older snapshots.
			tables, err := db.session.query(tablesQuery)
			if err != nil {
				return fmt.Errorf("list the tables in %s/%s: %w", pg.service.Name, db.name, err)
			}
			if !slices.Equal(tables, db.tables) {
				return errServerChanged
			}
		}
		record.Stores = append(record.Stores, CaptureStore{Service: pg.service.Name, Kind: kindPostgres, ImageID: pg.service.ImageID, Target: pg.service.DataTarget, PGData: firstText(pg.service.Env["PGDATA"], pg.service.DataTarget), WALLSN: lsn, Capture: fmt.Sprintf("bort-cap-%s-pg%d", record.ID, i)})
	}
	for i, rc := range rediss {
		if _, err := e.redis(ctx, rc.service, "BGSAVE"); err != nil {
			return fmt.Errorf("start the Redis save for %s: %w", rc.service.Name, err)
		}
		record.Stores = append(record.Stores, CaptureStore{Service: rc.service.Name, Kind: kindRedis, ImageID: rc.service.ImageID, Target: rc.service.DataTarget, RedisDir: rc.dir, RedisFile: rc.dbfilename, RedisAOF: rc.appendonly, Capture: fmt.Sprintf("bort-cap-%s-redis%d", record.ID, i)})
	}

	if e.freezeHold > 0 {
		if err := e.sleep(ctx, e.freezeHold); err != nil {
			return err
		}
	}

	// Second copy pass, within the freeze deadline.
	if helper != "" {
		passCtx, cancel := context.WithDeadline(ctx, frozenAt.Add(opts.MaxFreeze))
		err := e.copyPass(passCtx, helper, len(record.Volumes), false)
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
	if len(escaped) > 0 {
		var names []string
		for _, writer := range writers {
			if slices.Contains(escaped, writer.ContainerID) {
				names = append(names, writer.Name)
			}
		}
		return refuse("writer_not_frozen", "something resumed, stopped or removed %s during the freeze, so the capture is not aligned; fork again", strings.Join(names, ", "))
	}
	e.phase("capture.thaw", fmt.Sprintf("writers resumed after %d ms", record.FreezeMs))

	// After the thaw: dump each Postgres from its exported snapshots. Every
	// server's roles come first, because they are read as they are now, and a
	// change since the freeze discards the capture.
	for i, pg := range pgs {
		if err := e.dumpRoles(ctx, record.ID, pg, &record.Stores[i]); err != nil {
			return err
		}
	}
	for i, pg := range pgs {
		if err := e.dumpDatabases(ctx, record.ID, pg, &record.Stores[i]); err != nil {
			return err
		}
	}
	for i, rc := range rediss {
		store := &record.Stores[len(pgs)+i]
		store.Dump = filepath.Join(e.captureDir(record.ID), store.Capture+".rdb")
		lastSave, err := e.finishRedisCapture(ctx, rc, store.Dump)
		if err != nil {
			return err
		}
		store.LastSave = lastSave
	}
	for _, pg := range pgs {
		pg.close()
	}

	for i, pg := range pgs {
		// Inventory strings can contain identifiers in a non-UTF-8 database encoding.
		if err := writeDump(record.Stores[i].Dump+".inventory", func(file *os.File) error {
			return gob.NewEncoder(file).Encode(pg.inventory)
		}); err != nil {
			return err
		}
	}
	if err := e.prepare(ctx, src, record, rediss); err != nil {
		return err
	}
	record.SizeBytes = e.measureVolumes(ctx, record)
	return nil
}

// rsync's exit codes when it skipped some files and copied the rest. A file
// that vanishes usually gives rsyncVanished, but rsyncPartial if it does so
// just before its ACLs are read. rsyncPartial also covers real read errors.
const (
	rsyncPartial  = 23
	rsyncVanished = 24
)

// copyPass copies every source volume into its capture volume. While the
// writers still run, it may skip files: the pass after the pause copies them,
// deletes what is gone, and fails on any file it cannot read.
func (e *Engine) copyPass(ctx context.Context, helper string, count int, writersRun bool) error {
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
	for i, err := range errs {
		var exit *exec.ExitError
		if !writersRun || !errors.As(err, &exit) {
			continue
		}
		switch exit.ExitCode() {
		case rsyncPartial:
			// Reported because a lasting error can end the next pass with a
			// timeout that does not name it. rsync also prints a line for
			// every vanished file, which can be thousands.
			lines := slices.DeleteFunc(strings.Split(err.Error(), "\n"), func(line string) bool {
				return strings.HasPrefix(line, "file has vanished: ")
			})
			e.phase("capture.first-pass", "some files were skipped; the copy during the pause retries them: "+strings.Join(lines, "\n"))
			errs[i] = nil
		case rsyncVanished:
			errs[i] = nil
		}
	}
	return errors.Join(errs...)
}

// probeReflink tries a copy-on-write copy inside the helper, which on a Mac
// runs inside the Docker VM. Without reflink every clone is a full copy.
func (e *Engine) probeReflink(ctx context.Context, helper string) bool {
	err := e.docker.Run(ctx, nil, nil, "exec", helper, "sh", "-c", "f=/dst/0/.bort-reflink; : > $f && cp --reflink=always $f $f.2; rc=$?; rm -f $f $f.2; exit $rc")
	return err == nil
}

func (e *Engine) openPgCapture(ctx context.Context, service *sourceService, captureID string) (*pgCapture, error) {
	for attempt := 0; ; attempt++ {
		pg, err := e.lockServer(ctx, service, "bort-capture-"+captureID)
		if err == nil {
			return pg, nil
		}
		if !errors.Is(err, errLockTimeout) {
			return nil, err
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

// lockServer opens a session in every database and locks its tables. On any
// failure it closes them all, so no lock is held between retries.
func (e *Engine) lockServer(ctx context.Context, service *sourceService, app string) (_ *pgCapture, err error) {
	pg := &pgCapture{service: service, app: app}
	names, maxTables, err := e.checkServer(ctx, pg)
	if err != nil {
		return nil, err
	}
	creds := service.pgCreds()
	defer func() {
		if err != nil {
			pg.close()
			if pg.monitor != nil && pg.monitor.blocked {
				err = fmt.Errorf("%w: another table lock was waiting for the capture", errLockTimeout)
			} else if pg.monitor != nil {
				err = pg.monitor.explain(service.Name, err)
			}
		}
	}()
	args := []string{"exec", "-i", "-e", pgdump.SessionOptions, "-e", "PGAPPNAME=" + app}
	if creds.Password != "" {
		path, done, err := stagePgpass(ctx, e.docker, service.ContainerID, e.dir, creds.Password)
		if err != nil {
			return nil, err
		}
		pg.cleanup = func() { _ = done() }
		args = append(args, "-e", "PGPASSFILE="+path)
	}
	args = append(args, service.ContainerID, "psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-U", creds.User, "-d")
	open := func(ctx context.Context, database string) (*pgSession, error) {
		raw, err := e.docker.session(ctx, append(args[:len(args):len(args)], pgdump.ConnArg(database))...)
		if err != nil {
			return nil, fmt.Errorf("open a Postgres session in %s/%s: %w", service.Name, database, err)
		}
		return &pgSession{s: raw}, nil
	}
	monitorCtx, kill := context.WithCancel(ctx)
	monitor, err := open(monitorCtx, creds.Database)
	if err != nil {
		kill()
		return nil, err
	}
	pg.monitor = e.startMonitor(ctx, monitor, kill, pg.backend())
	for _, name := range names {
		session, err := open(ctx, name)
		if err != nil {
			return nil, err
		}
		db := &pgDatabase{name: name, session: session}
		pg.databases = append(pg.databases, db)
		// This must run before lock opens the transaction, whose first SELECT
		// takes the snapshot.
		lost, err := db.session.query(extensionsQuery + ";")
		if err != nil {
			return nil, fmt.Errorf("list the extensions in %s/%s: %w", service.Name, name, err)
		}
		if len(lost) > 0 {
			return nil, refuse("postgres_extension", "%s/%s has extensions whose owner or version Postgres leaves out of its dumps: %s", service.Name, name, strings.Join(lost, "; "))
		}
		if err := db.lock(service.Name, maxTables); err != nil {
			return nil, fmt.Errorf("lock tables in %s/%s: %w", service.Name, name, err)
		}
		maxTables -= len(db.tables)
	}
	return pg, nil
}

const tablesQuery = `SELECT format('%I.%I', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%' ORDER BY 1;`

// lock lists the tables outside any transaction, then opens a REPEATABLE
// READ transaction that locks them all before its first SELECT. The
// snapshot is taken by the first SELECT, during the freeze, while these
// locks keep DDL from changing the tables before pg_dump reads them.
func (d *pgDatabase) lock(service string, maxTables int) error {
	if _, err := d.session.query("SET lock_timeout = '2s'; SELECT set_config(name, '0', false) FROM pg_settings WHERE name IN ('statement_timeout', 'transaction_timeout', 'idle_in_transaction_session_timeout');"); err != nil {
		return err
	}
	var err error
	if d.tables, err = d.session.query(tablesQuery); err != nil {
		return err
	}
	if len(d.tables) > maxTables {
		return refuse("postgres_locks", "%s has too many tables to lock at once without starving the app of locks: database %s has %d, and only %d more may be locked; raise max_locks_per_transaction", service, d.name, len(d.tables), maxTables)
	}
	if _, err := d.session.query("BEGIN ISOLATION LEVEL REPEATABLE READ;"); err != nil {
		return err
	}
	if len(d.tables) > 0 {
		if _, err := d.session.query("LOCK TABLE " + strings.Join(d.tables, ", ") + " IN ACCESS SHARE MODE;"); err != nil {
			return err
		}
	}
	return nil
}

// pgBlockers names the sessions holding exclusive locks on user relations in
// any database, because the lock that timed out may be in any of them.
func (e *Engine) pgBlockers(ctx context.Context, service *sourceService) string {
	lines, err := pgdump.Query(ctx, e.docker, service.ContainerID, service.pgCreds(), e.dir,
		`SELECT DISTINCT a.pid || ' (' || coalesce(nullif(a.application_name, ''), a.usename) || ' in ' || a.datname || '): ' || left(regexp_replace(a.query, '\s+', ' ', 'g'), 120) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid WHERE l.granted AND l.locktype = 'relation' AND l.mode = 'AccessExclusiveLock' AND l.relation >= 16384 AND a.pid <> pg_backend_pid()`)
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	if len(lines) > 0 {
		return strings.Join(lines, "; ")
	}
	return "no session holds an exclusive table lock any more"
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

func (e *Engine) redisSettings(ctx context.Context, service *sourceService) (*redisCapture, error) {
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
	return rc, nil
}

// A changed command or mounted configuration can make Redis silently open
// another file on the same volume. Check the effective settings after startup.
func (e *Engine) verifyRedis(ctx context.Context, name string, store CaptureStore) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	id, err := e.docker.Output(ctx, "ps", "-q", "--filter", "label=com.docker.compose.project="+forkProject(name), "--filter", "label=com.docker.compose.service="+store.Service)
	if err != nil {
		return err
	}
	service := &sourceService{Name: store.Service, ContainerID: strings.TrimSpace(string(id))}
	for {
		rc, err := e.redisSettings(ctx, service)
		if err == nil {
			if rc.dir != store.RedisDir || rc.dbfilename != store.RedisFile || rc.appendonly != store.RedisAOF {
				return refuse("redis_config_changed", "%s needs the capture's Redis dir, dbfilename and appendonly settings; restore them or pass --state empty", store.Service)
			}
			// prepareRedis writes the AOF using the image defaults. Redis
			// before 7 has no appenddirname and returns an empty reply.
			if rc.appendonly {
				for key, want := range map[string]string{"appendfilename": "appendonly.aof", "appenddirname": "appendonlydir"} {
					out, err := e.redis(ctx, service, "CONFIG", "GET", key)
					if err != nil {
						return err
					}
					lines := trimLines([]byte(out))
					if key == "appenddirname" && len(lines) == 0 {
						continue
					}
					if len(lines) != 2 || lines[1] != want {
						return refuse("redis_config_changed", "%s needs the default Redis %s to read the prepared volume", store.Service, key)
					}
				}
			}
			return nil
		}
		var refusal *Error
		if service.ContainerID == "" || ctx.Err() != nil || errors.As(err, &refusal) {
			return err
		}
		if waitErr := e.sleep(ctx, 200*time.Millisecond); waitErr != nil {
			return fmt.Errorf("verify Redis in %s: %w (last reply: %v)", store.Service, waitErr, err)
		}
	}
}

// prepareRedisCapture waits for any background save to finish and records
// LASTSAVE, so the capture's own save can be told apart.
func (e *Engine) prepareRedisCapture(ctx context.Context, service *sourceService) (*redisCapture, error) {
	rc, err := e.redisSettings(ctx, service)
	if err != nil {
		return nil, err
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
		_ = os.Remove(path)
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
func (e *Engine) removeCaptureResources(ctx context.Context, id string) error {
	ids, err := e.labelled(ctx, "container", labelCapture+"="+id)
	if err == nil && len(ids) > 0 {
		_, err = e.docker.Output(ctx, append([]string{"rm", "-f"}, ids...)...)
	}
	names, volumeErr := e.labelled(ctx, "volume", labelCapture+"="+id)
	if volumeErr == nil && len(names) > 0 {
		// With -f, Docker forgets a volume and its labels even when its driver
		// could not delete the data, so no later prune would find it.
		_, volumeErr = e.docker.Output(ctx, append([]string{"volume", "rm"}, names...)...)
	}
	return errors.Join(err, volumeErr)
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
)
