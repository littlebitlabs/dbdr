// Package clickhouse implements dumper.Dumper for ClickHouse using the
// native TCP protocol.
package clickhouse

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/limit"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

func init() {
	dumper.Register(config.ClickHouse, New)
}

// Dumper is the ClickHouse backend for dumper.Dumper.
type Dumper struct {
	conn driver.Conn
	// partsDenied: the login may not read system.parts (see noParts).
	partsDenied bool
	// hidden is set while views are detached for a load (BeforeLoad).
	hidden hiddenTables
	// said is what a load has told once (see nativeLoader.say).
	said map[string]bool

	// facts are what the rows of the tables say about a portable dump of
	// them, by "<database>/<table>" (see portableFacts).
	facts map[string]*tableFacts
	// span is the range of the server's Date32 and DateTime64.
	span *span
	// printed are the lines that say has printed.
	printed []string
}

// New constructs an unconnected ClickHouse Dumper.
func New() dumper.Dumper { return &Dumper{} }

// Connect opens a native-protocol connection to ClickHouse.
func (d *Dumper) Connect(ctx context.Context, cfg *config.Config) error {
	// cfg.Database is empty for --list-databases (there's no target
	// database yet); ClickHouse still requires some database name in the
	// handshake, and every server has "default".
	authDatabase := cfg.Database
	if authDatabase == "" {
		authDatabase = "default"
	}

	opts, err := clientOptions(cfg)
	if err != nil {
		return err
	}
	opts.Auth.Database = authDatabase
	conn, err := ch.Open(opts)
	if err != nil {
		return fmt.Errorf("clickhouse: open connection: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := conn.Ping(pingCtx); err != nil {
		_ = conn.Close()
		return fmt.Errorf("clickhouse: ping %s:%d: %w", cfg.Hostname, cfg.Port, err)
	}

	d.conn = conn
	return nil
}

// clientOptions builds the native-protocol connection options, with TLS
// unless --tls=disable (bug 0006). The certificate is verified against
// the host name (or --tls-server-name) unless --tls=require.
func clientOptions(cfg *config.Config) (*ch.Options, error) {
	tlsCfg, err := cfg.TLS.ClientConfig(cfg.Hostname)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: %w", err)
	}
	opts := &ch.Options{
		Addr: []string{fmt.Sprintf("%s:%d", cfg.Hostname, cfg.Port)},
		Auth: ch.Auth{
			Database: cfg.Database,
			Username: cfg.Username,
			Password: cfg.Password,
		},
		TLS:         tlsCfg,
		DialTimeout: dialTimeout,
		Settings:    ch.Settings{},
	}
	for _, s := range querySettings(cfg.Limits) {
		opts.Settings[s.name] = s.value
	}
	if rate := cfg.Limits.Rate; rate != nil {
		// The client leaves TLS to a DialContext it is given.
		dial := rate.Dial((&net.Dialer{Timeout: dialTimeout}).DialContext)
		opts.DialContext = func(ctx context.Context, addr string) (net.Conn, error) {
			c, err := dial(ctx, "tcp", addr)
			if err != nil || tlsCfg == nil {
				return c, err
			}
			tc := tls.Client(c, tlsCfg)
			hctx, cancel := context.WithTimeout(ctx, dialTimeout)
			defer cancel()
			if err := tc.HandshakeContext(hctx); err != nil {
				_ = c.Close()
				return nil, err
			}
			return tc, nil
		}
		// The client's read timeout (five minutes) is for a whole block,
		// which may take longer at the rate asked for. TCP keepalive
		// still ends a connection to a dead server.
		opts.ReadTimeout = 24 * time.Hour
	}
	return opts, nil
}

const dialTimeout = 10 * time.Second

type setting struct{ name, value string }

// querySettings is what --max-threads, --max-memory and --max-rate add
// to every query, over TCP and HTTP alike.
func querySettings(l limit.Limits) []setting {
	var s []setting
	if l.Threads > 0 {
		s = append(s, setting{"max_threads", strconv.Itoa(l.Threads)})
	}
	if l.Memory > 0 {
		s = append(s, setting{"max_memory_usage", strconv.FormatInt(l.Memory, 10)})
	}
	if n := l.Rate.PerSecond(); n > 0 {
		s = append(s,
			// The connections are paced by dbdr. This paces reads that
			// send nothing: range boundaries and checksums.
			setting{"max_execution_speed_bytes", strconv.FormatInt(n, 10)},
			// From the start of the query, not after ten seconds.
			setting{"timeout_before_checking_execution_speed", "0"},
			// A query slowed on purpose must not be ended for being slow.
			setting{"min_execution_speed", "0"},
			setting{"min_execution_speed_bytes", "0"},
		)
	}
	return s
}

// Close releases the underlying connection.
func (d *Dumper) Close() error {
	if d.conn == nil {
		return nil
	}
	return d.conn.Close()
}

// reconnect replaces d.conn with a fresh connection. Used by chunked data
// extraction to recover from a broken connection before retrying a failed
// chunk -- a network-level error (timeout, reset) likely leaves the
// existing TCP connection unusable, so simply re-querying on it would
// probably fail immediately again.
func (d *Dumper) reconnect(ctx context.Context, cfg *config.Config) error {
	if d.conn != nil {
		_ = d.conn.Close()
	}
	return d.Connect(ctx, cfg)
}

// Exec runs a single DDL/DML statement, for `dbdr restore` replaying a
// schema.sql's CREATE statements.
func (d *Dumper) Exec(ctx context.Context, statement string) error {
	if d.conn == nil {
		return fmt.Errorf("clickhouse: not connected")
	}
	// The SET in a dump reaches one connection of the pool.
	if len(statement) > 6 && strings.EqualFold(statement[:6], "INSERT") {
		ctx = withSettings(ctx, []setting{timeInput})
	}
	if err := d.conn.Exec(ctx, statement); err != nil {
		return err
	}
	if strings.HasPrefix(statement, "SET "+timeInput.name) {
		d.sayReadsOtherwise(ctx)
	}
	return nil
}

// Finalize is a no-op for ClickHouse -- materialized views are already
// fully live by the time RestoreNative/Exec finish (see the package doc in
// native.go), so there's nothing left to do after schema+data load.
func (d *Dumper) Finalize(ctx context.Context, cfg *config.Config) error {
	return nil
}

// internalDatabases are ClickHouse-managed databases that are never
// meaningful dump targets, so --list-databases omits them.
var internalDatabases = map[string]bool{
	"system":             true,
	"information_schema": true,
	"INFORMATION_SCHEMA": true,
	"default":            true,
}

// ListDatabases returns every non-internal database name visible on the
// connected server, in the order ClickHouse's system.databases reports
// them. "system", "information_schema"/"INFORMATION_SCHEMA", and
// "default" are always ClickHouse-managed (or its default scratch
// database) rather than a real dump target, so they're filtered out.
func (d *Dumper) ListDatabases(ctx context.Context) ([]string, error) {
	if d.conn == nil {
		return nil, fmt.Errorf("clickhouse: not connected")
	}

	rows, err := d.conn.Query(ctx, "SELECT name FROM system.databases ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("query system.databases: %w", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan system.databases row: %w", err)
		}
		if internalDatabases[name] {
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate system.databases: %w", err)
	}

	return names, nil
}

// Dump writes a dependency-ordered schema (and, unless cfg.SchemaOnly,
// data) dump of cfg.Database to w.
func (d *Dumper) Dump(ctx context.Context, w io.Writer, cfg *config.Config) (err error) {
	if d.conn == nil {
		return fmt.Errorf("clickhouse: not connected")
	}

	entities, err := d.entities(ctx, cfg.Database)
	if err != nil {
		return fmt.Errorf("clickhouse: introspect database %q: %w", cfg.Database, err)
	}
	if entities, err = applyTableFilter(entities, cfg, !cfg.DataOnly); err != nil {
		return err
	}
	if err := d.sayLeftOut(ctx, safe.Stderr, entities, cfg); err != nil {
		return err
	}
	if len(entities) == 0 {
		fmt.Fprintf(w, "-- dbdr: ClickHouse dump of database %q\n", cfg.Database)
		fmt.Fprintf(w, "-- database %q has no tables, views, or dictionaries\n", cfg.Database)
		if !cfg.DataOnly {
			fmt.Fprintln(w)
			fmt.Fprintf(w, "CREATE DATABASE IF NOT EXISTS %s;\n", quoteIdent(cfg.Database))
		}
		return nil
	}

	ordered, cyclic := topoSort(entities)
	mvTargets := mvTargetSet(ordered)
	if !cfg.SchemaOnly {
		if err := planSQLRows(ctx, d, withRows(ordered, cfg, mvTargets)); err != nil {
			return fmt.Errorf("clickhouse: %w", err)
		}
	}

	fmt.Fprintf(w, "-- dbdr: ClickHouse dump of database %q\n", cfg.Database)
	fmt.Fprintf(w, "-- generated: %s\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(w, "-- entities: %d\n", len(ordered))
	if cfg.SchemaOnly {
		fmt.Fprintf(w, "-- mode: schema-only\n")
	}
	if cfg.DataOnly {
		fmt.Fprintf(w, "-- mode: data-only (assumes schema, including any materialized views,\n")
		fmt.Fprintf(w, "-- already exists at the destination)\n")
	}
	if len(cyclic) > 0 {
		fmt.Fprintf(w, "-- warning: dependency cycle detected among: %v (order falls back to alphabetical for these)\n", safe.Line(fmt.Sprint(cyclic)))
	}
	if !cfg.DumpMVData && !cfg.SchemaOnly && !cfg.DataOnly {
		fmt.Fprintf(w, "-- mode: --rebuild-mv-data. Materialized view data is repopulated live via\n")
		fmt.Fprintf(w, "-- triggers, not dumped (see the README for what that loses). All schema is\n")
		fmt.Fprintf(w, "-- written before any data, so every view/MV exists before its source\n")
		fmt.Fprintf(w, "-- table's data streams in below.\n")
	}
	if !cfg.AddDropStatement && !cfg.DataOnly {
		fmt.Fprintf(w, "-- mode: no DROP statements (see --add-drop-statement in the README).\n")
		fmt.Fprintf(w, "-- CREATE will fail loudly on any object that already exists at the\n")
		fmt.Fprintf(w, "-- destination, rather than silently replacing it.\n")
	}
	fmt.Fprintln(w)

	if !cfg.DataOnly {
		fmt.Fprintf(w, "CREATE DATABASE IF NOT EXISTS %s;\n\n", quoteIdent(cfg.Database))
	}
	writeTimeInput(w, cfg)

	// Whenever the dump carries schema with DROP statements, the views go
	// first. writeSchema leaves a view's own DROP out and relies on this
	// preamble; when it was written only for a combined dump, a
	// schema-only dump dropped the tables and then failed on the first
	// view that was still there (bug 0015).
	if dropsViewsFirst(cfg) {
		writeDropViewsPreamble(w, cfg.Database, ordered)
	}

	if cfg.SchemaOnly {
		for _, e := range ordered {
			if err := writeSchema(w, e, cfg); err != nil {
				return fmt.Errorf("clickhouse: write schema for %s: %w", e.Name, err)
			}
		}
		return nil
	}

	spool, err := compress.OpenSpool(cfg.Output, cfg.EncryptTo)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := spool.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("remove spool file: %w", cerr)
		}
	}()

	warnRebuiltByViews(safe.Stderr, ordered, cfg.DumpMVData)
	leaveElsewhere(safe.Stderr, ordered, cfg)

	if cfg.DataOnly {
		// No schema at all -- just the data, in the same dependency
		// order as every other mode, and using the same rules for which
		// entities' data gets written (see shouldDumpData).
		for _, e := range ordered {
			if !shouldDumpData(e, cfg.DumpMVData, mvTargets) {
				continue
			}
			if err := writeData(ctx, d, w, e, cfg, spool); err != nil {
				return fmt.Errorf("clickhouse: write data for %s: %w", e.Name, err)
			}
		}
		return nil
	}

	if cfg.DumpMVData {
		// Exact-snapshot mode: each entity's schema is immediately
		// followed by its own data, matching the dependency order
		// (source tables before the views/MVs that read from them).
		for _, e := range ordered {
			if err := writeSchema(w, e, cfg); err != nil {
				return fmt.Errorf("clickhouse: write schema for %s: %w", e.Name, err)
			}
			if !shouldDumpData(e, cfg.DumpMVData, mvTargets) {
				continue
			}
			if err := writeData(ctx, d, w, e, cfg, spool); err != nil {
				return fmt.Errorf("clickhouse: write data for %s: %w", e.Name, err)
			}
		}
		return nil
	}

	// Trigger-repopulation mode: write every CREATE statement first, then
	// every INSERT, so materialized views already exist by the time any
	// source table's data loads.
	//
	// But a view whose target this dump has the rows of, or that writes
	// outside this database, must not add to it: it comes after the rows.
	late := lateViews(ordered)
	schema := func(want bool) error {
		for _, e := range ordered {
			if late[e.Name] != want {
				continue
			}
			if err := writeSchema(w, e, cfg); err != nil {
				return fmt.Errorf("clickhouse: write schema for %s: %w", e.Name, err)
			}
		}
		return nil
	}
	if err := schema(false); err != nil {
		return err
	}
	fmt.Fprintf(w, "-- ----------------------------\n")
	fmt.Fprintf(w, "-- Data\n")
	fmt.Fprintf(w, "-- ----------------------------\n\n")
	for _, e := range ordered {
		if !shouldDumpData(e, cfg.DumpMVData, mvTargets) {
			continue
		}
		if err := writeData(ctx, d, w, e, cfg, spool); err != nil {
			return fmt.Errorf("clickhouse: write data for %s: %w", e.Name, err)
		}
	}
	return schema(true)
}

// withRows returns those of entities whose rows a dump holds.
func withRows(entities []*entity, cfg *config.Config, mvTargets map[string]bool) []*entity {
	var out []*entity
	for _, e := range entities {
		if shouldDumpData(e, cfg.DumpMVData, mvTargets) {
			out = append(out, e)
		}
	}
	return out
}

// dropsViewsFirst reports whether a dump starts by dropping the database's
// views: whenever it carries schema and --add-drop-statement is set.
func dropsViewsFirst(cfg *config.Config) bool {
	return cfg.AddDropStatement && !cfg.DataOnly
}
