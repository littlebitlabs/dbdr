package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/config"
)

// ServerVersion returns the server's version, e.g. "17.10".
func (d *Dumper) ServerVersion(ctx context.Context) (string, error) {
	for _, conn := range d.conns {
		if conn.IsClosed() {
			continue
		}
		var v string
		if err := conn.QueryRow(ctx, "SHOW server_version").Scan(&v); err != nil {
			return "", err
		}
		return v, nil
	}
	return "", fmt.Errorf("postgres: not connected")
}

// checksumSettings make a row's text form the same on every server and
// in every session, so that the checksum of a table depends on its rows
// alone. They are set for the one query and reset after it.
var checksumSettings = [][2]string{
	{"extra_float_digits", "3"},
	{"DateStyle", "ISO, YMD"},
	{"IntervalStyle", "postgres"},
	{"TimeZone", "UTC"},
	{"bytea_output", "hex"},
}

// ProfileTable counts a table's own rows and, if checksum is set, sums a
// 64-bit hash of each row's text form. A sum does not depend on the
// order of the rows. During a dump the query runs inside the dump's
// snapshot, so it describes exactly the rows the dump holds.
func (d *Dumper) ProfileTable(ctx context.Context, cfg *config.Config, database, table string, checksum bool) (int64, string, error) {
	var conn *pgx.Conn
	var err error
	if d.snapConn != nil && d.snapDB == database {
		conn, err = d.snapshot(ctx, database)
	} else {
		conn, err = d.ensureDB(ctx, database)
	}
	if err != nil {
		return 0, "", err
	}
	// A count of the rows a policy lets this login see is not the
	// table's count: refuse rather than report it (bug 0019).
	if err := rowSecurityOff(ctx, conn); err != nil {
		return 0, "", err
	}
	schema, name, err := tableOf(ctx, conn, cfg, table)
	if err != nil {
		return 0, "", err
	}
	target := quoteIdent(schema) + "." + quoteIdent(name)

	// A table's own rows, without those of tables that inherit from it,
	// which are profiled under their own names. A partitioned table has
	// none of its own; it is profiled whole, which is how the portable
	// format carries it.
	var relkind string
	if err := conn.QueryRow(ctx, `SELECT c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&relkind); err != nil {
		return 0, "", fmt.Errorf("look up %s: %w", target, err)
	}
	from := "ONLY " + target
	if relkind == "p" {
		from = target
	}
	condition, marked, err := markedRows(ctx, conn, cfg, database, table, schema, name)
	if err != nil {
		return 0, "", err
	}
	if marked {
		from = "(SELECT * FROM " + rowsWhere(schema, name, condition) + ")"
	}

	var rows int64
	if !checksum {
		err := conn.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s", from)).Scan(&rows)
		return rows, "", explainRowSecurity(err)
	}

	for _, s := range checksumSettings {
		if _, err := conn.Exec(ctx, fmt.Sprintf("SET %s = %s", s[0], quoteLiteral(s[1]))); err != nil {
			return 0, "", fmt.Errorf("set %s: %w", s[0], err)
		}
	}
	defer func() {
		for _, s := range checksumSettings {
			_, _ = conn.Exec(ctx, "RESET "+s[0])
		}
	}()
	var sum string
	q := fmt.Sprintf("SELECT count(*), coalesce(sum(hashtextextended(t::text, 0)::numeric), 0)::text FROM %s t", from)
	if err := conn.QueryRow(ctx, q).Scan(&rows, &sum); err != nil {
		return 0, "", explainRowSecurity(err)
	}
	return rows, "pg-hashtextextended-sum:" + sum, nil
}
