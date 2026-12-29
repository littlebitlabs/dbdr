package clickhouse

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// This file is the ClickHouse side of `dbdr restore` for a native
// archive. Everything here talks to the server over its HTTP interface,
// the same one the data itself is sent over.

// nativeLoader loads native data into one server.
type nativeLoader struct {
	client *http.Client
	cfg    *config.Config
	hidden hiddenTables

	// sleep waits between attempts; nil means time.Sleep. Tests replace it.
	sleep func(time.Duration)
}

func newNativeLoader(cfg *config.Config) (*nativeLoader, error) {
	client, err := newHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	return &nativeLoader{client: client, cfg: cfg}, nil
}

// loader is a nativeLoader for a server this Dumper may have detached
// views on.
func (d *Dumper) loader(cfg *config.Config) (*nativeLoader, error) {
	l, err := newNativeLoader(cfg)
	if err == nil {
		l.hidden = d.hidden
	}
	return l, err
}

func (l *nativeLoader) wait(d time.Duration) {
	if l.sleep != nil {
		l.sleep(d)
		return
	}
	time.Sleep(d)
}

// query runs a statement that returns little or nothing and returns the
// response body. wait_end_of_query makes the server finish the statement
// before it answers, so a failure is always an error status.
func (l *nativeLoader) query(ctx context.Context, statement string) (string, error) {
	u := queryURL(l.cfg, url.Values{"wait_end_of_query": {"1"}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(statement))
	if err != nil {
		return "", err
	}
	if l.cfg.Username != "" {
		req.SetBasicAuth(l.cfg.Username, l.cfg.Password)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, exceptionTailSize))
		return "", newServerError(resp.StatusCode, resp.Header.Get("X-ClickHouse-Exception-Code"), string(body))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(body), "\n"), nil
}

func tableName(database, table string) string {
	return quoteIdent(database) + "." + quoteIdent(table)
}

// hiddenTables is where the rows of the detached views without a TO table
// are: a view that is off has no name on the server, and its own table
// stays there under one the server made up (bug 0022).
type hiddenTables map[dumper.TableRef]string

// of returns the name table has on the server now.
func (h hiddenTables) of(database, table string) string {
	if own, ok := h[dumper.TableRef{Database: database, Table: table}]; ok {
		return own
	}
	return table
}

func (l *nativeLoader) tableName(database, table string) string {
	return tableName(database, l.hidden.of(database, table))
}

// HasRows reports whether database.table holds at least one row.
func (d *Dumper) HasRows(ctx context.Context, cfg *config.Config, database, table string) (bool, error) {
	l, err := d.loader(cfg)
	if err != nil {
		return false, err
	}
	return l.hasRows(ctx, database, table)
}

func (l *nativeLoader) hasRows(ctx context.Context, database, table string) (bool, error) {
	out, err := l.query(ctx, fmt.Sprintf("SELECT count() FROM %s FORMAT TabSeparated", l.tableName(database, table)))
	if err != nil {
		return false, err
	}
	return out != "0", nil
}

// dependentViews returns the materialized views that read from
// database.table, as "db.view" names.
func (l *nativeLoader) dependentViews(ctx context.Context, database, table string) ([]string, error) {
	out, err := l.query(ctx, fmt.Sprintf(
		"SELECT arrayJoin(arrayMap((d, t) -> concat(d, '.', t), dependencies_database, dependencies_table)) "+
			"FROM system.tables WHERE database = %s AND name = %s FORMAT TabSeparated",
		quoteString(database), quoteString(l.hidden.of(database, table))))
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// queryRunning reports whether the server is still running queryID.
func (l *nativeLoader) queryRunning(ctx context.Context, queryID string) (bool, error) {
	out, err := l.query(ctx, fmt.Sprintf("SELECT count() FROM system.processes WHERE query_id = %s FORMAT TabSeparated", quoteString(queryID)))
	if err != nil {
		return false, err
	}
	return out != "0", nil
}

// insertSettleTimeout is how long a retry waits for the server to stop
// working on the attempt that failed.
const insertSettleTimeout = 30 * time.Second

// RestoreNative loads a Native-format data stream into database.table via
// an HTTP INSERT, for `dbdr restore`. open is called fresh for each
// attempt (e.g. re-opening a zip archive entry), so no seekable stream is
// required.
//
// An INSERT that ends in a network error may have stored none of its
// rows, some of them, or all of them: the server commits block by block,
// and the reply can be lost after the last one. Sending it again without
// more ado stored every row twice and still reported success (bug 0010).
// So an attempt is repeated only when the table can first be put back as
// it was before the load: it was empty then, nothing reads from it that
// could already have copied rows elsewhere, and the failed attempt has
// stopped on the server. The table is then emptied and loaded again.
// Otherwise the load fails, and says what state the table may be in.
func (d *Dumper) RestoreNative(ctx context.Context, cfg *config.Config, database, table string, open func() (io.ReadCloser, error)) error {
	l, err := d.loader(cfg)
	if err != nil {
		return err
	}
	return l.load(ctx, database, table, open)
}

func (l *nativeLoader) load(ctx context.Context, database, table string, open func() (io.ReadCloser, error)) error {
	name := database + "." + table

	hadRows, err := l.hasRows(ctx, database, table)
	if err != nil {
		return fmt.Errorf("load %s: check for existing rows: %w", name, err)
	}
	views, err := l.dependentViews(ctx, database, table)
	if err != nil {
		return fmt.Errorf("load %s: look up dependent views: %w", name, err)
	}

	insert := fmt.Sprintf("INSERT INTO %s FORMAT Native", l.tableName(database, table))
	maxAttempts := l.cfg.FetchRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	for attempt := 1; ; attempt++ {
		queryID := newQueryID()
		err := httpInsertNative(ctx, l.client, l.cfg, database, insert, queryID, open)
		if err == nil {
			return nil
		}
		fail := func(why string) error {
			return fmt.Errorf("load %s (attempt %d/%d): %w; %s", name, attempt, maxAttempts, err, why)
		}
		if !isRetryableErr(err) {
			return fmt.Errorf("load %s (attempt %d/%d): %w", name, attempt, maxAttempts, err)
		}

		// A network failure: the table may now hold part of this load.
		const partial = "the table may now hold part of this load"
		switch {
		case attempt == maxAttempts:
			return fail(partial)
		case hadRows:
			return fail("not retried, because the table held rows before the load and the failed attempt cannot be undone; " + partial)
		case len(views) > 0:
			return fail(fmt.Sprintf("not retried, because materialized view(s) %s read from this table and may already have written rows elsewhere; %s",
				strings.Join(views, ", "), partial))
		}

		backoff := time.Duration(1<<uint(attempt-1)) * time.Second
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
		l.wait(backoff)

		if err := l.waitForInsertToStop(ctx, queryID); err != nil {
			return fail("not retried: " + err.Error() + "; " + partial)
		}
		if _, terr := l.query(ctx, "TRUNCATE TABLE "+l.tableName(database, table)); terr != nil {
			return fail(fmt.Sprintf("not retried, because the table could not be emptied first (%v); %s", terr, partial))
		}
		fmt.Fprintf(os.Stderr, "\n  retrying %s (attempt %d/%d) after: %v; table emptied...", name, attempt+1, maxAttempts, err)
	}
}

// waitForInsertToStop returns once the server is no longer running
// queryID. Emptying the table while the failed attempt is still writing
// to it would leave rows behind for the next attempt to add to.
func (l *nativeLoader) waitForInsertToStop(ctx context.Context, queryID string) error {
	deadline := time.Now().Add(insertSettleTimeout)
	for {
		running, err := l.queryRunning(ctx, queryID)
		if err != nil {
			return fmt.Errorf("could not confirm that the failed attempt has stopped on the server (%v)", err)
		}
		if !running {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the failed attempt is still running on the server after %s", insertSettleTimeout)
		}
		l.wait(500 * time.Millisecond)
	}
}

func newQueryID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Not a secret: a time-based id is good enough to tell attempts apart.
		return fmt.Sprintf("dbdr-%d", time.Now().UnixNano())
	}
	return "dbdr-" + hex.EncodeToString(b[:])
}

func httpInsertNative(ctx context.Context, client *http.Client, cfg *config.Config, database, query, queryID string, open func() (io.ReadCloser, error)) error {
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	params := url.Values{"database": {database}, "query": {query}}
	if queryID != "" {
		params.Set("query_id", queryID)
	}
	u := queryURL(cfg, params)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, r)
	if err != nil {
		return err
	}
	if cfg.Username != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, exceptionTailSize))
		return newServerError(resp.StatusCode, resp.Header.Get("X-ClickHouse-Exception-Code"), string(body))
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

// viewInfo is one materialized view on the destination server and the
// table it writes to. A view created without a TO table stores its rows
// itself, and is then its own target.
type viewInfo struct {
	Database, Name             string
	TargetDatabase, TargetName string
}

// newViewInfo works out a view's target from its CREATE statement.
func newViewInfo(database, name, createQuery string) viewInfo {
	v := viewInfo{Database: database, Name: name, TargetDatabase: database, TargetName: name}
	if m := mvToClauseRe.FindStringSubmatch(mvHeader(createQuery)); m != nil {
		if m[2] != "" {
			v.TargetDatabase, v.TargetName = unquoteIdent(m[1]), unquoteIdent(m[2])
		} else {
			v.TargetName = unquoteIdent(m[1])
		}
	}
	return v
}

// viewsToDetach applies the rule that keeps a load exact: a materialized
// view is detached for the duration of the load if the archive holds data
// for the table it writes to.
//
// A view left attached fires on every row loaded into its source and
// writes the result to its target. If the archive also holds the target's
// own rows, the target ends up with both (bug 0013). If the archive does
// not hold them -- a dump taken with --rebuild-mv-data -- the view is
// meant to fire, and stays attached. The rule needs nothing from the
// archive but its list of tables, and it holds for a chain of views and
// for a view in a database other than its target's.
func viewsToDetach(views []viewInfo, tables []dumper.TableRef) []viewInfo {
	inArchive := make(map[dumper.TableRef]bool, len(tables))
	for _, t := range tables {
		inArchive[t] = true
	}
	var out []viewInfo
	for _, v := range views {
		if inArchive[dumper.TableRef{Database: v.TargetDatabase, Table: v.TargetName}] {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Database != out[j].Database {
			return out[i].Database < out[j].Database
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (l *nativeLoader) materializedViews(ctx context.Context) ([]viewInfo, error) {
	out, err := l.query(ctx, "SELECT database, name, create_table_query FROM system.tables WHERE engine = 'MaterializedView' FORMAT JSONEachRow")
	if err != nil {
		return nil, err
	}
	var views []viewInfo
	dec := json.NewDecoder(strings.NewReader(out))
	for dec.More() {
		var row struct {
			Database string `json:"database"`
			Name     string `json:"name"`
			Create   string `json:"create_table_query"`
		}
		if err := dec.Decode(&row); err != nil {
			return nil, fmt.Errorf("read the server's list of materialized views: %w", err)
		}
		views = append(views, newViewInfo(row.Database, row.Name, row.Create))
	}
	return views, nil
}

// ownTable returns the hidden table of a view without a TO table, and
// what a refresh does to its rows.
func (l *nativeLoader) ownTable(ctx context.Context, v viewInfo) (string, refreshKind, error) {
	where := fmt.Sprintf("FROM system.tables WHERE database = %s AND name = ", quoteString(v.Database))
	out, err := l.query(ctx, "SELECT toString(uuid) AS uuid, create_table_query "+where+quoteString(v.Name)+" FORMAT JSONEachRow")
	if err != nil {
		return "", refreshNone, err
	}
	var view struct {
		UUID   string `json:"uuid"`
		Create string `json:"create_table_query"`
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		return "", refreshNone, fmt.Errorf("read the server's description of the view: %w", err)
	}
	table := ".inner_id." + view.UUID
	if view.UUID == nilUUID { // a database of the old kind
		table = ".inner." + v.Name
	}
	n, err := l.query(ctx, "SELECT count() "+where+quoteString(table)+" FORMAT TabSeparated")
	if err == nil && n == "0" {
		err = exitcode.Wrap(exitcode.Refused, fmt.Errorf("the server shows no table %s, where the view's rows belong. It is not there, or this login has no grant on it; one on the whole database covers it. Nothing was loaded", tableName(v.Database, table)))
	}
	return table, refreshOf(view.Create), err
}

// refreshKind is what a view with a schedule of its own (REFRESH EVERY)
// does to the rows it has.
type refreshKind int

const (
	refreshNone refreshKind = iota
	refreshReplaces
	refreshAppends
)

// refreshRe finds the schedule, which is between the view's name and its
// TO table or list of columns. Either may hold names in backticks.
var (
	refreshRe = regexp.MustCompile("(?is)^CREATE MATERIALIZED VIEW (?:`(?:[^`\\\\]|\\\\.)*`|[^` ])+ REFRESH ((?:`(?:[^`\\\\]|\\\\.)*`|[^`(])*)")
	appendRe  = regexp.MustCompile(`(?i)\sAPPEND\b`)
)

func refreshOf(createQuery string) refreshKind {
	m := refreshRe.FindStringSubmatch(createQuery)
	switch {
	case m == nil:
		return refreshNone
	case appendRe.MatchString(m[1]):
		return refreshAppends
	}
	return refreshReplaces
}

// findHidden looks up the hidden tables of the views about to be detached
// whose rows this run loads. It refuses a view that would add rows to the
// restored ones as soon as it is attached again.
func (l *nativeLoader) findHidden(ctx context.Context, views []viewInfo) (hiddenTables, error) {
	hidden := hiddenTables{}
	for _, v := range views {
		if v.TargetDatabase != v.Database || v.TargetName != v.Name || !l.cfg.Tables.Keep(v.Name) {
			continue
		}
		table, refresh, err := l.ownTable(ctx, v)
		if err != nil {
			return nil, fmt.Errorf("materialized view %s.%s has a table of its own: %w", v.Database, v.Name, err)
		}
		switch name := tableName(v.Database, v.Name); refresh {
		case refreshAppends:
			return nil, exitcode.Wrap(exitcode.Refused, fmt.Errorf("materialized view %s.%s refreshes itself and appends (REFRESH ... APPEND): attached again after the load, it would add rows to the restored ones. Nothing was loaded. Restore with --exclude-table=%s, and then load its rows by hand: SYSTEM STOP VIEW %s; TRUNCATE TABLE %s; insert %s.native from the archive (INSERT INTO %s FORMAT Native); SYSTEM START VIEW %s",
				v.Database, v.Name, v.Name, name, name, v.Name, name, name))
		case refreshReplaces:
			fmt.Fprintf(os.Stderr, "%s.%s refreshes itself: its rows are replaced at its next refresh\n", v.Database, v.Name)
		}
		hidden[dumper.TableRef{Database: v.Database, Table: v.Name}] = table
	}
	return hidden, nil
}

// PutBack attaches the views a killed run took off and could not attach.
func (d *Dumper) PutBack(ctx context.Context, cfg *config.Config) error {
	l, err := newNativeLoader(cfg)
	if err != nil {
		return err
	}
	for _, name := range cfg.Loaded.Detached() {
		if _, err := l.query(ctx, "ATTACH TABLE "+name); err != nil && !d.AlreadyExists(err) {
			return fmt.Errorf("attach the materialized view %s again, which the interrupted restore had detached: %w", name, err)
		}
	}
	return nil
}

// BeforeLoad detaches the materialized views that would write to a table
// the archive is about to load (see viewsToDetach) and returns the
// function that attaches them again.
//
// The detach is not PERMANENTLY, so a server restart also brings the
// views back if dbdr is killed before it can.
func (d *Dumper) BeforeLoad(ctx context.Context, cfg *config.Config, tables []dumper.TableRef) (func(context.Context) error, error) {
	l, err := newNativeLoader(cfg)
	if err != nil {
		return nil, err
	}
	attach, err := l.detachViews(ctx, tables)
	if err != nil || attach == nil {
		return nil, err
	}
	d.hidden = l.hidden
	return func(ctx context.Context) error {
		d.hidden = nil
		return attach(ctx)
	}, nil
}

// EmptyTable removes what an interrupted load left in a table, for the
// load to be repeated. The server may still be working on that load, and
// a view that reads from the table may have written rows elsewhere.
func (d *Dumper) EmptyTable(ctx context.Context, cfg *config.Config, database, table string) error {
	l, err := d.loader(cfg)
	if err != nil {
		return err
	}
	return l.emptyTable(ctx, database, table)
}

func (l *nativeLoader) emptyTable(ctx context.Context, database, table string) error {
	name := database + "." + table
	insert := quoteString("INSERT INTO " + l.tableName(database, table))
	deadline := time.Now().Add(insertSettleTimeout)
	for {
		out, err := l.query(ctx, "SELECT count() FROM system.processes WHERE startsWith(query, "+insert+") FORMAT TabSeparated")
		if err != nil {
			return fmt.Errorf("could not confirm that no insert into %s is running: %w", name, err)
		}
		if out == "0" {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("an insert into %s is still running on the server after %s", name, insertSettleTimeout)
		}
		l.wait(500 * time.Millisecond)
	}
	has, err := l.hasRows(ctx, database, table)
	if err != nil || !has {
		return err
	}
	views, err := l.dependentViews(ctx, database, table)
	if err != nil {
		return err
	}
	if len(views) > 0 {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s holds part of the interrupted load, and materialized view(s) %s read from it and may already have written rows elsewhere, so it cannot be loaded again safely; empty the database and restore from the beginning", name, strings.Join(views, ", ")))
	}
	_, err = l.query(ctx, "TRUNCATE TABLE "+l.tableName(database, table))
	return err
}

// AlreadyExists reports whether err is the server's refusal to create a
// table or database that is there.
func (d *Dumper) AlreadyExists(err error) bool {
	const table, database = 57, 82
	var se *serverError
	if errors.As(err, &se) {
		return se.Code == table || se.Code == database
	}
	var ex *clickhouse.Exception
	return errors.As(err, &ex) && (ex.Code == table || ex.Code == database)
}

// SetsSession is part of dumper.Resumer.
func (d *Dumper) SetsSession(statement string) bool {
	return strings.HasPrefix(statement, "SET ") || strings.HasPrefix(statement, "USE ")
}

// ServerID identifies the server, however it is reached.
func (d *Dumper) ServerID(ctx context.Context) (string, error) {
	var id string
	err := d.conn.QueryRow(ctx, "SELECT toString(serverUUID())").Scan(&id)
	return id, err
}

func (l *nativeLoader) detachViews(ctx context.Context, tables []dumper.TableRef) (func(context.Context) error, error) {
	views, err := l.materializedViews(ctx)
	if err != nil {
		return nil, fmt.Errorf("list materialized views: %w", err)
	}
	detach := viewsToDetach(views, tables)
	if len(detach) == 0 {
		return nil, nil
	}
	if l.hidden, err = l.findHidden(ctx, detach); err != nil {
		return nil, err
	}

	var detached []viewInfo
	attach := func(ctx context.Context) error {
		var failed []string
		for _, v := range detached {
			name := tableName(v.Database, v.Name)
			if _, err := l.query(ctx, "ATTACH TABLE "+name); err != nil {
				failed = append(failed, fmt.Sprintf("  ATTACH TABLE %s;   -- %v", name, err))
				continue
			}
			fmt.Fprintf(os.Stderr, "attached materialized view %s.%s again\n", v.Database, v.Name)
		}
		if len(failed) == 0 {
			if err := l.cfg.Loaded.SetDetached(nil); err != nil {
				return err
			}
		}
		if len(failed) > 0 {
			return fmt.Errorf("%d materialized view(s) are still detached and will not see new rows until attached. Run:\n%s",
				len(failed), strings.Join(failed, "\n"))
		}
		return nil
	}

	names := make([]string, len(detach))
	for i, v := range detach {
		names[i] = tableName(v.Database, v.Name)
	}
	if err := l.cfg.Loaded.SetDetached(names); err != nil {
		return nil, err
	}
	for _, v := range detach {
		if _, err := l.query(ctx, "DETACH TABLE "+tableName(v.Database, v.Name)); err != nil {
			// Put back the ones already detached before giving up.
			if aerr := attach(context.WithoutCancel(ctx)); aerr != nil {
				return nil, fmt.Errorf("detach materialized view %s.%s: %w; and %v", v.Database, v.Name, err, aerr)
			}
			return nil, fmt.Errorf("detach materialized view %s.%s: %w", v.Database, v.Name, err)
		}
		detached = append(detached, v)
		fmt.Fprintf(os.Stderr, "detached materialized view %s.%s while %s.%s is loaded from the archive\n",
			v.Database, v.Name, v.TargetDatabase, v.TargetName)
	}
	return attach, nil
}
