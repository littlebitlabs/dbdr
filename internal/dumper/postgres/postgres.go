// Package postgres implements dumper.Dumper for Postgres.
//
// Unlike ClickHouse/MySQL, a Postgres connection is permanently scoped to
// the database it dialed -- there's no cross-database query and no
// USE/qualified db.schema.table addressing. So instead of one connection
// that switches cfg.Database on each call, the Dumper here holds a small
// cache of connections keyed by database name (see ensureDB) and dials a
// fresh one the first time a given database is touched. Every exported
// method routes through ensureDB, so callers (main.go, restore.go) don't
// need to know this backend works differently -- they just set
// cfg.Database and call the same Dumper methods ClickHouse uses.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/limit"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

func init() {
	dumper.Register(config.Postgres, New)
}

// maintenanceDatabase is the database every Postgres server has, used as a
// place to connect from when creating or listing other databases (you
// can't CREATE DATABASE while connected to the database being created).
const maintenanceDatabase = "postgres"

// Dumper is the Postgres backend for dumper.Dumper.
type Dumper struct {
	hostname string
	port     int
	username string
	password string
	tls      config.TLS
	limits   limit.Limits

	conns map[string]*pgx.Conn // database name -> live connection

	// snapConn is the connection that holds the open snapshot of
	// database snapDB, once a dump of it has begun (see snapshot).
	snapConn *pgx.Conn
	snapDB   string

	// currentDatabase is which of conns Exec should route a statement to
	// by default, set by CREATE DATABASE sniffing (see Exec) so schema.sql
	// replay tracks database context the way a psql session's \c would,
	// without Exec's signature needing a database parameter.
	currentDatabase string

	// dialed is how many connections were made.
	dialed int

	// restore is what Connect was given: a CREATE EXTENSION statement has
	// to know which of the extension's rows the dump holds (see
	// createExtension).
	restore config.Config

	// notGranted is the server's warning that a GRANT or REVOKE did
	// nothing, or less than it says: the login has a privilege on the
	// object, and not the right to grant it. That is no error to the server.
	notGranted string

	// facts are what the rows of the tables in the snapshot say about a
	// portable dump of them, by "<database>/<table>" (see portableFacts).
	facts map[string]*tableFacts
}

// New constructs an unconnected Postgres Dumper.
func New() dumper.Dumper {
	return &Dumper{conns: make(map[string]*pgx.Conn)}
}

// Connect records connection parameters and opens an initial connection
// (to cfg.Database if set, otherwise the maintenance database -- used by
// --list-databases and --database=all before any target database is
// known).
func (d *Dumper) Connect(ctx context.Context, cfg *config.Config) error {
	d.hostname = cfg.Hostname
	d.port = cfg.Port
	d.username = cfg.Username
	d.password = cfg.Password
	d.tls = cfg.TLS
	d.limits = cfg.Limits
	d.restore = *cfg

	initialDB := cfg.Database
	if initialDB == "" {
		initialDB = maintenanceDatabase
	}
	_, err := d.ensureDB(ctx, initialDB)
	return err
}

// ensureDB returns a live connection to database, dialing and caching a
// fresh one if this is the first time it's been touched this run.
func (d *Dumper) ensureDB(ctx context.Context, database string) (*pgx.Conn, error) {
	if conn, ok := d.conns[database]; ok {
		if !conn.IsClosed() {
			return conn, nil
		}
		// pgx closes a connection that hit a network error. Dial a new
		// one, so that a retry does not fail on the dead one.
		delete(d.conns, database)
	}

	cc, err := d.connConfig(database)
	if err != nil {
		return nil, err
	}
	cc.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if n.Code == "01007" || n.Code == "01006" { // not granted, not revoked
			d.notGranted = n.Message
		}
	}
	if run := d.restore.SessionName; run != "" {
		d.dialed++
		cc.RuntimeParams["application_name"] = sessionName(run, d.dialed)
	}
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect to database %q: %w", database, err)
	}

	if n := d.limits.Threads; n > 0 {
		if _, err := conn.Exec(ctx, limitWorkersSQL(n)); err != nil {
			_ = conn.Close(ctx)
			return nil, fmt.Errorf("postgres: --max-threads: %w", err)
		}
	}

	d.conns[database] = conn
	return conn, nil
}

// limitWorkersSQL caps the parallel workers of a session's queries and
// index builds so that a query runs in at most threads processes: its own
// and the workers. It never raises what the server or the login has set.
func limitWorkersSQL(threads int) string {
	return fmt.Sprintf(`SELECT set_config(name, least(setting::int, %d)::text, false) FROM pg_settings WHERE name IN ('max_parallel_workers_per_gather', 'max_parallel_maintenance_workers')`, threads-1)
}

// snapshot returns the connection a dump of database reads through, with
// a REPEATABLE READ, READ ONLY transaction open on it. Everything one
// run of dbdr reads of that database -- the catalog, every range of every
// table, the sequences -- then comes from one moment, however long the
// run takes and whatever is written meanwhile (issue #22). A schema file
// and a data file written by the same run (--schema-output) share it.
//
// The snapshot is the transaction, and the transaction is the
// connection: if that connection is lost, or the transaction fails, what
// has been written is of one moment and anything read afterwards would
// be of another. That is an error, never a silent second snapshot.
//
// Sequence values are not transactional: they are read as they are when
// the schema is written, which is after the snapshot was taken, so each
// is at or above every value its column holds in the dump.
//
// Starting on another database ends the previous one's transaction, so
// its snapshot does not hold back vacuum for the rest of the run.
func (d *Dumper) snapshot(ctx context.Context, database string) (*pgx.Conn, error) {
	if d.snapConn != nil && d.snapDB == database {
		switch {
		case d.snapConn.IsClosed():
			return nil, fmt.Errorf("postgres: the connection that held the snapshot of database %q was lost. What was read before is of one moment and the rest would be of another; run the dump again", database)
		case d.snapConn.PgConn().TxStatus() != 'T':
			return nil, fmt.Errorf("postgres: the snapshot transaction of database %q has failed or ended; run the dump again", database)
		}
		return d.snapConn, nil
	}
	if d.snapConn != nil && !d.snapConn.IsClosed() {
		_, _ = d.snapConn.Exec(ctx, "ROLLBACK")
	}
	d.snapConn, d.snapDB = nil, ""

	conn, err := d.ensureDB(ctx, database)
	if err != nil {
		return nil, err
	}
	// A dump must hold every row of every table it holds: a query a
	// row-level security policy would filter is refused (bug 0019).
	if err := rowSecurityOff(ctx, conn); err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		return nil, fmt.Errorf("postgres: open a snapshot of database %q: %w", database, err)
	}
	d.snapConn, d.snapDB = conn, database
	return conn, nil
}

// connConfig builds the connection settings for database. TLS is set on
// the parsed config directly, never through the URL's sslmode, so there is
// no "prefer"/"allow" plain-text fallback: with TLS on, every address pgx
// tries uses the same TLS settings, and a server that refuses TLS is an
// error (bug 0007). The certificate is verified unless --tls=require.
func (d *Dumper) connConfig(database string) (*pgx.ConnConfig, error) {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(d.username, d.password),
		Host:     net.JoinHostPort(d.hostname, strconv.Itoa(d.port)),
		Path:     "/" + database,
		RawQuery: "sslmode=disable", // TLS, if any, is set below and has no fallback
	}
	cc, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, fmt.Errorf("postgres: connection settings: %w", err)
	}
	tlsCfg, err := d.tls.ClientConfig(d.hostname)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	cc.TLSConfig = tlsCfg
	// A server may have it off, and then reads a backslash in a string as an
	// escape, whatever a schema file or a statement of dbdr meant by it.
	cc.RuntimeParams["standard_conforming_strings"] = "on"
	if rate := d.limits.Rate; rate != nil {
		cc.DialFunc = pgconn.DialFunc(rate.Dial(cc.DialFunc))
	}
	for _, fb := range cc.Fallbacks {
		fb.TLSConfig = tlsCfg
	}
	return cc, nil
}

// Close releases every connection opened during this run.
func (d *Dumper) Close() error {
	var firstErr error
	for _, conn := range d.conns {
		if err := conn.Close(context.Background()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// isDuplicateDatabase reports whether err is Postgres's "database already
// exists" error (SQLSTATE 42P04), so CREATE DATABASE replay can stay
// idempotent the same way ClickHouse's IF NOT EXISTS does -- Postgres has
// no IF NOT EXISTS clause for CREATE DATABASE, so this is the equivalent
// check done after the fact instead of before.
func isDuplicateDatabase(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "42P04"
	}
	return false
}

// internalDatabases are never meaningful dump targets.
var internalDatabases = map[string]bool{
	"template0": true,
	"template1": true,
}

// ListDatabases returns every non-template database name visible on the
// connected server.
func (d *Dumper) ListDatabases(ctx context.Context) ([]string, error) {
	conn, err := d.ensureDB(ctx, maintenanceDatabase)
	if err != nil {
		return nil, err
	}

	rows, err := conn.Query(ctx, "SELECT datname FROM pg_database WHERE datistemplate = false ORDER BY datname")
	if err != nil {
		return nil, fmt.Errorf("query pg_database: %w", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan pg_database row: %w", err)
		}
		if internalDatabases[name] {
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pg_database: %w", err)
	}
	sort.Strings(names)
	return names, nil
}

// Exec runs a single DDL/DML statement, for `dbdr restore` replaying a
// schema.sql's CREATE statements. It special-cases CREATE DATABASE: since
// Postgres requires connecting to a different database to create one, and
// has no IF NOT EXISTS for it, Exec creates the database via the
// maintenance connection (treating "already exists" as success) and
// switches currentDatabase so subsequent statements land on the right
// connection -- schema.sql always has CREATE DATABASE first for a given
// database's section (see the top-level Dump), so this mirrors a psql
// session's \c without needing a database parameter on Exec itself.
func (d *Dumper) Exec(ctx context.Context, statement string) error {
	if name, ok := parseCreateDatabase(statement); ok {
		maint, err := d.ensureDB(ctx, maintenanceDatabase)
		if err != nil {
			return err
		}
		if _, err := maint.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", quoteIdent(name))); err != nil && !isDuplicateDatabase(err) {
			// The server looks at the right to create one first, and only
			// then whether it is there.
			var there bool
			if !isInsufficientPrivilege(err) || maint.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&there) != nil || !there {
				return fmt.Errorf("create database %q: %w", name, err)
			}
		}
		d.currentDatabase = name
		// Ensure the connection is dialed now so a later Exec on this
		// database doesn't have to special-case "not yet connected".
		_, err = d.ensureDB(ctx, name)
		return err
	}

	if d.currentDatabase == "" {
		return fmt.Errorf("postgres: no database selected yet (expected a CREATE DATABASE statement first)")
	}
	conn, err := d.ensureDB(ctx, d.currentDatabase)
	if err != nil {
		return err
	}
	if name, ok := parseCreateExtension(statement); ok && len(d.restore.ExtensionRows) > 0 {
		return d.createExtension(ctx, conn, name, statement)
	}
	d.notGranted = ""
	_, err = conn.Exec(ctx, statement)
	if err == nil && d.notGranted != "" {
		fmt.Fprintf(safe.Stderr, "warning: not applied, or not all of it: %s\n  %s\n  Run it yourself, as a role that may, if this database needs it\n", statement, d.notGranted)
	}
	return err
}

// parseCreateDatabase extracts the database name from a `CREATE DATABASE
// "name";` statement (with or without quoting), as emitted by this
// package's own schema writer. Returns ok=false for anything else.
func parseCreateDatabase(statement string) (name string, ok bool) {
	s := strings.TrimSpace(statement)
	s = strings.TrimSuffix(s, ";")
	const prefix = "CREATE DATABASE "
	if !strings.HasPrefix(strings.ToUpper(s), strings.ToUpper(prefix)) {
		return "", false
	}
	rest := strings.TrimSpace(s[len(prefix):])
	if len(rest) >= 2 && rest[0] == '"' && rest[len(rest)-1] == '"' {
		rest = strings.ReplaceAll(rest[1:len(rest)-1], `""`, `"`)
	}
	if rest == "" {
		return "", false
	}
	return rest, true
}

// Dump writes a dependency-ordered schema-only dump of cfg.Database to w.
// The data (INSERT-statement) path is not implemented yet -- use
// --format=native paired with --schema-only in the meantime.
func (d *Dumper) Dump(ctx context.Context, w io.Writer, cfg *config.Config) error {
	if !cfg.SchemaOnly {
		return fmt.Errorf("postgres: --format=sql data dump is not implemented yet; use --format=native (paired with --schema-only) instead")
	}
	return d.dumpSchema(ctx, w, cfg)
}

// Finalize refreshes every materialized view left in the WITH NO DATA
// state (see entity.hasData and the package doc in native.go) across
// every database touched during this run. Postgres tracks "not yet
// populated" itself (pg_matviews.ispopulated), so no bookkeeping of which
// matviews were created is needed here -- this is safe to call even when
// nothing needs refreshing.
func (d *Dumper) Finalize(ctx context.Context, cfg *config.Config) error {
	var names []string
	for name := range d.conns {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, dbName := range names {
		// A connection may be lost by now: the server was restarted during
		// the load, and only the load needed a new one. pgx finds that out
		// when it uses it.
		conn, err := d.ensureDB(ctx, dbName)
		if err == nil && conn.Ping(ctx) != nil {
			conn, err = d.ensureDB(ctx, dbName)
		}
		if err != nil {
			return err
		}
		rows, err := conn.Query(ctx, `SELECT schemaname, matviewname FROM pg_matviews WHERE NOT ispopulated`)
		if err != nil {
			return fmt.Errorf("postgres: query pg_matviews in %q: %w", dbName, err)
		}

		type matview struct{ schema, name string }
		var pending []matview
		for rows.Next() {
			var mv matview
			if err := rows.Scan(&mv.schema, &mv.name); err != nil {
				rows.Close()
				return fmt.Errorf("postgres: scan pg_matviews row: %w", err)
			}
			pending = append(pending, mv)
		}
		rowErr := rows.Err()
		rows.Close()
		if rowErr != nil {
			return fmt.Errorf("postgres: iterate pg_matviews in %q: %w", dbName, rowErr)
		}

		for _, mv := range pending {
			target := quoteIdent(mv.schema) + "." + quoteIdent(mv.name)
			fmt.Fprintf(safe.Stderr, "refreshing materialized view %s.%s...", dbName, target)
			if _, err := conn.Exec(ctx, fmt.Sprintf("REFRESH MATERIALIZED VIEW %s", target)); err != nil {
				fmt.Fprintln(safe.Stderr)
				return fmt.Errorf("postgres: refresh materialized view %s.%s: %w", dbName, target, err)
			}
			fmt.Fprintln(safe.Stderr, " done")
		}
	}
	return nil
}
