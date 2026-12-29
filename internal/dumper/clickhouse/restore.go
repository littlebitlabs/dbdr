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
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// This file is the ClickHouse side of `dbdr restore` for a native
// archive. Everything here talks to the server over its HTTP interface,
// the same one the data itself is sent over.

// nativeLoader loads native data into one server.
type nativeLoader struct {
	client *http.Client
	cfg    *config.Config
	hidden hiddenTables
	said   map[string]bool // what say has printed

	// sleep waits between attempts; nil means time.Sleep. Tests replace it.
	sleep func(time.Duration)
	// ask, if set, is what query uses instead of HTTP.
	ask func(ctx context.Context, statement string) (string, error)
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
		if d.said == nil {
			d.said = map[string]bool{}
		}
		l.hidden, l.said = d.hidden, d.said
		if cfg.PortableData {
			l.ask = d.askNative
		}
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
	if l.ask != nil {
		return l.ask(ctx, statement)
	}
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
	if keepsNoRows(err) {
		return false, nil
	}
	if denied(err) {
		return false, &dumper.NotReadable{Grant: fmt.Sprintf("GRANT SELECT ON %s TO %s", l.tableName(database, table), quoteIdent(l.cfg.Username)), Err: err}
	}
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

// settleTimeout is how long dbdr waits for the server to finish what an
// earlier attempt left it with.
const settleTimeout = 30 * time.Second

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
	if nr := (*dumper.NotReadable)(nil); errors.As(err, &nr) {
		hadRows, err = true, nil // --append: it may, so the load is not repeated
	}
	if err != nil {
		return fmt.Errorf("load %s: check for existing rows: %w", name, err)
	}
	views, err := l.dependentViews(ctx, database, table)
	if err != nil {
		return fmt.Errorf("load %s: look up dependent views: %w", name, err)
	}

	dest, err := l.destKinds(ctx, database, table)
	if err != nil {
		return fmt.Errorf("load %s: look up its columns: %w", name, err)
	}
	insert, notes := insertStatement(l.tableName(database, table), l.cfg.DumpColumns[tablekey.In(database, table)], dest)
	l.say(name, notes)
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
		fmt.Fprintf(safe.Stderr, "\n  retrying %s (attempt %d/%d) after: %v; table emptied...", name, attempt+1, maxAttempts, err)
	}
}

// waitForInsertToStop returns once the server is no longer running
// queryID. Emptying the table while the failed attempt is still writing
// to it would leave rows behind for the next attempt to add to.
func (l *nativeLoader) waitForInsertToStop(ctx context.Context, queryID string) error {
	deadline := time.Now().Add(settleTimeout)
	for {
		running, err := l.queryRunning(ctx, queryID)
		if err != nil {
			return fmt.Errorf("could not confirm that the failed attempt has stopped on the server (%v)", err)
		}
		if !running {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the failed attempt is still running on the server after %s", settleTimeout)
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
// itself, and is then its own target. One whose statement cannot be read
// has no target here.
type viewInfo struct {
	Database, Name             string
	TargetDatabase, TargetName string
	// Stopped is the statement as far as it could be read; "" if it
	// could be, or if the server does not show it.
	Stopped string
	// refresh is set for a view with a schedule of its own. Such a view
	// does not run when rows are inserted, and is stopped, not detached.
	refresh refreshKind
}

func (v viewInfo) ref() dumper.TableRef {
	return dumper.TableRef{Database: v.Database, Table: v.Name}
}

func (v viewInfo) target() dumper.TableRef {
	return dumper.TableRef{Database: v.TargetDatabase, Table: v.TargetName}
}

func (v viewInfo) unread() bool { return v.TargetName == "" }

// ownsRows reports whether the view has a table of its own.
func (v viewInfo) ownsRows() bool { return v.target() == v.ref() }

// newViewInfo works out a view's target from its CREATE statement.
func newViewInfo(database, name, createQuery string) viewInfo {
	v := viewInfo{Database: database, Name: name}
	st, ok := readView(createQuery)
	v.refresh = st.refresh
	switch {
	case !ok:
		v.Stopped = st.stopped
	case st.target.Table == "":
		v.TargetDatabase, v.TargetName = database, name
	default:
		v.TargetDatabase, v.TargetName = st.target.Database, st.target.Table
	}
	return v
}

// serverViews is the materialized views of a server, and what rows pass
// through on their way.
type serverViews struct {
	views []viewInfo
	// readers are the views that get the rows inserted into a table, for
	// a view with a table of its own those that read that one. They may
	// be views that the server does not show to this login. Views with a
	// schedule are not among them.
	readers map[dumper.TableRef][]dumper.TableRef
	tables  map[dumper.TableRef]tableEngine
	// replicated are the databases with the engine Replicated.
	replicated map[string]bool
}

// resolve finds out where the rows that a view writes end up.
func (on serverViews) resolve(v viewInfo) destination {
	switch {
	case v.unread():
		return destination{passes: []dumper.TableRef{v.ref()}, kind: outside}
	case v.ownsRows():
		return destination{passes: []dumper.TableRef{v.ref()}, engine: "MaterializedView"}
	}
	return on.follow(v.target())
}

// nativeLoad is what is about to be loaded.
type nativeLoad struct {
	tables    []dumper.TableRef // every table that the archive has rows of
	keep      func(table string) bool
	viewsFire bool // the archive was made with --rebuild-mv-data
	// renamedFrom is the archive's database, if its tables go to another.
	renamedFrom string
	portable    bool
}

func newNativeLoad(cfg *config.Config, tables []dumper.TableRef) nativeLoad {
	return nativeLoad{tables: tables, viewsFire: cfg.ViewsFire, renamedFrom: cfg.RenamedFrom, portable: cfg.PortableData,
		keep: func(table string) bool { return cfg.Tables.Keep(table) }}
}

func (n nativeLoad) holds(t dumper.TableRef) bool { return slices.Contains(n.tables, t) }

func (n nativeLoad) holdsDatabase(name string) bool {
	return slices.ContainsFunc(n.tables, func(t dumper.TableRef) bool { return t.Database == name })
}

// takes reports whether rows that end up there stay in the databases that
// the load fills, or are thrown away.
func (n nativeLoad) takes(d destination) bool {
	return d.kind == nowhere || d.kind == kept && n.holdsDatabase(d.last().Database)
}

// writesToOldName reports whether the load gives the archive's database
// another name, and v is a view there that still writes to the old one.
func (n nativeLoad) writesToOldName(v viewInfo) bool {
	return n.renamedFrom != "" && v.TargetDatabase == n.renamedFrom && v.Database != n.renamedFrom && n.holdsDatabase(v.Database)
}

// viewsToDetach applies the rule that keeps a load exact: while it runs,
// no materialized view writes to a table that the archive fills, or to
// anything outside the databases that it fills.
//
// A view left on fires on every row loaded into its source and writes the
// result to its target. If the archive also holds the target's own rows,
// the target ends up with both (bug 0013). If the archive does not hold
// them -- a dump taken with --rebuild-mv-data -- the view is meant to
// fire, and stays on. The rule needs nothing from the archive but its list
// of tables, and it holds for a chain of views and for a view in a
// database other than its target's.
//
// A target can be a table that passes its rows on; what counts is where
// they end up (bug 0025). What a view would write outside the archive's
// databases was written when the rows were new: it is in the dump of that
// database (bug 0023), or has left the server and cannot be taken back.
//
// It refuses rows that the archive has under the name of a view that
// writes to another table, and a view that matters here and whose target
// cannot be read. The second is off during the load, and not refused, if
// --exclude-table names it.
func viewsToDetach(on serverViews, load nativeLoad) ([]viewInfo, error) {
	known := map[dumper.TableRef]viewInfo{}
	off := map[dumper.TableRef]viewInfo{}
	var unread []unreadView
	takeOff := func(v viewInfo) {
		if u := (unreadView{v.Database + "." + v.Name, v.Stopped}); v.unread() && load.keep(v.Name) && !slices.Contains(unread, u) {
			unread = append(unread, u)
		}
		off[v.ref()] = v
	}
	for _, v := range on.views {
		known[v.ref()] = v
		if v.unread() {
			if v.Name == "" || load.holdsDatabase(v.Database) {
				takeOff(v)
			}
			continue
		}
		if !v.ownsRows() && load.holds(v.ref()) && load.keep(v.Name) {
			return nil, misplacedRowsError(v)
		}
		d := on.resolve(v)
		// A view with a schedule reads its source when it wants to, so it
		// is not found by following the rows.
		if slices.ContainsFunc(d.passes, load.holds) ||
			v.refresh != refreshNone && load.holdsDatabase(v.Database) && !load.takes(d) {
			takeOff(v)
		}
	}

	// Follow the rows: into the tables that are loaded, and on through
	// the views that stay on.
	var filled []dumper.TableRef
	fill := func(tables []dumper.TableRef) {
		for _, t := range tables {
			if !slices.Contains(filled, t) {
				filled = append(filled, t)
			}
		}
	}
	for _, t := range load.tables {
		if load.keep(t.Table) {
			fill(on.follow(t).passes)
		}
	}
	for i := 0; i < len(filled); i++ {
		for _, ref := range on.readers[filled[i]] {
			v, ok := known[ref]
			if !ok {
				v = viewInfo{Database: ref.Database, Name: ref.Table}
			}
			if _, is := off[ref]; is {
				continue
			}
			d := on.resolve(v)
			switch {
			case v.unread():
				takeOff(v)
			case load.takes(d):
				fill(d.passes)
			case load.viewsFire && load.writesToOldName(v):
				return nil, renamedError(v)
			default:
				takeOff(v)
			}
		}
	}
	if len(unread) > 0 {
		sort.Slice(unread, func(i, j int) bool { return unread[i].name < unread[j].name })
		return nil, unreadError(unread, "use one that can see and detach the view ("+viewGrants+" on it)",
			"No row was loaded. To load the rest with the view off, use --exclude-table=<view>, with --data alone and a login that may detach the view")
	}

	var out []viewInfo
	for _, v := range off {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Database != out[j].Database {
			return out[i].Database < out[j].Database
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// renamedError refuses a dump taken with --rebuild-mv-data for a database
// of another name whose views still write to the old one: nothing would
// fill their targets here.
func renamedError(v viewInfo) error {
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("the archive was made with --rebuild-mv-data, so materialized view %s.%s has to fill %s, but it writes to %s.%s. Nothing was loaded. Create it again with TO %s, or restore into database %s",
		v.Database, v.Name, tableName(v.Database, v.TargetName), v.TargetDatabase, v.TargetName, tableName(v.Database, v.TargetName), v.TargetDatabase))
}

// viewGrants is what a login needs on a view to take it off and put it
// back. An ATTACH asks for CREATE TABLE, also for a view.
const viewGrants = "SHOW, DROP VIEW and CREATE TABLE"

// misplacedRowsError refuses an archive of a dbdr before v0.23.1, which
// could dump the rows of a view's target under the name of the view.
func misplacedRowsError(v viewInfo) error {
	target := tableName(v.TargetDatabase, v.TargetName)
	where := fmt.Sprintf("a dump of database %s has them as well", v.TargetDatabase)
	if v.TargetDatabase == v.Database {
		where = "the archive does not have them under that name, or --include-table/--exclude-table leaves it out"
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("the archive holds rows of materialized view %s.%s, which writes to %s.%s: they are rows of that table, and %s. Nothing was loaded. Leave the view out with --exclude-table=%s (apply the schema first, without --data). If these rows are the only copy, then load them by hand into the empty table: insert %s.native from the archive (INSERT INTO %s FORMAT Native)",
		v.Database, v.Name, v.TargetDatabase, v.TargetName, where, v.Name, v.Name, target))
}

func (l *nativeLoader) materializedViews(ctx context.Context) (serverViews, error) {
	on := serverViews{readers: map[dumper.TableRef][]dumper.TableRef{}, tables: map[dumper.TableRef]tableEngine{}, replicated: map[string]bool{}}
	names, err := l.query(ctx, "SELECT name FROM system.databases WHERE engine = 'Replicated' FORMAT JSONEachRow")
	if err != nil {
		return on, err
	}
	for dec := json.NewDecoder(strings.NewReader(names)); dec.More(); {
		var db struct {
			Name string `json:"name"`
		}
		if err := dec.Decode(&db); err != nil {
			return on, fmt.Errorf("read the server's list of databases: %w", err)
		}
		on.replicated[db.Name] = true
	}
	out, err := l.query(ctx, "SELECT database, name, toString(uuid) AS uuid, engine, if(engine IN ('Distributed', 'Buffer', 'Alias'), engine_full, '') AS engine_full, "+
		"if(engine = 'MaterializedView', create_table_query, '') AS statement, dependencies_database, dependencies_table FROM system.tables "+
		"WHERE database NOT IN ('system', 'information_schema', 'INFORMATION_SCHEMA') OR engine LIKE '%View' OR notEmpty(dependencies_table) FORMAT JSONEachRow")
	if err != nil {
		return on, err
	}
	other := map[dumper.TableRef]bool{}                // views of other kinds
	ownTables := map[dumper.TableRef]dumper.TableRef{} // hidden tables by their view
	dec := json.NewDecoder(strings.NewReader(out))
	for dec.More() {
		var row struct {
			Database  string   `json:"database"`
			Name      string   `json:"name"`
			UUID      string   `json:"uuid"`
			Engine    string   `json:"engine"`
			Full      string   `json:"engine_full"`
			Statement string   `json:"statement"`
			Databases []string `json:"dependencies_database"`
			Tables    []string `json:"dependencies_table"`
		}
		if err := dec.Decode(&row); err != nil {
			return on, fmt.Errorf("read the server's list of materialized views: %w", err)
		}
		t := dumper.TableRef{Database: row.Database, Table: row.Name}
		switch {
		case row.Engine == "MaterializedView":
			v := newViewInfo(row.Database, row.Name, row.Statement)
			on.views = append(on.views, v)
			if v.ownsRows() {
				ownTables[t] = dumper.TableRef{Database: row.Database, Table: hiddenTable(row.Name, row.UUID)}
			}
		case strings.HasSuffix(row.Engine, "View"):
			other[t] = true
		default:
			on.tables[t] = tableEngine{row.Engine, row.Full}
		}
		for i := range min(len(row.Databases), len(row.Tables)) {
			on.readers[t] = append(on.readers[t], dumper.TableRef{Database: row.Databases[i], Table: row.Tables[i]})
		}
	}
	for view, table := range ownTables {
		on.readers[view] = append(on.readers[view], on.readers[table]...)
	}
	for t := range on.readers {
		on.readers[t] = slices.DeleteFunc(on.readers[t], func(r dumper.TableRef) bool { return other[r] })
	}
	return on, nil
}

// CheckLoad refuses a load that BeforeLoad would refuse, as far as that
// can be told before the schema file's statements are applied.
func (d *Dumper) CheckLoad(ctx context.Context, cfg *config.Config, statements []string, tables []dumper.TableRef, empty func(dumper.TableRef) bool) ([]dumper.TableRef, error) {
	l, err := d.loader(cfg)
	if err != nil {
		return nil, err
	}
	on, err := l.materializedViews(ctx)
	if err != nil {
		return nil, fmt.Errorf("list materialized views: %w", err)
	}
	created := map[dumper.TableRef]bool{} // by the schema file
	for _, s := range statements {
		if strings.HasPrefix(s, "CREATE MATERIALIZED VIEW") {
			st, _ := readView(s)
			v := newViewInfo(st.view.Database, st.view.Table, s)
			on.views = append(slices.DeleteFunc(on.views, func(o viewInfo) bool { return o.ref() == v.ref() }), v)
			created[v.ref()] = true
		} else if t, e, ok := readTable(s); ok {
			on.tables[t] = e
		}
	}
	load := newNativeLoad(cfg, tables)
	leaveOut := on.surplusEntries(load, empty)
	load.tables = slices.DeleteFunc(slices.Clone(tables), func(t dumper.TableRef) bool { return slices.Contains(leaveOut, t) })
	off, err := viewsToDetach(on, load)
	if err == nil {
		err = l.mayTakeOff(ctx, on, off)
	}
	if err == nil {
		_, err = l.findHidden(ctx, slices.DeleteFunc(off, func(v viewInfo) bool { return created[v.ref()] }), load)
	}
	return leaveOut, err
}

// surplusEntries are entries of an older archive that are not to be
// loaded: rows that it has twice, under the name of their table and under
// that of a view or an Alias of it, and entries without a row for a view
// that writes to another database.
func (on serverViews) surplusEntries(load nativeLoad, empty func(dumper.TableRef) bool) (surplus []dumper.TableRef) {
	for _, t := range load.tables {
		target := t
		if i := slices.IndexFunc(on.views, func(v viewInfo) bool { return v.ref() == t }); i >= 0 {
			if v := on.views[i]; !v.unread() {
				target = v.target()
			}
		} else if e := on.tables[t]; e.name == "Alias" {
			target, _ = on.passedTo(t, e)
		}
		switch {
		case target == t || target.Table == "":
		case load.holds(target) && load.keep(target.Table):
			if load.keep(t.Table) {
				fmt.Fprintf(safe.Stderr, "%s.%s: the archive has its rows twice, also as %s.%s; loaded once\n", t.Database, t.Table, target.Database, target.Table)
			}
			surplus = append(surplus, t)
		case empty(t):
			surplus = append(surplus, t)
		case on.tables[t].name == "Alias" && load.keep(t.Table):
			fmt.Fprintf(safe.Stderr, "%s.%s is an Alias of %s.%s: its rows are loaded into that table\n", t.Database, t.Table, target.Database, target.Table)
		}
	}
	return surplus
}

// mayTakeOff refuses a load for which a view has to be off that the server,
// or this login, cannot take off, as far as that can be told without doing
// it. It changes nothing: to start a view as a test could run it.
func (l *nativeLoader) mayTakeOff(ctx context.Context, on serverViews, off []viewInfo) error {
	for _, v := range off {
		if v.refresh == refreshNone {
			if on.replicated[v.Database] {
				return exitcode.Wrap(exitcode.Refused, fmt.Errorf("materialized view %s.%s has to be off during the load, and database %s has the engine Replicated, which does not detach a view for a time. Nothing was loaded. Drop the view, load the rows with --data alone, and create it again",
					v.Database, v.Name, v.Database))
			}
			continue
		}
		if _, err := l.statusOf(ctx, v.ref()); denied(err) {
			return mayNotStop(v.ref(), err)
		} else if err != nil {
			return err
		}
		// Older servers do not know CHECK GRANT. They say no when the view
		// is stopped, which is before the first row too.
		if held, err := l.query(ctx, "CHECK GRANT SYSTEM VIEWS ON "+tableName(v.Database, v.Name)); err == nil && held == "0" {
			return mayNotStop(v.ref(), errors.New("CHECK GRANT says no"))
		}
	}
	return nil
}

// hiddenTable is the name of the table of a view without a TO table.
func hiddenTable(view, uuid string) string {
	if uuid == nilUUID { // a database of the old kind
		return ".inner." + view
	}
	return ".inner_id." + uuid
}

// ownTable returns the hidden table of a view without a TO table.
func (l *nativeLoader) ownTable(ctx context.Context, v viewInfo) (string, error) {
	where := fmt.Sprintf("FROM system.tables WHERE database = %s AND name = ", quoteString(v.Database))
	out, err := l.query(ctx, "SELECT toString(uuid) AS uuid "+where+quoteString(v.Name)+" FORMAT JSONEachRow")
	if err != nil {
		return "", err
	}
	var view struct {
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		return "", fmt.Errorf("read the server's description of the view: %w", err)
	}
	table := hiddenTable(v.Name, view.UUID)
	n, err := l.query(ctx, "SELECT count() "+where+quoteString(table)+" FORMAT TabSeparated")
	if err == nil && n == "0" {
		err = exitcode.Wrap(exitcode.Refused, fmt.Errorf("the server shows no table %s, where the view's rows belong. It is not there, or this login has no grant on it; one on the whole database covers it. Nothing was loaded", tableName(v.Database, table)))
	}
	return table, err
}

// findHidden looks up the hidden tables of the views about to be detached
// whose rows this run loads. A view that is only stopped keeps its name,
// and its rows go in under that.
func (l *nativeLoader) findHidden(ctx context.Context, views []viewInfo, load nativeLoad) (hiddenTables, error) {
	hidden := hiddenTables{}
	for _, v := range views {
		if v.refresh != refreshNone || !v.ownsRows() || !load.holds(v.ref()) || !load.keep(v.Name) {
			continue
		}
		table, err := l.ownTable(ctx, v)
		if err != nil {
			return nil, fmt.Errorf("materialized view %s.%s has a table of its own: %w", v.Database, v.Name, err)
		}
		hidden[v.ref()] = table
	}
	return hidden, nil
}

// PutBack attaches the views a killed run took off and could not attach.
// Those it stopped stay so: one that is started may run at once, and
// BeforeLoad would have to stop it again.
func (d *Dumper) PutBack(ctx context.Context, cfg *config.Config) error {
	l, err := d.loader(cfg)
	if err != nil {
		return err
	}
	for _, name := range cfg.Loaded.Detached() {
		if err := l.attachView(ctx, name); err != nil {
			return fmt.Errorf("attach the materialized view %s again, which the interrupted restore had detached: %w", name, err)
		}
	}
	return nil
}

// attachView attaches a view that may be off. The server's "already
// exists" can also mean that it is off and that a query still uses it.
func (l *nativeLoader) attachView(ctx context.Context, name string) error {
	for deadline := time.Now().Add(settleTimeout); ; l.wait(500 * time.Millisecond) {
		_, err := l.query(ctx, "ATTACH TABLE "+name)
		if err == nil || !(&Dumper{}).AlreadyExists(err) {
			return err
		}
		if there, eerr := l.query(ctx, "EXISTS TABLE "+name+" FORMAT TabSeparated"); eerr != nil || there == "1" {
			return eerr
		}
		if time.Now().After(deadline) {
			return err
		}
	}
}

// BeforeLoad takes off the materialized views that would write rows twice
// (see viewsToDetach) and returns the function that puts them back. A view
// is detached, one with a schedule is stopped.
//
// Neither outlives a restart of the server, so that also brings the views
// back if dbdr is killed before it can. (In a Replicated database a view
// stays stopped.)
func (d *Dumper) BeforeLoad(ctx context.Context, cfg *config.Config, tables []dumper.TableRef) (func(context.Context) error, error) {
	l, err := d.loader(cfg)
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
	if err := l.waitForStatement(ctx, insertsInto(database, l.hidden.of(database, table))...); err != nil {
		return err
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

// insertsInto are the beginnings of dbdr's own INSERTs into a table: a native
// load and a portable one spell a name in two ways.
func insertsInto(database, table string) []string {
	return slices.Compact([]string{"INSERT INTO " + tableName(database, table), "INSERT INTO " + driverIdent(database) + "." + driverIdent(table)})
}

// running are the IDs of the statements that start in one of these ways, as far
// as the login may see them, on the server that answers.
func (l *nativeLoader) running(ctx context.Context, starts ...string) ([]string, error) {
	var conds []string
	for _, s := range starts {
		conds = append(conds, "startsWith(query, "+quoteString(s)+")")
	}
	out, err := l.query(ctx, "SELECT query_id FROM system.processes WHERE "+strings.Join(conds, " OR ")+" ORDER BY query_id FORMAT TabSeparated")
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// giveUp is what helps against an INSERT whose client is gone. KILL QUERY does
// not: it takes effect only when the server stops waiting for more rows.
const giveUp = "If it is what is left of a restore that was cut off, the server ends it by itself, 5 minutes after it lost the client if its receive_timeout is the default. Then run this again"

// Writing is part of dumper.RowChecker. An INSERT whose client is gone goes on
// until the server gives up waiting for the rest of it.
func (d *Dumper) Writing(ctx context.Context, cfg *config.Config, tables []dumper.TableRef) ([]string, error) {
	l, err := d.loader(cfg)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, t := range tables {
		ids, err := l.running(ctx, insertsInto(t.Database, l.hidden.of(t.Database, t.Table))...)
		if denied(err) {
			fmt.Fprintln(safe.Stderr, "note: this login may not read system.processes, so it was not looked at whether an INSERT into the tables is still running. If a load of them was interrupted, wait until the server has ended it")
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("look for a running INSERT into %s.%s: %w", t.Database, t.Table, err)
		}
		for _, id := range ids {
			out = append(out, fmt.Sprintf("an INSERT into %s.%s is still running (query_id %s). %s", t.Database, t.Table, id, giveUp))
		}
	}
	return out, nil
}

// waitForStatement returns once the server runs no statement that starts
// in one of these ways.
func (l *nativeLoader) waitForStatement(ctx context.Context, starts ...string) error {
	deadline := time.Now().Add(settleTimeout)
	for {
		ids, err := l.running(ctx, starts...)
		if err != nil {
			return fmt.Errorf("could not confirm that the server has finished %s: %w", starts[0], err)
		}
		if len(ids) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is still running on the server after %s (query_id %s). %s", starts[0], settleTimeout, ids[0], giveUp)
		}
		l.wait(500 * time.Millisecond)
	}
}

// serverCode is the server's code for an error, 0 if it did not come from
// the server.
func serverCode(err error) int {
	var se *serverError
	if errors.As(err, &se) {
		return se.Code
	}
	var ex *clickhouse.Exception // over the native protocol
	if errors.As(err, &ex) {
		return int(ex.Code)
	}
	return 0
}

// denied reports whether the login lacks a grant; the server's message names it.
func denied(err error) bool { return serverCode(err) == 497 }

// keepsNoRows reports whether a count failed because the table has no rows
// yet, or never has: a File table without its file, or a queue such as Kafka,
// which a direct SELECT is not allowed on.
func keepsNoRows(err error) bool {
	return serverCode(err) == noFile || serverCode(err) == noDirectSelect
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

// whyOff is the reason a view is off, for a person.
func (on serverViews) whyOff(v viewInfo, load nativeLoad) string {
	if v.unread() {
		return "for the load: what it writes to cannot be read"
	}
	d := on.resolve(v)
	name := func(t dumper.TableRef) string { return t.Database + "." + t.Table }
	last := name(d.last())
	through := ""
	if len(d.passes) > 1 {
		var on []string
		for _, t := range d.passes[:len(d.passes)-1] {
			on = append(on, name(t))
		}
		through = " (it writes there through " + strings.Join(on, ", ") + ")"
	}
	if i := slices.IndexFunc(d.passes, load.holds); i >= 0 {
		if i < len(d.passes)-1 { // an entry for an Alias
			last, through = name(d.passes[i]), ""
		}
		return fmt.Sprintf("while %s is loaded from the archive%s", last, through)
	}
	why := fmt.Sprintf("for the load: it writes to database %s, which the archive does not hold%s", d.last().Database, through)
	// Of a table that is not shown, the name of its database says enough.
	if d.kind == outside && (d.engine != "" || load.holdsDatabase(d.last().Database)) {
		is := "which this server does not have, or does not show to this login"
		if d.engine != "" {
			is = "whose engine " + d.engine + " does not keep rows on this server"
		}
		why = fmt.Sprintf("for the load: it writes to %s, %s%s; nothing is sent there", last, is, through)
	}
	if load.portable {
		why += fmt.Sprintf(". If the rows are new to it, insert them by hand: INSERT INTO %s and the view's SELECT", tableName(v.TargetDatabase, v.TargetName))
	}
	if load.writesToOldName(v) {
		source := "its source"
		for _, t := range load.tables {
			if slices.Contains(on.readers[t], v.ref()) {
				source = name(t)
			}
		}
		why += fmt.Sprintf("; rows inserted into %s from now on go to %s", source, name(v.target()))
	}
	return why
}

// sayNotInDump tells which tables of the loaded databases a view fills and
// the archive has no rows of.
func (on serverViews) sayNotInDump(load nativeLoad) {
	for _, v := range on.views {
		if v.unread() || !load.holdsDatabase(v.Database) {
			continue
		}
		name := v.Database + "." + v.Name
		if here := (dumper.TableRef{Database: v.Database, Table: v.TargetName}); load.writesToOldName(v) && on.has(here) && !load.holds(here) {
			fmt.Fprintf(safe.Stderr, "%s.%s stays empty: the archive has no rows of it (it may have been made with --rebuild-mv-data), and %s writes to %s.%s\n",
				here.Database, here.Table, name, v.TargetDatabase, v.TargetName)
		}
		d := on.resolve(v)
		if d.kind != kept || !load.takes(d) || load.holds(d.last()) {
			continue
		}
		switch t := d.last(); {
		case v.refresh != refreshNone:
			fmt.Fprintf(safe.Stderr, "%s.%s: its rows are not in the dump; %s refreshes on a schedule and fills it then\n", t.Database, t.Table, name)
		case v.ownsRows():
			fmt.Fprintf(safe.Stderr, "%s: its rows are not in the dump; it holds what its source gives\n", name)
		}
	}
}

// mayNotDetach refuses a load for which a view has to be off, by a login
// that may not take it off or put it back.
func mayNotDetach(v viewInfo, err error) error {
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("materialized view %s.%s has to be off during the load, and this login may not do that. Nothing was loaded. Use one that has %s on it: %w", v.Database, v.Name, viewGrants, err))
}

func (l *nativeLoader) detachViews(ctx context.Context, tables []dumper.TableRef) (func(context.Context) error, error) {
	on, err := l.materializedViews(ctx)
	if err != nil {
		return nil, fmt.Errorf("list materialized views: %w", err)
	}
	load := newNativeLoad(l.cfg, tables)
	off, err := viewsToDetach(on, load)
	if err != nil {
		return nil, err
	}
	if err := l.mayTakeOff(ctx, on, off); err != nil {
		return nil, err
	}
	on.sayNotInDump(load)
	var detach, stop []viewInfo
	for _, v := range off {
		if v.refresh != refreshNone {
			stop = append(stop, v)
		} else {
			detach = append(detach, v)
		}
	}
	stop, stopped, err := l.stoppedAlready(ctx, stop)
	if err != nil {
		return nil, err
	}
	told := func(t dumper.TableRef) bool {
		return slices.ContainsFunc(off, func(v viewInfo) bool { return v.ref() == t }) ||
			slices.ContainsFunc(stopped, func(v resume.StoppedView) bool { return v.Database == t.Database && v.Table == t.Table })
	}
	if err := l.sayOffAlready(ctx, load, told); err != nil {
		return nil, err
	}
	if len(detach)+len(stop)+len(stopped) == 0 {
		return nil, nil
	}
	if l.hidden, err = l.findHidden(ctx, detach, load); err != nil {
		return nil, err
	}

	var detached []viewInfo
	putBack := func(ctx context.Context) error {
		var failed []string
		for _, v := range detached {
			name := tableName(v.Database, v.Name)
			if err := l.attachView(ctx, name); err != nil {
				failed = append(failed, fmt.Sprintf("  ATTACH TABLE %s;   -- %v", name, err))
				continue
			}
			fmt.Fprintf(safe.Stderr, "attached materialized view %s.%s again\n", v.Database, v.Name)
		}
		if len(failed) == 0 {
			if err := l.cfg.Loaded.SetDetached(nil); err != nil {
				return err
			}
		}
		left, notStarted, ran := l.startAgain(ctx, stopped)
		if err := l.cfg.Loaded.SetStopped(left); err != nil {
			return err
		}
		failed = append(failed, notStarted...)
		var errs []error
		if len(failed) > 0 {
			errs = append(errs, fmt.Errorf("%d materialized view(s) are still off and will not see new rows until they are put back. Run:\n%s",
				len(failed), strings.Join(failed, "\n")))
		}
		if len(ran) > 0 {
			errs = append(errs, ranError(ran))
		}
		return errors.Join(errs...)
	}
	// giveUp puts back every one before a load that cannot begin ends.
	giveUp := func(err error) (func(context.Context) error, error) {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if aerr := putBack(actx); aerr != nil {
			return nil, fmt.Errorf("%w; and %v", err, aerr)
		}
		return nil, err
	}

	names := make([]string, len(detach))
	for i, v := range detach {
		names[i] = tableName(v.Database, v.Name)
		// It is on, so this changes nothing: it finds out now, and not
		// after the load, that the login may not put it back.
		if _, err := l.query(ctx, "ATTACH TABLE "+names[i]); denied(err) {
			return nil, mayNotDetach(v, err)
		}
	}
	if err := l.cfg.Loaded.SetDetached(names); err != nil {
		return nil, err
	}
	for _, v := range stop {
		sv := resume.StoppedView{Database: v.Database, Table: v.Name, Replicated: on.replicated[v.Database]}
		// On record before it is stopped, as its state may be all that a
		// killed run leaves of it.
		stopped = append(stopped, sv)
		if err := l.cfg.Loaded.SetStopped(stopped); err != nil {
			stopped = stopped[:len(stopped)-1]
			return giveUp(err)
		}
		if err := l.stopView(ctx, &stopped[len(stopped)-1]); err != nil {
			if serverCode(err) != 0 { // the server's word: it is as it was
				stopped = stopped[:len(stopped)-1]
			}
			if denied(err) {
				return giveUp(mayNotStop(v.ref(), err))
			}
			return giveUp(fmt.Errorf("stop materialized view %s.%s: %w", v.Database, v.Name, err))
		}
		fmt.Fprintf(safe.Stderr, "stopped materialized view %s.%s %s\n", v.Database, v.Name, on.whyOff(v, load))
	}
	for _, v := range detach {
		statement := "DETACH TABLE " + tableName(v.Database, v.Name)
		// Before the query: if its answer is lost, the view may be off.
		detached = append(detached, v)
		if _, err := l.query(ctx, statement); err != nil {
			if serverCode(err) != 0 { // the server's word, not a proxy's
				detached = detached[:len(detached)-1] // it is on
			} else {
				actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
				if werr := l.waitForStatement(actx, statement); werr != nil {
					fmt.Fprintf(safe.Stderr, "%v\n", werr)
				}
				cancel()
			}
			if denied(err) {
				return giveUp(mayNotDetach(v, err))
			}
			return giveUp(fmt.Errorf("detach materialized view %s.%s: %w", v.Database, v.Name, err))
		}
		fmt.Fprintf(safe.Stderr, "detached materialized view %s.%s %s\n", v.Database, v.Name, on.whyOff(v, load))
	}
	return putBack, nil
}
