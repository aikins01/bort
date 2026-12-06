// Package pgdump runs pg_dump and pg_restore inside Postgres containers
// through the docker CLI. Migration and fork both use it.
package pgdump

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aikins01/bort/internal/dockerrun"
)

type Creds struct {
	User     string
	Password string
	Database string
}

// CredsFromEnv reads the credentials the official Postgres image uses from a
// container's environment.
func CredsFromEnv(env map[string]string) Creds {
	user := firstNonEmptyEnv(env, "PGUSER", "POSTGRES_USER")
	if user == "" {
		user = "postgres"
	}
	db := firstNonEmptyEnv(env, "PGDATABASE", "POSTGRES_DB")
	if db == "" {
		db = user
	}
	return Creds{
		User:     user,
		Password: firstPresentEnv(env, "PGPASSWORD", "POSTGRES_PASSWORD"),
		Database: db,
	}
}

// EnvMap turns docker's KEY=value list into a map.
func EnvMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			out[key] = value
		}
	}
	return out
}

func firstNonEmptyEnv(env map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(env[key]); value != "" {
			return value
		}
	}
	return ""
}

// firstPresentEnv returns the raw first non-empty value for the given
// keys without trimming, so passwords are preserved verbatim.
func firstPresentEnv(env map[string]string, keys ...string) string {
	for _, key := range keys {
		if value, ok := env[key]; ok && value != "" {
			return value
		}
	}
	return ""
}

func PgpassContent(password string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `:`, `\:`).Replace(password)
	return "*:*:*:*:" + escaped + "\n"
}

// StagePgpass copies a pgpass file holding password into the container and
// returns its path there, so the password never appears in process
// arguments. The cleanup removes it from the host and the container.
func StagePgpass(ctx context.Context, runner dockerrun.Runner, containerID, hostDir, password string) (string, func() error, error) {
	noop := func() error { return nil }
	if strings.ContainsAny(password, "\r\n") {
		return "", noop, fmt.Errorf("postgres password for %s must not contain newline characters", containerID)
	}
	tmp, err := os.CreateTemp(hostDir, ".bort-pgpass-")
	if err != nil {
		return "", noop, fmt.Errorf("create pgpass file: %w", err)
	}
	hostPath := tmp.Name()
	removeHost := func() error {
		if err := os.Remove(hostPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove host pgpass file %s: %w", hostPath, err)
		}
		return nil
	}
	if _, err := tmp.WriteString(PgpassContent(password)); err != nil {
		_ = tmp.Close()
		_ = removeHost()
		return "", noop, fmt.Errorf("write pgpass file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = removeHost()
		return "", noop, fmt.Errorf("close pgpass file: %w", err)
	}

	containerPath := "/tmp/" + strings.TrimPrefix(filepath.Base(hostPath), ".")
	if _, err := runner.Output(ctx, "cp", hostPath, containerID+":"+containerPath); err != nil {
		_ = removeHost()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _ = runner.Output(cleanupCtx, "exec", containerID, "rm", "-f", containerPath)
		cancel()
		return "", noop, fmt.Errorf("stage pgpass file in %s: %w", containerID, err)
	}
	_ = removeHost()
	cleanup := func() error {
		hostErr := removeHost()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, containerErr := runner.Output(cleanupCtx, "exec", containerID, "rm", "-f", containerPath)
		if containerErr != nil {
			containerErr = fmt.Errorf("remove pgpass file %s from container %s: %w", containerPath, containerID, containerErr)
		}
		return errors.Join(hostErr, containerErr)
	}
	return containerPath, cleanup, nil
}

// WaitReady polls pg_isready over loopback TCP inside the container. The
// postgres entrypoint runs init scripts against a socket-only temporary
// server, so a socket probe would race those scripts; only the final server
// accepts TCP.
func WaitReady(ctx context.Context, runner dockerrun.Runner, containerID string, creds Creds, timeout, delay time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		args := []string{"exec", containerID, "pg_isready", "-q", "-h", "127.0.0.1", "-U", creds.User, "-d", creds.Database}
		if err := runner.Run(ctx, nil, nil, args...); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("postgres %s did not accept TCP connections on 127.0.0.1 after %s; the restore needs the final server, not the entrypoint's socket-only init server", containerID, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// withPgpass prefixes docker exec arguments with a staged PGPASSFILE when
// creds carry a password.
func withPgpass(ctx context.Context, runner dockerrun.Runner, containerID, pgpassDir string, creds Creds, args []string) ([]string, func(), error) {
	if creds.Password == "" {
		return args, func() {}, nil
	}
	path, cleanup, err := StagePgpass(ctx, runner, containerID, pgpassDir, creds.Password)
	if err != nil {
		return nil, nil, err
	}
	done := func() {
		if err := cleanup(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %v; the file holds the postgres database password, remove it manually\n", err)
		}
	}
	return append(args, "-e", "PGPASSFILE="+path), done, nil
}

// Dump writes a custom-format dump of creds.Database to w. A non-empty
// snapshot is an exported snapshot ID; pg_dump then reads exactly the data
// that snapshot saw, and the exporting transaction must stay open until Dump
// returns.
func Dump(ctx context.Context, runner dockerrun.Runner, containerID string, creds Creds, snapshot, pgpassDir string, w io.Writer) error {
	args, done, err := withPgpass(ctx, runner, containerID, pgpassDir, creds, []string{"exec"})
	if err != nil {
		return err
	}
	defer done()
	args = append(args, containerID, "pg_dump", "-w",
		"-U", creds.User,
		"-d", creds.Database,
		"-Fc", "--no-owner", "--no-acl",
	)
	if snapshot != "" {
		args = append(args, "--snapshot="+snapshot)
	}
	return runner.Run(ctx, nil, w, args...)
}

// RestoreOptions tune Restore. Clean drops existing objects first; ListPath
// is a pg_restore -L list already inside the container.
type RestoreOptions struct {
	Clean    bool
	ListPath string
}

// Restore loads a custom-format dump from r into creds.Database in one
// transaction.
func Restore(ctx context.Context, runner dockerrun.Runner, containerID string, creds Creds, pgpassDir string, opts RestoreOptions, r io.Reader) error {
	args, done, err := withPgpass(ctx, runner, containerID, pgpassDir, creds, []string{"exec", "-i"})
	if err != nil {
		return err
	}
	defer done()
	args = append(args, containerID, "pg_restore", "-w",
		"-U", creds.User,
		"-d", creds.Database,
	)
	if opts.Clean {
		args = append(args, "--clean", "--if-exists")
	}
	args = append(args, "--no-owner", "--no-acl", "--single-transaction", "--exit-on-error")
	if opts.ListPath != "" {
		args = append(args, "-L", opts.ListPath)
	}
	return runner.Run(ctx, r, nil, args...)
}
