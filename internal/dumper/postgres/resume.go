package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// EmptyTable removes what an interrupted load left in a table, for the
// load to be repeated. That load's session has to be over (see sessions.go). If
// it was not found, this waits for its transaction, for as long as lockWait.
//
// ONLY: the rows of a table that inherits from this one are a load of
// their own, and may be complete. A partitioned table has no rows of its
// own; it is loaded, and emptied, whole. Of a table that an extension
// registers, the extension's own rows stay.
func (d *Dumper) EmptyTable(ctx context.Context, cfg *config.Config, database, table string) error {
	conn, err := d.ensureDB(ctx, database)
	if err != nil {
		return err
	}
	schema, name, err := tableOf(ctx, conn, cfg, table)
	if err != nil {
		return err
	}
	target := quoteIdent(schema) + "." + quoteIdent(name)
	condition, marked, err := markedRows(ctx, conn, cfg, database, table, schema, name)
	if err != nil {
		return err
	}
	if marked {
		return emptied(ctx, conn, target, func() error {
			// Rows whose COMMIT is going on are not seen yet, and a DELETE
			// does not wait for them. This does, and keeps others from
			// adding some. It needs more than INSERT, so it is not taken
			// where the table is new and nobody else can see it.
			if _, err := conn.Exec(ctx, "LOCK TABLE ONLY "+target+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
			_, err := removeRows(ctx, conn, schema, name, condition)
			return err
		})
	}
	var relkind string
	if err := conn.QueryRow(ctx, `SELECT c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&relkind); err != nil {
		return fmt.Errorf("look up %s: %w", target, err)
	}
	only := "ONLY "
	if relkind == "p" {
		only = ""
	}
	return emptied(ctx, conn, target, func() error {
		_, err := conn.Exec(ctx, "TRUNCATE TABLE "+only+target)
		return err
	})
}

// emptied runs do, which empties target, in a transaction that does not wait
// for a lock for ever.
func emptied(ctx context.Context, conn *pgx.Conn, target string, do func() error) error {
	err := inTransaction(ctx, conn, func() error {
		if err := limitLockWait(ctx, conn); err != nil {
			return err
		}
		return do()
	})
	if err == nil {
		return nil
	}
	if why := explainLockWait(ctx, conn, err, target); why != err {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("empty %s: %w", target, why))
	}
	return fmt.Errorf("empty %s: %w", target, err)
}

// AlreadyExists reports whether err is the server's refusal to create an
// object that is there.
func (d *Dumper) AlreadyExists(err error) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return false
	}
	switch pe.Code {
	case "42P07", // table, index, sequence, view
		"42710", // type, trigger, policy, constraint, extension
		"42P06", // schema
		"42P04", // database
		"42723", // function
		"42701", // column
		"42P16": // a second primary key
		return true
	case "42809": // "is already a partition", which has no code of its own
		return pe.Routine == "ATExecAttachPartition"
	}
	return false
}

// SetsSession is part of dumper.Resumer. CREATE DATABASE also makes the
// database the one that later statements go to, and Exec takes it for
// success if the database is there.
func (d *Dumper) SetsSession(statement string) bool {
	if _, ok := parseCreateDatabase(statement); ok {
		return true
	}
	return strings.HasPrefix(statement, "SET ") || strings.HasPrefix(statement, "SELECT pg_catalog.set_config(")
}

// ServerID identifies the server's data, however it is reached.
func (d *Dumper) ServerID(ctx context.Context) (string, error) {
	for _, conn := range d.conns {
		if conn.IsClosed() {
			continue
		}
		var id string
		err := conn.QueryRow(ctx, "SELECT system_identifier::text FROM pg_control_system()").Scan(&id)
		return id, err
	}
	return "", errors.New("postgres: not connected")
}
