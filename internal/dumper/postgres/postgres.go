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
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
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
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect to database %q: %w", database, err)
	}

	d.conns[database] = conn
	return conn, nil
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
			return fmt.Errorf("create database %q: %w", name, err)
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
	_, err = conn.Exec(ctx, statement)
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
	rest = strings.Trim(rest, `"`)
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

func (d *Dumper) dumpSchema(ctx context.Context, w io.Writer, cfg *config.Config) error {
	conn, err := d.snapshot(ctx, cfg.Database)
	if err != nil {
		return err
	}

	entities, err := introspect(ctx, conn)
	if err != nil {
		return fmt.Errorf("postgres: introspect database %q: %w", cfg.Database, err)
	}
	if entities, err = applyTableFilter(entities, cfg, true); err != nil {
		return err
	}

	// What the database has and this file will not: said on the
	// terminal and in the file's header, by name, and with
	// --strict-schema an error before anything is written (issue #39).
	missing, err := introspectLeftOut(ctx, conn)
	if err != nil {
		return fmt.Errorf("postgres: database %q: %w", cfg.Database, err)
	}
	if cfg.StrictSchema {
		if err := leftOutError(cfg.Database, missing); err != nil {
			return err
		}
	}

	fmt.Fprintf(w, "-- dbdr: Postgres dump of database %q\n", cfg.Database)
	fmt.Fprintf(w, "-- generated: %s\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(w, "-- entities: %d\n", len(entities))
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "note: database %q has objects this schema dump does not write (--strict-schema makes this an error):\n", cfg.Database)
		fmt.Fprintf(w, "--\n-- NOT IN THIS FILE: the source database has these objects, and dbdr does\n")
		fmt.Fprintf(w, "-- not dump them. Recreate them yourself (pg_dump --schema-only writes them).\n")
		for _, line := range leftOutLines(missing) {
			cfg.Report.AddLeftOut(cfg.Database, line)
			fmt.Fprintf(os.Stderr, "  %s\n", line)
			fmt.Fprintf(w, "--   %s\n", strings.ReplaceAll(line, "\n", " "))
		}
		fmt.Fprintf(w, "--\n")
	}

	// Postgres has no CREATE DATABASE IF NOT EXISTS -- Exec() special-cases
	// this statement (creating the database via the maintenance connection
	// and treating "already exists" as success) to stay idempotent like
	// the other backends despite the raw SQL text differing. See Exec.
	fmt.Fprintf(w, "-- note: Postgres has no CREATE DATABASE IF NOT EXISTS; dbdr restore\n")
	fmt.Fprintf(w, "-- makes this idempotent on its own (see README), but replaying this file\n")
	fmt.Fprintf(w, "-- with a different SQL client against an existing database will error here.\n")
	fmt.Fprintln(w)
	fmt.Fprintf(w, "CREATE DATABASE %s;\n\n", quoteIdent(cfg.Database))

	if len(entities) == 0 {
		fmt.Fprintf(w, "-- database %q has no tables, views, or materialized views\n", cfg.Database)
		return nil
	}

	writeSchemaCreates(w, entities)

	ordered, cyclic := topoSort(entities)
	if len(cyclic) > 0 {
		// A cycle no longer stops the file from being applied: foreign
		// keys are added after every table exists (bug 0018). It still
		// matters for data, which is loaded with the foreign keys in
		// place, so it is said here and on the terminal.
		note := fmt.Sprintf("dependency cycle among: %v (created in alphabetical order; their foreign keys are added after every table exists, and a data load into them can be refused by those foreign keys)", cyclic)
		fmt.Fprintf(w, "-- note: %s\n\n", note)
		fmt.Fprintf(os.Stderr, "note: %s\n", note)
	}

	fmt.Fprintf(w, "-- note: materialized views are created WITH NO DATA and populated by\n")
	fmt.Fprintf(w, "-- `dbdr restore`'s Finalize step after base table data is loaded --\n")
	fmt.Fprintf(w, "-- Postgres has no live-trigger repopulation the way ClickHouse does, and\n")
	fmt.Fprintf(w, "-- COPY is rejected against a materialized view (see README).\n\n")

	if cfg.AddDropStatement {
		writeDropPreamble(w, ordered)
	}

	for _, e := range ordered {
		if err := writeSchema(w, e, cfg.AddDropStatement); err != nil {
			return fmt.Errorf("postgres: write schema for %s: %w", e.qualifiedName(), err)
		}
	}

	// Partitions and inheritance children are created above as complete
	// tables of their own; here each goes back under its parent, so the
	// restored database is partitioned as the source was (bug 0016).
	if attach := attachStatements(ordered); len(attach) > 0 {
		fmt.Fprintf(w, "-- ----------------------------\n")
		fmt.Fprintf(w, "-- Attach partitions and inheritance children to their parents\n")
		fmt.Fprintf(w, "-- ----------------------------\n")
		for _, stmt := range attach {
			fmt.Fprintf(w, "%s;\n", stmt)
		}
		fmt.Fprintln(w)
	}

	// Foreign keys go in once every table exists and every partition is
	// attached, so neither the order of the tables nor a cycle among
	// them decides whether the file can be applied (bug 0018). A foreign
	// key on a partitioned table reaches its partitions from here.
	if fks := foreignKeyStatements(ordered); len(fks) > 0 {
		fmt.Fprintf(w, "-- ----------------------------\n")
		fmt.Fprintf(w, "-- Foreign keys\n")
		fmt.Fprintf(w, "-- ----------------------------\n")
		for _, stmt := range fks {
			fmt.Fprintf(w, "%s;\n", stmt)
		}
		fmt.Fprintln(w)
	}

	// ALTER SEQUENCE ... OWNED BY needs the owning table to already exist
	// (the opposite ordering requirement from the sequence's own CREATE,
	// which must precede the table for its DEFAULT nextval() to resolve)
	// -- see ownedByStatement. Deferred to its own pass here, after every
	// table above has been created, same convention pg_dump itself uses.
	var seqEntities []*entity
	for _, e := range ordered {
		if e.Kind == kindSequence {
			seqEntities = append(seqEntities, e)
		}
	}
	if len(seqEntities) > 0 {
		fmt.Fprintf(w, "-- ----------------------------\n")
		fmt.Fprintf(w, "-- Link sequences to their owning column (needs the table to already exist)\n")
		fmt.Fprintf(w, "-- ----------------------------\n")
		for _, e := range seqEntities {
			fmt.Fprintf(w, "%s;\n", ownedByStatement(e))
		}
		fmt.Fprintln(w)
	}

	// GENERATED ... AS IDENTITY columns get their backing sequence created
	// implicitly by CREATE TABLE itself (unlike a classic owned/SERIAL
	// sequence, there's no separate CREATE SEQUENCE to emit) -- but COPY
	// doesn't advance that sequence's counter the way a normal INSERT
	// would, so without this, a restored table's next real INSERT can
	// collide with an id that's already present (verified live). Restore
	// its dump-time value with the same deferred setval() approach as
	// owned sequences above.
	idSeqs, err := introspectIdentitySequences(ctx, conn)
	if err != nil {
		return fmt.Errorf("postgres: introspect identity sequences: %w", err)
	}
	// Only for the tables this file creates: with --include-table or
	// --exclude-table, a setval() for a table that was left out would
	// name a sequence the restore never made.
	inFile := make(map[string]bool, len(ordered))
	for _, e := range ordered {
		inFile[e.key()] = true
	}
	n := 0
	for _, s := range idSeqs {
		if inFile[s.TableKey] {
			idSeqs[n] = s
			n++
		}
	}
	idSeqs = idSeqs[:n]
	if len(idSeqs) > 0 {
		fmt.Fprintf(w, "-- ----------------------------\n")
		fmt.Fprintf(w, "-- Restore identity column sequence counters (COPY doesn't advance them)\n")
		fmt.Fprintf(w, "-- ----------------------------\n")
		for _, s := range idSeqs {
			fmt.Fprintf(w, "SELECT setval(%s, %d, true);\n", quoteLiteral(s.SeqName), s.LastValue)
		}
		fmt.Fprintln(w)
	}

	return nil
}

// Finalize refreshes every materialized view left in the WITH NO DATA
// state (see entity.hasData and the package doc in native.go) across
// every database touched during this run. Postgres tracks "not yet
// populated" itself (pg_matviews.ispopulated), so no bookkeeping of which
// matviews were created is needed here -- this is safe to call even when
// nothing needs refreshing.
func (d *Dumper) Finalize(ctx context.Context, cfg *config.Config) error {
	for dbName, conn := range d.conns {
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
			fmt.Fprintf(os.Stderr, "refreshing materialized view %s.%s...", dbName, target)
			if _, err := conn.Exec(ctx, fmt.Sprintf("REFRESH MATERIALIZED VIEW %s", target)); err != nil {
				fmt.Fprintln(os.Stderr)
				return fmt.Errorf("postgres: refresh materialized view %s.%s: %w", dbName, target, err)
			}
			fmt.Fprintln(os.Stderr, " done")
		}
	}
	return nil
}
