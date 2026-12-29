package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// Views with a schedule of their own (REFRESH), for the time of a load
// (bug 0025). Such a view runs as soon as it is attached, so it is not
// detached but stopped, and runs again when its schedule says so.

// insertEmpty puts EMPTY into the CREATE statement of a refreshable view,
// so that it does not run when it is created. ok is false, and the
// statement as it was, if it is not one or has EMPTY already.
//
// The server does not keep EMPTY: a dump has to add it.
func insertEmpty(statement string) (string, bool) {
	st, ok := readView(statement)
	if !ok || st.refresh == refreshNone {
		return statement, false
	}
	r := &clauseReader{rest: statement}
	if _, ok := r.viewHead(); !ok {
		return statement, false
	}
	for {
		r.at(0)
		at := len(statement) - len(r.rest)
		switch {
		case r.words("EMPTY"):
			return statement, false
		case r.words("DEFINER"), r.words("SQL", "SECURITY"), r.words("AS"):
			return statement[:at] + "EMPTY " + statement[at:], true
		case !r.skip():
			return statement, false
		}
	}
}

// BeforeRows is a statement of the schema file as it has to be if the run
// loads rows after it.
func (d *Dumper) BeforeRows(statement string) string {
	s, _ := insertEmpty(statement)
	return s
}

// disabled is what system.view_refreshes says of a stopped view.
const disabled = "Disabled"

// statusOf returns the state of a view's schedule, "" if it has none.
func (l *nativeLoader) statusOf(ctx context.Context, v dumper.TableRef) (string, error) {
	return l.query(ctx, fmt.Sprintf("SELECT status FROM system.view_refreshes WHERE database = %s AND view = %s FORMAT TabSeparated",
		quoteString(v.Database), quoteString(v.Table)))
}

// refreshGrants is what a login needs to stop a refreshable view.
const refreshGrants = "SYSTEM VIEWS on it, and SELECT on system.view_refreshes"

// mayNotStop refuses a load for which a refreshable view has to be
// stopped, by a login that may not do that.
func mayNotStop(v dumper.TableRef, err error) error {
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("materialized view %s.%s refreshes itself and has to be stopped during the load, and this login may not do that. Nothing was loaded. It needs %s: GRANT SYSTEM VIEWS ON %s TO <login>; GRANT SELECT ON system.view_refreshes TO <login>. (%w)",
		v.Database, v.Table, refreshGrants, tableName(v.Database, v.Table), err))
}

// Codes of the server's errors.
const (
	notImplemented = 48
	unknownTable   = 60
	incorrectQuery = 80
	noFile         = 107
	noDirectSelect = 620 // from a queue
)

// switchView stops a view's schedule, or starts it. In a Replicated
// database a view runs on one replica at a time, and is stopped on all of
// them, unless each replica runs it by itself; v says so afterwards. what
// is STOP or START.
func (l *nativeLoader) switchView(ctx context.Context, what string, v *resume.StoppedView) error {
	name := tableName(v.Database, v.Table)
	if v.Replicated {
		_, err := l.query(ctx, "SYSTEM "+what+" REPLICATED VIEW "+name)
		if serverCode(err) != incorrectQuery {
			return err
		}
		v.Replicated = false
	}
	_, err := l.query(ctx, "SYSTEM "+what+" VIEW "+name)
	return err
}

func startLine(v resume.StoppedView) string {
	kind := "VIEW"
	if v.Replicated {
		kind = "REPLICATED VIEW"
	}
	return fmt.Sprintf("SYSTEM START %s %s", kind, tableName(v.Database, v.Table))
}

// stopView stops a view and waits until it does nothing any more: the
// server only takes note of the request.
func (l *nativeLoader) stopView(ctx context.Context, v *resume.StoppedView) error {
	if err := l.switchView(ctx, "STOP", v); err != nil {
		return err
	}
	ref := dumper.TableRef{Database: v.Database, Table: v.Table}
	for deadline := time.Now().Add(settleTimeout); ; l.wait(100 * time.Millisecond) {
		status, err := l.statusOf(ctx, ref)
		if err != nil || status == disabled {
			return err
		}
		if status == "" {
			return errors.New("system.view_refreshes does not show it, so nobody can tell whether it has stopped")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("it is still %s %s after SYSTEM STOP VIEW", status, settleTimeout)
		}
	}
}

// startAgain starts the views that dbdr stopped. One that is not stopped
// any more was started by somebody else, or by a restart of the server,
// and may have changed the rows that were loaded. left are the views that
// a later run still has to know of.
func (l *nativeLoader) startAgain(ctx context.Context, stopped []resume.StoppedView) (left []resume.StoppedView, failed, ran []string) {
	for _, v := range stopped {
		name := v.Database + "." + v.Table
		status, err := l.statusOf(ctx, dumper.TableRef{Database: v.Database, Table: v.Table})
		if err == nil && status != disabled {
			left, ran = append(left, v), append(ran, name)
			continue
		}
		if err == nil {
			err = l.switchView(ctx, "START", &v)
		}
		if err != nil {
			left, failed = append(left, v), append(failed, fmt.Sprintf("  %s;   -- %v", startLine(v), err))
			continue
		}
		fmt.Fprintf(safe.Stderr, "started materialized view %s again; it refreshes on its schedule\n", name)
	}
	return left, failed, ran
}

func ranError(views []string) error {
	return fmt.Errorf("materialized view(s) %s refresh themselves and were started during the load, by a restart of the server or by somebody: they may have added rows to the restored ones or replaced them. Compare them with the source, or empty the database, delete the --resume file if there is one, and restore again",
		strings.Join(views, ", "))
}

// stoppedAlready sorts the views with a schedule that have to be off into
// those to stop now and those that an interrupted run of this restore has
// stopped. One that somebody else stopped is in neither, and stays off.
func (l *nativeLoader) stoppedAlready(ctx context.Context, views []viewInfo) (stop []viewInfo, ours []resume.StoppedView, err error) {
	var ran []string
	for _, v := range l.cfg.Loaded.Stopped() {
		status, err := l.statusOf(ctx, dumper.TableRef{Database: v.Database, Table: v.Table})
		if err != nil {
			return nil, nil, err
		}
		switch {
		case status == disabled:
			ours = append(ours, v)
		case l.cfg.Loaded.Begun():
			ran = append(ran, v.Database+"."+v.Table)
		}
	}
	if len(ran) > 0 {
		return nil, nil, exitcode.Wrap(exitcode.Refused, fmt.Errorf("%w. Nothing more was loaded", ranError(ran)))
	}
	for _, v := range views {
		if slices.ContainsFunc(ours, func(o resume.StoppedView) bool { return o.Database == v.Database && o.Table == v.Name }) {
			continue
		}
		status, err := l.statusOf(ctx, v.ref())
		if denied(err) {
			return nil, nil, mayNotStop(v.ref(), err)
		}
		if err != nil {
			return nil, nil, err
		}
		if status == disabled {
			fmt.Fprintf(safe.Stderr, "materialized view %s.%s was stopped before this restore and stays so (SYSTEM START VIEW %s starts it)\n",
				v.Database, v.Name, tableName(v.Database, v.Name))
			continue
		}
		stop = append(stop, v)
	}
	return stop, ours, nil
}
