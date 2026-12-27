//go:build !windows

package fork

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aikins01/bort/internal/pgdump"
)

// A Postgres store is captured as a whole server: every role, and every
// database with its owners, grants and settings. The queries below list
// roles, databases, and the owners and grants of schemas, relations and
// routines as text lines, once in the capture's snapshot and once in the
// prepared copy, so a difference in those fails the capture.

// identityQuery runs on its own, because serverQuery reads what only a
// superuser of a supported version may read.
const identityQuery = `SELECT rolsuper || '|' || current_setting('server_version_num') FROM pg_roles WHERE rolname = current_user`

// serverQuery reads what decides whether the server can be copied in full.
// datconnlimit -2 marks a database whose DROP was interrupted. Role 10 is the
// superuser initdb made: from Postgres 16 it has to exist under the same name
// to restore the memberships it granted, and the copy's is POSTGRES_USER.
const serverQuery = `
SELECT 'free|' || (current_setting('max_connections')::int - current_setting('superuser_reserved_connections')::int - coalesce(current_setting('reserved_connections', true)::int, 0) - (SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend')::int)
UNION ALL SELECT 'locks|' || current_setting('max_locks_per_transaction')::bigint * current_setting('max_connections')::int / 2
UNION ALL SELECT 'tablespace|' || spcname FROM pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global') OR spcacl::text <> acldefault('t', spcowner)::text OR spcoptions IS NOT NULL
UNION ALL SELECT 'allroles|' || split_part(c, '=', 1) FROM pg_db_role_setting CROSS JOIN LATERAL unnest(setconfig) c WHERE setrole = 0 AND setdatabase = 0
UNION ALL SELECT 'closed|' || datname FROM pg_database WHERE datname <> 'template0' AND (NOT datallowconn OR datconnlimit = -2)
UNION ALL SELECT 'bootstrap|' || rolname FROM pg_roles WHERE oid = 10 AND rolname <> current_user AND current_setting('server_version_num')::int >= 160000
UNION ALL SELECT DISTINCT 'altersystem|' || name FROM pg_file_settings WHERE sourcefile = current_setting('data_directory') || '/postgresql.auto.conf'`

// extensionsQuery lists what pg_dump leaves out of a database's extensions:
// it records neither the owner nor the version, and CREATE EXTENSION in the
// copy uses the restoring superuser and the image's default version. initdb
// makes plpgsql in every server, so its owner says nothing about the app.
const extensionsQuery = `
SELECT format('%I belongs to role %I', e.extname, r.rolname) FROM pg_extension e JOIN pg_roles r ON r.oid = e.extowner WHERE r.rolname <> current_user AND e.extname <> 'plpgsql'
UNION ALL SELECT format('%I is at version %s but the image installs %s', e.extname, e.extversion, coalesce(a.default_version, 'no such extension')) FROM pg_extension e LEFT JOIN pg_available_extensions a ON a.name = e.extname WHERE a.default_version IS DISTINCT FROM e.extversion`

// databasesQuery lists templates first, so their sessions are the first to
// close: CREATE DATABASE fails while anyone is connected to its template.
const databasesQuery = `SELECT datname FROM pg_database WHERE datname <> 'template0' AND datallowconn AND datconnlimit <> -2 ORDER BY datistemplate DESC, datname`

// rolesQuery and databaseDetailsQuery hash passwords and setting values, which
// may be secrets, because a mismatch is printed. Before 16, membership
// inherited according to the member role and always allowed SET ROLE.
const rolesQuery = `
SELECT format('role %I (super=%s inherit=%s createrole=%s createdb=%s login=%s replication=%s bypassrls=%s limit=%s until=%s password=%s)', rolname, rolsuper, rolinherit, rolcreaterole, rolcreatedb, rolcanlogin, rolreplication, rolbypassrls, rolconnlimit, encode(timestamptz_send(rolvaliduntil), 'hex'), hashtext(rolpassword)) FROM pg_authid WHERE rolname !~ '^pg_'
UNION SELECT format('membership of %I in %I (admin=%s inherit=%s set=%s)', m.rolname, g.rolname, a.admin_option, coalesce(to_jsonb(a)->>'inherit_option', m.rolinherit::text), coalesce(to_jsonb(a)->>'set_option', 'true')) FROM pg_auth_members a JOIN pg_authid m ON m.oid = a.member JOIN pg_authid g ON g.oid = a.roleid WHERE m.rolname !~ '^pg_'
UNION SELECT format('setting %s for role %s (value=%s)', split_part(c, '=', 1), coalesce(quote_ident(r.rolname), 'ALL'), hashtext(c)) FROM pg_db_role_setting s CROSS JOIN LATERAL unnest(s.setconfig) c LEFT JOIN pg_authid r ON r.oid = s.setrole WHERE s.setdatabase = 0`

const databaseDetailsQuery = `
SELECT format('database %I (owner=%I encoding=%s collate=%s ctype=%s template=%s limit=%s)', d.datname, o.rolname, d.encoding, d.datcollate, d.datctype, d.datistemplate, d.datconnlimit) FROM pg_database d JOIN pg_authid o ON o.oid = d.datdba WHERE d.datname <> 'template0'
UNION SELECT format('grant of %s on database %I to %s', a.privilege_type || CASE WHEN a.is_grantable THEN ' with grant option' ELSE '' END, d.datname, coalesce(quote_ident(g.rolname), 'PUBLIC')) FROM pg_database d CROSS JOIN LATERAL aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) a LEFT JOIN pg_authid g ON g.oid = a.grantee WHERE d.datname <> 'template0'
UNION SELECT format('setting %s for role %s in database %I (value=%s)', split_part(c, '=', 1), coalesce(quote_ident(r.rolname), 'ALL'), d.datname, hashtext(c)) FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase CROSS JOIN LATERAL unnest(s.setconfig) c LEFT JOIN pg_authid r ON r.oid = s.setrole WHERE d.datname <> 'template0'`

// objectsQuery covers the objects in one database that applications own and
// grant on. Extension members, and the functions a range type brings, are
// left out, because creating the extension or type makes them again.
const objectsQuery = `
WITH objects(kind, name, owner, acl) AS (
  SELECT 'schema', quote_ident(n.nspname), n.nspowner, coalesce(n.nspacl, acldefault('n', n.nspowner)) FROM pg_namespace n
  WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = 'pg_namespace'::regclass AND e.objid = n.oid AND e.deptype = 'e')
  UNION ALL SELECT 'relation', format('%I.%I', n.nspname, c.relname), c.relowner, coalesce(c.relacl, acldefault((CASE c.relkind WHEN 'S' THEN 's' ELSE 'r' END)::"char", c.relowner)) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f') AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = 'pg_class'::regclass AND e.objid = c.oid AND e.deptype = 'e')
  UNION ALL SELECT 'column', format('%I.%I.%I', n.nspname, c.relname, t.attname), c.relowner, t.attacl FROM pg_attribute t JOIN pg_class c ON c.oid = t.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE t.attacl IS NOT NULL AND NOT t.attisdropped AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = 'pg_class'::regclass AND e.objid = c.oid AND e.deptype = 'e')
  UNION ALL SELECT 'routine', format('%I.%I(%s)', n.nspname, p.proname, pg_get_function_identity_arguments(p.oid)), p.proowner, coalesce(p.proacl, acldefault('f', p.proowner)) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
  WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = 'pg_proc'::regclass AND e.objid = p.oid AND e.deptype IN ('e', 'i'))
)
SELECT format('%s %s (owner=%I)', o.kind, o.name, r.rolname) FROM objects o JOIN pg_authid r ON r.oid = o.owner
UNION SELECT format('extension %I (version=%s owner=%I)', extname, extversion, pg_get_userbyid(extowner)) FROM pg_extension WHERE extname <> 'plpgsql'
UNION SELECT format('grant of %s on %s %s to %s', a.privilege_type || CASE WHEN a.is_grantable THEN ' with grant option' ELSE '' END, o.kind, o.name, coalesce(quote_ident(g.rolname), 'PUBLIC')) FROM objects o CROSS JOIN LATERAL aclexplode(o.acl) a LEFT JOIN pg_authid g ON g.oid = a.grantee`

// errServerChanged means the server changed under the capture in a way its
// locks and snapshots do not cover.
// pg_dumpall cannot dump roles from the snapshot, so the capture is taken again.
var errServerChanged = &Error{Code: "postgres_changed", Message: "databases, tables, extensions or roles changed in Postgres while it was being captured; fork again once they are stable"}

// pgInventory is what the source held at the capture's moment.
type pgInventory struct {
	Major     int
	Roles     []string
	Databases []string
	// Both maps use database names. An empty owner means no public schema.
	Objects     map[string][]string
	PublicOwner map[string]string
}

// checkServer lists the databases to capture and says how many tables may be
// locked in all of them together. It refuses a server that the dump tools
// cannot copy in full.
func (e *Engine) checkServer(ctx context.Context, pg *pgCapture) ([]string, int, error) {
	service := pg.service
	identity, err := pgdump.Query(ctx, e.docker, service.ContainerID, service.pgCreds(), e.dir, identityQuery)
	if err != nil {
		return nil, 0, fmt.Errorf("inspect Postgres in %s: %w", service.Name, err)
	}
	superuser, versionNum, _ := strings.Cut(strings.Join(identity, ""), "|")
	// pg_dump before Postgres 11 does not record that a database is a
	// template, so template1 cannot be recreated.
	version, _ := strconv.Atoi(versionNum)
	pg.inventory.Major = version / 10000
	if pg.inventory.Major < 11 {
		return nil, 0, refuse("postgres_version", "%s runs a Postgres older than 11, which Bort cannot copy", service.Name)
	}
	if superuser != "true" {
		return nil, 0, refuse("postgres_not_superuser", "%s is not a superuser in %s, so Bort cannot read every database and role and the copy would be incomplete", service.pgCreds().User, service.Name)
	}
	rows, err := pgdump.Query(ctx, e.docker, service.ContainerID, service.pgCreds(), e.dir, serverQuery)
	if err != nil {
		return nil, 0, fmt.Errorf("inspect Postgres in %s: %w", service.Name, err)
	}
	facts := map[string][]string{}
	for _, row := range rows {
		key, value, _ := strings.Cut(row, "|")
		facts[key] = append(facts[key], value)
	}
	if names := facts["bootstrap"]; len(names) > 0 {
		return nil, 0, refuse("postgres_first_user", "%s was first set up with user %s, but its environment names %s, so Postgres cannot restore its role memberships into a copy; set POSTGRES_USER, and PGUSER if it is set, to %s", service.Name, names[0], service.pgCreds().User, names[0])
	}
	if names := facts["tablespace"]; len(names) > 0 {
		return nil, 0, refuse("postgres_tablespace", "%s has tablespaces of its own, or grants or settings on the built-in ones, which Bort cannot copy yet: %s", service.Name, strings.Join(names, ", "))
	}
	if names := facts["closed"]; len(names) > 0 {
		return nil, 0, refuse("postgres_closed_database", "%s has databases that accept no connections, so Bort cannot copy them: %s; allow connections or drop them", service.Name, strings.Join(names, ", "))
	}
	if names := facts["altersystem"]; len(names) > 0 {
		slices.Sort(names)
		return nil, 0, refuse("postgres_alter_system", "%s has settings made with ALTER SYSTEM, which Bort cannot copy yet: %s; move them to the service's command in the compose file and run ALTER SYSTEM RESET for each", service.Name, strings.Join(names, ", "))
	}
	if names := facts["allroles"]; len(names) > 0 {
		slices.Sort(names)
		return nil, 0, refuse("postgres_alter_role_all", "%s has settings made with ALTER ROLE ALL, which Postgres leaves out of its dumps: %s; move them to the service's command in the compose file and run ALTER ROLE ALL RESET for each", service.Name, strings.Join(names, ", "))
	}
	databases, err := pgdump.Query(ctx, e.docker, service.ContainerID, service.pgCreds(), e.dir, databasesQuery)
	if err != nil {
		return nil, 0, fmt.Errorf("list the databases in %s: %w", service.Name, err)
	}
	// The capture holds one connection per database and up to two more, which
	// must not starve the running app.
	free := 0
	if len(facts["free"]) == 1 {
		free, _ = strconv.Atoi(facts["free"][0])
	}
	if need := len(databases)*2 + 2; need > free {
		return nil, 0, refuse("postgres_connections", "capturing the %d databases in %s needs %d free connections, so that the app keeps some, and only %d are free besides the reserved ones; raise max_connections or drop unused databases", len(databases), service.Name, need, max(free, 0))
	}
	maxTables := 0
	if len(facts["locks"]) == 1 {
		maxTables, _ = strconv.Atoi(facts["locks"][0])
	}
	return databases, maxTables, nil
}

// readInventory reads the source's inventory inside the snapshot transactions.
func (p *pgCapture) readInventory() error {
	names, err := p.databases[0].session.query(databasesQuery + ";")
	if err != nil {
		return err
	}
	opened := make([]string, 0, len(p.databases))
	for _, db := range p.databases {
		opened = append(opened, db.name)
	}
	if !slices.Equal(names, opened) {
		return errServerChanged
	}
	p.inventory.Objects = map[string][]string{}
	p.inventory.PublicOwner = map[string]string{}
	if p.inventory.Roles, err = p.databases[0].session.query(rolesQuery + ";"); err != nil {
		return err
	}
	if p.inventory.Databases, err = p.databases[0].session.query(databaseDetailsQuery + ";"); err != nil {
		return err
	}
	for _, db := range p.databases {
		// lockServer checked this before the snapshot; the retry reports it.
		lost, err := db.session.query(extensionsQuery + ";")
		if err != nil {
			return err
		}
		if len(lost) > 0 {
			return errServerChanged
		}
		if p.inventory.Objects[db.name], err = db.session.query(objectsQuery + ";"); err != nil {
			return err
		}
		// Names in objects can hold newlines, so no SQL is built from them.
		owner, err := db.session.query("SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'public';")
		if err != nil {
			return err
		}
		p.inventory.PublicOwner[db.name] = strings.Join(owner, "\n")
	}
	return nil
}

// dumpRoles records what the server held at the capture's moment and dumps its
// roles, which must not have changed since.
func (e *Engine) dumpRoles(ctx context.Context, captureID string, pg *pgCapture, store *CaptureStore) error {
	if err := pg.readInventory(); err != nil {
		return fmt.Errorf("list what %s holds: %w", pg.service.Name, err)
	}
	creds := pg.service.pgCreds()
	// Capture volume names include the store index, so even db and DB
	// have distinct dumps on case-insensitive filesystems.
	store.Dump = filepath.Join(e.captureDir(captureID), store.Capture+"-roles.sql")
	e.phase("capture.dump", "dumping the roles in "+pg.service.Name)
	if err := writeDump(store.Dump, func(file *os.File) error {
		return pgdump.DumpGlobals(ctx, e.docker, pg.service.ContainerID, creds, pg.app, e.dir, file)
	}); err != nil {
		return fmt.Errorf("dump the roles in %s: %w", pg.service.Name, err)
	}
	roles, err := pgdump.Query(ctx, e.docker, pg.service.ContainerID, creds, e.dir, rolesQuery)
	if err != nil {
		return fmt.Errorf("list the roles in %s: %w", pg.service.Name, err)
	}
	if len(inventoryDiff(pg.inventory.Roles, roles)) > 0 {
		return errServerChanged
	}
	return nil
}

// dumpDatabases dumps each database from its snapshot and ends its session as
// soon as the dump is complete.
func (e *Engine) dumpDatabases(ctx context.Context, captureID string, pg *pgCapture, store *CaptureStore) error {
	creds := pg.service.pgCreds()
	base := filepath.Join(e.captureDir(captureID), store.Capture)
	for i, db := range pg.databases {
		e.phase("capture.dump", fmt.Sprintf("dumping %s/%s from the exported snapshot", pg.service.Name, db.name))
		creds.Database = db.name
		captured := CaptureDatabase{Name: db.name, Snapshot: db.snapshot, Dump: fmt.Sprintf("%s-%d.dump", base, i)}
		hash := sha256.New()
		if err := writeDump(captured.Dump, func(file *os.File) error {
			return pgdump.DumpDatabase(ctx, e.docker, pg.service.ContainerID, creds, db.snapshot, pg.app, e.dir, io.MultiWriter(file, hash))
		}); err != nil {
			return fmt.Errorf("dump %s/%s: %w", pg.service.Name, db.name, err)
		}
		if _, err := db.session.query("COMMIT;"); err != nil {
			return fmt.Errorf("end the capture transaction in %s/%s: %w", pg.service.Name, db.name, err)
		}
		db.close()
		captured.SHA256 = fmt.Sprintf("%x", hash.Sum(nil))
		store.Databases = append(store.Databases, captured)
	}
	return nil
}

func writeDump(path string, dump func(*os.File) error) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := dump(file); err != nil {
		// It may have filled the disk that the cleanup needs.
		_ = os.Remove(path)
		return err
	}
	return file.Sync()
}

// restoreServer makes the prepare container's server hold exactly the
// captured roles and databases, then checks that against the source.
func (e *Engine) restoreServer(ctx context.Context, container string, creds pgdump.Creds, store CaptureStore, want pgInventory) error {
	query := func(database, sql string) ([]string, error) {
		creds := creds
		creds.Database = database
		return pgdump.Query(ctx, e.docker, container, creds, e.dir, sql)
	}
	exec := func(format string, args ...any) error {
		_, err := query("template1", fmt.Sprintf(format, args...))
		return err
	}

	// The image's entrypoint already created the superuser, and its init
	// scripts may have created more.
	creates, err := query("template1", `SELECT format('CREATE ROLE %I;', rolname) FROM pg_roles WHERE rolname !~ '^pg_'`)
	if err != nil {
		return err
	}
	globals, err := os.ReadFile(store.Dump)
	if err != nil {
		return refuse("capture_incomplete", "cannot restore %s: cannot read the roles dump: %v", store.Service, err)
	}
	// pg_dumpall leaves out what a role does not have, such as a password or a
	// connection limit, so the roles that already exist start without it.
	var script []string
	for _, create := range creates {
		role := strings.TrimSuffix(strings.TrimPrefix(create, "CREATE ROLE "), ";")
		script = append(script, "ALTER ROLE "+role+" RESET ALL;", "ALTER ROLE "+role+" PASSWORD NULL CONNECTION LIMIT -1;")
	}
	for _, line := range strings.Split(string(globals), "\n") {
		if !slices.Contains(creates, line) {
			script = append(script, line)
		}
	}
	admin := creds
	admin.Database = "template1"
	if err := pgdump.RunScript(ctx, e.docker, container, admin, e.dir, []byte(strings.Join(script, "\n"))); err != nil {
		return fmt.Errorf("restore the roles: %w", err)
	}

	names := make([]string, 0, len(store.Databases))
	for _, db := range store.Databases {
		names = append(names, db.Name)
		// A database cannot be recreated over a connection to itself.
		admin.Database = "template1"
		if db.Name == "template1" {
			admin.Database = "postgres"
		}
		// Postgres refuses to drop a template, and the source's template1 may
		// not be one. The dump sets the flag again where the source has it.
		if err := exec("UPDATE pg_database SET datistemplate = false WHERE datname = %s", quoteLiteral(db.Name)); err != nil {
			return err
		}
		dump, err := os.Open(db.Dump)
		if err != nil {
			return refuse("capture_incomplete", "cannot restore %s: cannot read the dump for database %s: %v", store.Service, db.Name, err)
		}
		hash := sha256.New()
		archive := io.TeeReader(dump, hash)
		err = pgdump.RecreateDatabase(ctx, e.docker, container, admin, e.dir, archive)
		if err == nil {
			_, err = io.Copy(io.Discard, archive)
		}
		dump.Close()
		if err != nil {
			return fmt.Errorf("restore database %s: %w", db.Name, err)
		}
		if fmt.Sprintf("%x", hash.Sum(nil)) != db.SHA256 {
			return refuse("capture_incomplete", "the dump for %s/%s changed since capture; take a new capture", store.Service, db.Name)
		}
		// pg_dump leaves out that the source dropped the public schema every
		// new database starts with, and, before Postgres 15, who owns it.
		sql := "DROP SCHEMA IF EXISTS public"
		if owner := want.PublicOwner[db.Name]; owner != "" {
			sql = "ALTER SCHEMA public OWNER TO " + quoteIdent(owner)
		}
		if _, err := query(db.Name, sql); err != nil {
			return fmt.Errorf("restore the public schema in %s: %w", db.Name, err)
		}
	}

	// Remove what only the image's entrypoint created.
	present, err := query("template1", databasesQuery)
	if err != nil {
		return err
	}
	for _, name := range present {
		if !slices.Contains(names, name) {
			// Postgres refuses to drop a template.
			if err := exec("ALTER DATABASE %s IS_TEMPLATE false", quoteIdent(name)); err != nil {
				return err
			}
			if err := exec("DROP DATABASE %s", quoteIdent(name)); err != nil {
				return fmt.Errorf("drop database %s, which the source does not have: %w", name, err)
			}
		}
	}
	for _, create := range creates {
		if !strings.Contains("\n"+string(globals), "\n"+create+"\n") {
			if err := exec("%s", strings.Replace(create, "CREATE", "DROP", 1)); err != nil {
				return fmt.Errorf("drop a role the source does not have: %w", err)
			}
		}
	}

	compare := func(database, sql string, want []string) error {
		got, err := query(database, sql)
		if err != nil {
			return err
		}
		diffs := inventoryDiff(want, got)
		if len(diffs) == 0 {
			return nil
		}
		const shown = 5
		more := ""
		if len(diffs) > shown {
			more = fmt.Sprintf("; and %d more", len(diffs)-shown)
			diffs = diffs[:shown]
		}
		return refuse("copy_incomplete", "the restored copy of %s differs from the source, seen from database %s: %s%s", store.Service, database, strings.Join(diffs, "; "), more)
	}
	if err := compare("template1", rolesQuery, want.Roles); err != nil {
		return err
	}
	if err := compare("template1", databaseDetailsQuery, want.Databases); err != nil {
		return err
	}
	objects := objectsQuery
	if want.Major < 17 {
		// Postgres 17 added MAINTAIN to owners' default privileges. Older
		// dumps cannot express it. Still check grants to anyone else.
		objects += ` WHERE NOT (a.privilege_type = 'MAINTAIN' AND a.grantee = o.owner AND NOT a.is_grantable)`
	}
	for _, name := range names {
		if err := compare(name, objects, want.Objects[name]); err != nil {
			return err
		}
	}
	return nil
}

// inventoryDiff describes every line that only one side has.
func inventoryDiff(want, got []string) []string {
	only := func(lines, other []string, label string) []string {
		seen := make(map[string]bool, len(other))
		for _, line := range other {
			seen[line] = true
		}
		var out []string
		for _, line := range lines {
			if !seen[line] {
				out = append(out, label+" "+line)
			}
		}
		slices.Sort(out)
		return out
	}
	return append(only(want, got, "missing"), only(got, want, "unexpected")...)
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
