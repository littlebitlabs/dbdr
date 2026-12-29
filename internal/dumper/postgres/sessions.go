package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
)

// When the line to a server is cut, the server does not notice. It goes on
// waiting for the rest of the rows, for hours, with the locks of the load. What
// comes after it then waits as long, or does not see that the rows of a COPY
// are being committed, and adds them again (bug 0034). So the session of a load
// that failed is ended before anything else is done about its table.
//
// It is found by its name: a client does not always know its process ID, which
// a connection pooler invents.

// lockWait is how long an emptying waits for whoever uses the table. A session
// that was not found, because a pooler has changed its name or because it is
// another login's, does not hold up a restore for longer.
const lockWait = time.Minute

// sessionName is the name of a run's nth connection. The point ends the number,
// so that no name is the beginning of another; a pooler may add to it.
func sessionName(run string, n int) string { return fmt.Sprintf("%s-%d.", run, n) }

func nameOf(conn *pgx.Conn) string { return conn.Config().RuntimeParams["application_name"] }

// EndSessions is part of dumper.SessionEnder.
func (d *Dumper) EndSessions(ctx context.Context, run string) error {
	if run == "" {
		return nil
	}
	conn, err := d.ensureDB(ctx, maintenanceDatabase)
	if err != nil {
		return err
	}
	return endSessions(ctx, conn, run+"-")
}

// endSessions ends the sessions whose name begins with prefix, and waits until
// they are gone. Then what they did is committed or is not. A login may end its
// own sessions; others it does not find, or may not end, and those are left.
func endSessions(ctx context.Context, conn *pgx.Conn, prefix string) error {
	if prefix == "" {
		return nil
	}
	for end := time.Now().Add(lockWait); ; {
		var left int
		var pids string
		err := conn.QueryRow(ctx, `SELECT count(pg_catalog.pg_terminate_backend(pid)), coalesce(string_agg(pid::text, ', '), '') FROM pg_catalog.pg_stat_activity
			WHERE left(application_name, length($1)) = $1 AND pid <> pg_catalog.pg_backend_pid()`, prefix).Scan(&left, &pids)
		if isInsufficientPrivilege(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("end the session of an earlier attempt: %w", err)
		}
		if left == 0 {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("the server was told to end the session of an earlier attempt (process %s), and it is still there after %s", pids, lockWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// limitLockWait makes the statements of the open transaction give up a lock
// after lockWait.
func limitLockWait(ctx context.Context, conn *pgx.Conn) error {
	_, err := conn.Exec(ctx, limitLockWaitSQL)
	return err
}

var limitLockWaitSQL = fmt.Sprintf("SET LOCAL lock_timeout = '%ds'", int(lockWait.Seconds()))

// explainLockWait adds to the error of a statement that gave up waiting who it
// was waiting for. The transaction has to be over.
func explainLockWait(ctx context.Context, conn *pgx.Conn, err error, targets ...string) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "55P03" {
		return err
	}
	who, werr := lockers(ctx, conn, targets, anyLock)
	if werr != nil || len(who) == 0 {
		return fmt.Errorf("%w: something else has held a lock on it for %s; pg_locks on the server says what", err, lockWait)
	}
	return fmt.Errorf("%w: something else has used it for %s. %s", err, lockWait, strings.Join(who, ". "))
}

// Which locks lockers looks for.
const (
	anyLock = `true`
	// writing is a lock that a session has to write to a table or to change
	// it, and one that waits to empty it: a TRUNCATE whose dbdr was killed.
	// ShareUpdateExclusive is not among them, which autovacuum has.
	writing = `(l.granted AND l.mode IN ('RowExclusiveLock', 'ShareRowExclusiveLock', 'ExclusiveLock', 'AccessExclusiveLock')
		OR NOT l.granted AND l.mode = 'AccessExclusiveLock')`
)

// lockers says who has a lock on one of the tables of the current database, given
// as quoteIdent writes them: a sentence for each, with what ends it. Of the
// server's own processes, such as autovacuum, it says nothing. A table that does
// not exist, or whose schema the login may not use, is no error.
func lockers(ctx context.Context, conn *pgx.Conn, tables []string, which string) ([]string, error) {
	rows, err := conn.Query(ctx, `
		SELECT DISTINCT l.pid, n.nspname || '.' || c.relname, coalesce(a.usename::text, ''), coalesce(p.gid, ''), coalesce(quote_literal(p.gid), '')
		FROM pg_catalog.pg_locks l
		JOIN pg_catalog.pg_class c ON c.oid = l.relation
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_catalog.pg_stat_activity a ON a.pid = l.pid
		LEFT JOIN pg_catalog.pg_locks x ON l.pid IS NULL AND x.pid IS NULL AND x.locktype = 'transactionid' AND x.virtualtransaction = l.virtualtransaction
		LEFT JOIN pg_catalog.pg_prepared_xacts p ON p.transaction = x.transactionid
		WHERE l.locktype = 'relation'
		  AND l.database IN (0, (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database()))
		  AND '"' || replace(n.nspname, '"', '""') || '"."' || replace(c.relname, '"', '""') || '"' = ANY($1::text[])
		  AND l.pid IS DISTINCT FROM pg_catalog.pg_backend_pid()
		  AND (l.pid IS NULL OR a.usename IS NOT NULL)
		  AND `+which+`
		ORDER BY 2, 1`, tables)
	if err != nil {
		return nil, fmt.Errorf("look up the locks on the tables: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var pid *int32
		var table, login, gid, literal string
		if err := rows.Scan(&pid, &table, &login, &gid, &literal); err != nil {
			return nil, err
		}
		if pid == nil {
			out = append(out, fmt.Sprintf("%s is locked by the prepared transaction %q; if nobody will commit it, end it with: ROLLBACK PREPARED %s", table, gid, literal))
			continue
		}
		out = append(out, fmt.Sprintf("%s is in use by process %d of login %q; if that is what is left of a restore, end it with: SELECT pg_terminate_backend(%d)", table, *pid, login, *pid))
	}
	return out, rows.Err()
}

// Writing is part of dumper.RowChecker.
func (d *Dumper) Writing(ctx context.Context, cfg *config.Config, tables []dumper.TableRef) ([]string, error) {
	byDB := map[string][]string{}
	for _, t := range tables {
		conn, err := d.ensureDB(ctx, t.Database)
		if err != nil {
			return nil, err
		}
		schema, name, err := tableOf(ctx, conn, cfg, t.Table)
		if err != nil {
			return nil, err
		}
		byDB[t.Database] = append(byDB[t.Database], quoteIdent(schema)+"."+quoteIdent(name))
	}
	var out []string
	for _, t := range tables {
		names := byDB[t.Database]
		if len(names) == 0 {
			continue
		}
		delete(byDB, t.Database)
		conn, err := d.ensureDB(ctx, t.Database)
		if err != nil {
			return nil, err
		}
		who, err := lockers(ctx, conn, slices.Compact(names), writing)
		if err != nil {
			return nil, err
		}
		out = append(out, who...)
	}
	return out, nil
}

// notReadable makes a *dumper.NotReadable of the server's answer that the login
// may not read a table.
func (d *Dumper) notReadable(target string, err error) error {
	if !isInsufficientPrivilege(err) {
		return err
	}
	return &dumper.NotReadable{Grant: fmt.Sprintf("GRANT SELECT ON %s TO %s", target, quoteIdent(d.username)), Err: err}
}
