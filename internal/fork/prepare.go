//go:build !windows

package fork

import (
	"context"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aikins01/bort/internal/pgdump"
)

// prepare turns each captured store into a sealed volume that a fork starts
// from directly, once per capture rather than once per fork. Afterwards
// capture volumes are only mounted read-only, and only by helpers.
func (e *Engine) prepare(ctx context.Context, src *sourceProject, record *CaptureRecord, rediss []*redisCapture) error {
	redisByService := map[string]*redisCapture{}
	for _, rc := range rediss {
		redisByService[rc.service.Name] = rc
	}
	for _, store := range record.Stores {
		service := src.Services[store.Service]
		e.phase("capture.prepare", "preparing "+store.Service)
		if err := e.createVolume(ctx, store.Capture, e.captureLabels(record.ID)); err != nil {
			return fmt.Errorf("prepare %s: %w", store.Service, err)
		}
		var err error
		switch store.Kind {
		case kindPostgres:
			err = e.preparePostgres(ctx, e.captureDir(record.ID), labelCapture+"="+record.ID, service, store, nil)
		case kindRedis:
			err = e.prepareRedis(ctx, record.ID, service, store, redisByService[store.Service])
		}
		if err != nil {
			return fmt.Errorf("prepare %s: %w", store.Service, err)
		}
	}
	return nil
}

// Docker returns an existing volume unchanged when its name is taken.
func (e *Engine) checkForkVolume(ctx context.Context, volume, creation string) error {
	owner, err := e.docker.Output(ctx, "volume", "inspect", "--format", `{{index .Labels "bort.creation"}}`, volume)
	if err != nil {
		return fmt.Errorf("inspect fork volume %s: %w", volume, err)
	}
	if strings.TrimSpace(string(owner)) != creation {
		return refuse("store_mismatch", "cannot confirm that fork volume %s is new", volume)
	}
	return nil
}

const systemIDQuery = "SELECT system_identifier FROM pg_control_system()"

// preparePostgres restores the roles and every database into a new data
// volume with the selected image, checkpoints, and stops the server
// cleanly. Forks then start without crash recovery, and without init scripts,
// because the data directory is not empty.
func (e *Engine) preparePostgres(ctx context.Context, dir, label string, service *sourceService, store CaptureStore, forkMount *storeMount) error {
	var inventory pgInventory
	file, err := os.Open(store.Dump + ".inventory")
	if err == nil {
		err = gob.NewDecoder(file).Decode(&inventory)
		file.Close()
	}
	if err != nil {
		return refuse("capture_incomplete", "cannot verify a restore of %s without its Postgres inventory; take a new capture with --state live --max-capture-age 0: %v", store.Service, err)
	}
	envFile, err := writePostgresEnv(dir, service)
	if err != nil {
		return err
	}
	defer os.Remove(envFile)
	name := store.Capture + "-prep"
	out, err := e.docker.Output(ctx, "create", "--network", "none", "--name", name, "--label", label,
		"--env-file", envFile, "-v", store.Capture+":"+store.Target, store.ImageID)
	if err != nil {
		return fmt.Errorf("start the prepare container: %w", err)
	}
	container := strings.TrimSpace(string(out))
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = e.docker.Output(cleanup, "rm", "-fv", container)
	}()
	// The container pins the volume while we check it, before initdb writes.
	if forkMount != nil {
		if err := e.checkForkVolume(ctx, store.Capture, forkMount.Creation); err != nil {
			return err
		}
	}
	if _, err := e.docker.Output(ctx, "start", container); err != nil {
		return fmt.Errorf("start the prepare container: %w", err)
	}
	creds := service.pgCreds()
	if err := pgdump.WaitReady(ctx, e.docker, container, creds, 2*time.Minute, 500*time.Millisecond); err != nil {
		return err
	}
	if err := e.restoreServer(ctx, container, creds, store, inventory); err != nil {
		return err
	}
	// The restore removes any bootstrap database absent from the capture.
	creds.Database = "template1"
	if forkMount != nil {
		incompatible, err := pgdump.Query(ctx, e.docker, container, creds, e.dir, `SELECT 1 WHERE EXISTS (SELECT FROM pg_authid WHERE rolcanlogin AND rolpassword LIKE 'md5%') AND EXISTS (SELECT FROM pg_hba_file_rules WHERE type LIKE 'host%' AND auth_method = 'scram-sha-256')`)
		if err != nil {
			return fmt.Errorf("check restored login compatibility: %w", err)
		}
		if len(incompatible) != 0 {
			return refuse("store_mismatch", "cannot verify MD5 logins against the replacement's SCRAM host rules; migrate the source passwords to SCRAM and take a fresh capture")
		}
		ids, err := pgdump.Query(ctx, e.docker, container, creds, e.dir, systemIDQuery)
		if err != nil {
			return fmt.Errorf("identify restored cluster: %w", err)
		}
		if len(ids) != 1 || ids[0] == "" {
			return fmt.Errorf("missing restored Postgres system identifier")
		}
		forkMount.SystemID = ids[0]
	}
	if _, err := pgdump.Query(ctx, e.docker, container, creds, e.dir, "CHECKPOINT"); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	if _, err := e.docker.Output(ctx, "stop", "-t", "120", container); err != nil {
		return fmt.Errorf("stop the prepare container: %w", err)
	}
	pgdata := service.Env["PGDATA"]
	if pgdata == "" {
		pgdata = store.Target
	}
	control, err := e.docker.Output(ctx, "run", "--rm", "--network", "none", "--label", label,
		"-u", "postgres", "-v", store.Capture+":"+store.Target, "--entrypoint", "pg_controldata", store.ImageID, pgdata)
	if err != nil {
		return fmt.Errorf("read pg_controldata: %w", err)
	}
	if state := controlState(string(control)); state != "shut down" {
		return fmt.Errorf("the prepared data directory is in state %q, not a clean shutdown", state)
	}
	return nil
}

func controlState(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "Database cluster state" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// writePostgresEnv uses a private file to keep passwords out of process arguments.
func writePostgresEnv(dir string, service *sourceService) (string, error) {
	var keys []string
	for key := range service.Env {
		if strings.HasPrefix(key, "POSTGRES_") || key == "PGDATA" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var lines []string
	for _, key := range keys {
		value := service.Env[key]
		if strings.ContainsAny(value, "\r\n") {
			return "", fmt.Errorf("%s in %s contains a newline, which docker env files cannot carry", key, service.Name)
		}
		lines = append(lines, key+"="+value)
	}
	path := filepath.Join(dir, ".prepare-"+safeSegment(service.Name)+".env")
	return path, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// prepareRedis loads the RDB into a new volume with the source's image. When
// production uses AOF, Redis writes its own AOF base before shutting down,
// so the fork starts with the configuration the source runs.
func (e *Engine) prepareRedis(ctx context.Context, captureID string, service *sourceService, store CaptureStore, rc *redisCapture) error {
	dir := strings.TrimRight(rc.dir, "/")
	out, err := e.docker.Output(ctx, "create", "--network", "none", "--label", labelCapture+"="+captureID,
		"-v", store.Capture+":"+store.Target, store.ImageID,
		"redis-server", "--dir", dir, "--dbfilename", rc.dbfilename, "--appendonly", "no", "--save", "")
	if err != nil {
		return fmt.Errorf("create the prepare container: %w", err)
	}
	container := strings.TrimSpace(string(out))
	defer func() { _, _ = e.docker.Output(context.WithoutCancel(ctx), "rm", "-f", container) }()
	if _, err := e.docker.Output(ctx, "cp", store.Dump, container+":"+dir+"/"+rc.dbfilename); err != nil {
		return fmt.Errorf("copy the RDB file: %w", err)
	}
	if _, err := e.docker.Output(ctx, "start", container); err != nil {
		return err
	}
	cli := func(args ...string) (string, error) {
		out, err := e.docker.Output(ctx, append([]string{"exec", container, "redis-cli"}, args...)...)
		return strings.TrimSpace(string(out)), err
	}
	deadline := e.now().Add(2 * time.Minute)
	for {
		if reply, err := cli("PING"); err == nil && reply == "PONG" {
			break
		}
		if e.now().After(deadline) {
			return fmt.Errorf("the prepare Redis did not load the RDB file")
		}
		if err := e.sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	if rc.appendonly {
		if _, err := cli("CONFIG", "SET", "appendonly", "yes"); err != nil {
			return err
		}
		for {
			reply, err := cli("INFO", "persistence")
			if err != nil {
				return err
			}
			info := redisInfo(reply)
			if info["aof_enabled"] == "1" && info["aof_rewrite_in_progress"] == "0" && info["aof_rewrite_scheduled"] == "0" {
				break
			}
			if e.now().After(deadline) {
				return fmt.Errorf("the prepare Redis did not finish writing its AOF")
			}
			if err := e.sleep(ctx, 200*time.Millisecond); err != nil {
				return err
			}
		}
	}
	// SHUTDOWN SAVE rewrites the RDB from the loaded data and exits; the
	// connection dropping is the expected reply.
	_, _ = cli("SHUTDOWN", "SAVE")
	if _, err := e.docker.Output(ctx, "wait", container); err != nil {
		return err
	}
	return nil
}
