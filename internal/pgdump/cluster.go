package pgdump

import (
	"bytes"
	"context"
	"io"
	"strings"

	"github.com/aikins01/bort/internal/dockerrun"
)

// SessionOptions is the environment of every session that runs Bort's own SQL
// as the superuser. The fixed search_path keeps a less privileged role from
// planting functions that the session would then run. The others override what
// a database or role may set, such as an archive marked read-only.
const SessionOptions = "PGOPTIONS=-c search_path=pg_catalog -c default_transaction_read_only=off -c statement_timeout=0 -c quote_all_identifiers=off"

// ConnArg is the -d argument for database. Postgres clients parse a value
// that holds "=" or looks like a URI as connection settings, so such a name
// is passed as an explicit dbname setting.
func ConnArg(database string) string {
	if !strings.Contains(database, "=") && !strings.HasPrefix(database, "postgres://") && !strings.HasPrefix(database, "postgresql://") {
		return database
	}
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(database) + "'"
}

// Query runs one SQL command in creds.Database and returns its output lines.
func Query(ctx context.Context, runner dockerrun.Runner, containerID string, creds Creds, pgpassDir, sql string) ([]string, error) {
	args, done, err := withPgpass(ctx, runner, containerID, pgpassDir, creds, []string{"exec", "-e", SessionOptions})
	if err != nil {
		return nil, err
	}
	defer done()
	out, err := runner.Output(ctx, append(args, containerID, "psql", "-X", "-q", "-A", "-t", "-w", "-v", "ON_ERROR_STOP=1",
		"-U", creds.User, "-d", ConnArg(creds.Database), "-c", sql)...)
	if err != nil {
		return nil, err
	}
	var rows []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimRight(line, "\r"); line != "" {
			rows = append(rows, line)
		}
	}
	return rows, nil
}

// RunScript feeds a SQL script to psql in creds.Database and stops at the
// first error.
func RunScript(ctx context.Context, runner dockerrun.Runner, containerID string, creds Creds, pgpassDir string, script []byte) error {
	args, done, err := withPgpass(ctx, runner, containerID, pgpassDir, creds, []string{"exec", "-i", "-e", SessionOptions})
	if err != nil {
		return err
	}
	defer done()
	return runner.Run(ctx, bytes.NewReader(script), io.Discard, append(args, containerID, "psql", "-X", "-q", "-w", "-v", "ON_ERROR_STOP=1",
		"-U", creds.User, "-d", ConnArg(creds.Database))...)
}

// DumpGlobals writes the server's roles, their password hashes, settings and
// memberships to w as SQL. It reads the current catalogs, because
// pg_dumpall cannot use an exported snapshot. Its session is named app.
func DumpGlobals(ctx context.Context, runner dockerrun.Runner, containerID string, creds Creds, app, pgpassDir string, w io.Writer) error {
	args, done, err := withPgpass(ctx, runner, containerID, pgpassDir, creds, []string{"exec", "-e", "PGAPPNAME=" + app})
	if err != nil {
		return err
	}
	defer done()
	// pg_dumpall prints role expiry dates in the server's DateStyle, which the
	// restoring server may read as another day.
	args = append(args, "-e", "PGOPTIONS=-c datestyle=ISO")
	return runner.Run(ctx, nil, w, append(args, containerID, "pg_dumpall", "-w", "--globals-only",
		"-U", creds.User, "-l", ConnArg(creds.Database))...)
}

// DumpDatabase writes a custom-format dump of creds.Database with its owners,
// grants and database settings to w, as the exported snapshot saw it. The
// exporting transaction must stay open until DumpDatabase returns. The dump's
// session is named app, so it can be ended by name: pg_dump keeps running in
// the container when its docker client is killed.
func DumpDatabase(ctx context.Context, runner dockerrun.Runner, containerID string, creds Creds, snapshot, app, pgpassDir string, w io.Writer) error {
	args, done, err := withPgpass(ctx, runner, containerID, pgpassDir, creds, []string{"exec", "-e", "PGAPPNAME=" + app})
	if err != nil {
		return err
	}
	defer done()
	return runner.Run(ctx, nil, w, append(args, containerID, "pg_dump", "-w", "-Fc", "--create", "--snapshot="+snapshot,
		"-U", creds.User, "-d", ConnArg(creds.Database))...)
}

// RecreateDatabase drops the dumped database if it exists and creates it
// again from r, with its owners, grants and settings. creds.Database is only
// the database to connect to first, so it must be a different one.
func RecreateDatabase(ctx context.Context, runner dockerrun.Runner, containerID string, creds Creds, pgpassDir string, r io.Reader) error {
	args, done, err := withPgpass(ctx, runner, containerID, pgpassDir, creds, []string{"exec", "-i", "-e", SessionOptions})
	if err != nil {
		return err
	}
	defer done()
	return runner.Run(ctx, r, nil, append(args, containerID, "pg_restore", "-w", "--create", "--clean", "--if-exists", "--exit-on-error",
		"-U", creds.User, "-d", ConnArg(creds.Database))...)
}
