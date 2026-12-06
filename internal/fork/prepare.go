//go:build !windows

package fork

import (
	"context"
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
		var err error
		switch store.Kind {
		case kindPostgres:
			err = e.preparePostgres(ctx, record.ID, service, store)
		case kindRedis:
			err = e.prepareRedis(ctx, record.ID, service, store, redisByService[store.Service])
		}
		if err != nil {
			return fmt.Errorf("prepare %s: %w", store.Service, err)
		}
	}
	return nil
}

// preparePostgres restores the dump into a new data volume with the source's
// own image, checkpoints, and stops the server cleanly. Forks then start
// without crash recovery, and without init scripts, because the data
// directory is not empty.
func (e *Engine) preparePostgres(ctx context.Context, captureID string, service *sourceService, store CaptureStore) error {
	labels := map[string]string{labelCapture: captureID}
	if err := e.createVolume(ctx, store.Capture, labels); err != nil {
		return err
	}
	envFile, err := e.writePostgresEnv(captureID, service)
	if err != nil {
		return err
	}
	defer os.Remove(envFile)
	name := store.Capture + "-prep"
	out, err := e.docker.Output(ctx, "run", "-d", "--network", "none", "--name", name, "--label", labelCapture+"="+captureID,
		"--env-file", envFile, "-v", store.Capture+":"+store.Target, store.ImageID)
	if err != nil {
		return fmt.Errorf("start the prepare container: %w", err)
	}
	container := strings.TrimSpace(string(out))
	defer func() { _, _ = e.docker.Output(context.WithoutCancel(ctx), "rm", "-f", container) }()
	creds := service.pgCreds()
	if err := pgdump.WaitReady(ctx, e.docker, container, creds, 2*time.Minute, 500*time.Millisecond); err != nil {
		return err
	}
	dump, err := os.Open(store.Dump)
	if err != nil {
		return err
	}
	defer dump.Close()
	if err := pgdump.Restore(ctx, e.docker, container, creds, e.dir, pgdump.RestoreOptions{}, dump); err != nil {
		return fmt.Errorf("restore the dump: %w", err)
	}
	if _, err := e.docker.Output(ctx, "exec", container, "psql", "-X", "-q", "-U", creds.User, "-d", creds.Database, "-c", "CHECKPOINT"); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	if _, err := e.docker.Output(ctx, "stop", "-t", "120", container); err != nil {
		return fmt.Errorf("stop the prepare container: %w", err)
	}
	pgdata := service.Env["PGDATA"]
	if pgdata == "" {
		pgdata = store.Target
	}
	control, err := e.docker.Output(ctx, "run", "--rm", "--network", "none", "--label", labelCapture+"="+captureID,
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

// writePostgresEnv passes the source's Postgres settings to the prepare
// container in a private file, so the password never appears in process
// arguments.
func (e *Engine) writePostgresEnv(captureID string, service *sourceService) (string, error) {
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
	path := filepath.Join(e.captureDir(captureID), ".prepare-"+safeSegment(service.Name)+".env")
	return path, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// prepareRedis loads the RDB into a new volume with the source's image. When
// production uses AOF, Redis writes its own AOF base before shutting down,
// so the fork starts with the configuration the source runs.
func (e *Engine) prepareRedis(ctx context.Context, captureID string, service *sourceService, store CaptureStore, rc *redisCapture) error {
	labels := map[string]string{labelCapture: captureID}
	if err := e.createVolume(ctx, store.Capture, labels); err != nil {
		return err
	}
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
