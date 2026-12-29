package clickhouse

import (
	"slices"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/dumper"
)

// Where the rows that a view writes end up (bug 0025). Some tables keep
// none: they pass them on to another table, or out of the server.

// tableEngine is a table's engine: its name, and the clause with its
// arguments as system.tables.engine_full or a CREATE statement has it.
type tableEngine struct{ name, full string }

// destination is where rows that are inserted into a table end up.
type destination struct {
	// passes are the tables on the way, the last one included. Views that
	// read any of them get the rows as well.
	passes []dumper.TableRef
	kind   destinationKind
	// engine is that of the last table; "" if the server has no such
	// table, or does not show it.
	engine string
}

type destinationKind int

const (
	kept    destinationKind = iota // the last of passes keeps them
	nowhere                        // they are thrown away
	outside                        // they leave the server, or nobody can tell
)

func (d destination) last() dumper.TableRef { return d.passes[len(d.passes)-1] }

// follow finds out where rows inserted into t end up.
func (on serverViews) follow(t dumper.TableRef) destination {
	var d destination
	for {
		if slices.Contains(d.passes, t) { // a circle
			d.kind = outside
			return d
		}
		d.passes = append(d.passes, t)
		if i := slices.IndexFunc(on.views, func(v viewInfo) bool { return v.ref() == t }); i >= 0 {
			v := on.views[i]
			d.engine = "MaterializedView"
			if v.unread() {
				d.kind = outside
				return d
			}
			if v.ownsRows() {
				return d
			}
			t = v.target()
			continue
		}
		e, ok := on.tables[t]
		d.engine = e.name
		switch {
		case !ok:
			d.kind = outside
			return d
		case e.name == "Null":
			d.kind = nowhere
			return d
		case passesOn(e.name):
			next, ok := on.passedTo(t, e)
			if !ok {
				d.kind = outside
				return d
			}
			if next.Table == "" { // a Buffer without a table behind it
				d.kind = nowhere
				return d
			}
			t = next
		case keepsRows(e.name):
			return d
		default:
			d.kind = outside
			return d
		}
	}
}

func passesOn(engine string) bool {
	return engine == "Distributed" || engine == "Buffer" || engine == "Alias"
}

// keepsRows reports whether a table with this engine has the rows on the
// server itself. An engine that is not known here is taken for one that
// sends them away: that cannot be undone.
func keepsRows(engine string) bool {
	switch engine {
	case "Log", "TinyLog", "StripeLog", "Memory", "EmbeddedRocksDB", "File", "TimeSeries":
		return true
	}
	return strings.HasSuffix(engine, "MergeTree") || strings.HasSuffix(engine, "Set") || strings.HasSuffix(engine, "Join")
}

// passedTo returns the table that a table which keeps no rows is made
// for; ok is false if its arguments do not say.
func (on serverViews) passedTo(t dumper.TableRef, e tableEngine) (next dumper.TableRef, ok bool) {
	args, ok := engineArgs(e)
	if !ok {
		return next, false
	}
	switch {
	case e.name == "Distributed" && len(args) >= 3:
		// Without a database it is the default one of the other end.
		return dumper.TableRef{Database: args[1], Table: args[2]}, args[1] != "" && args[2] != ""
	case e.name == "Buffer" && len(args) >= 2:
		return dumper.TableRef{Database: args[0], Table: args[1]}, args[1] == "" || args[0] != ""
	case e.name == "Alias" && len(args) == 2:
		return dumper.TableRef{Database: args[0], Table: args[1]}, args[0] != "" && args[1] != ""
	case e.name == "Alias" && len(args) == 1 && args[0] != "":
		// Alias('d.t') is table t of database d.
		if db, table, dotted := strings.Cut(args[0], "."); dotted {
			if split := (dumper.TableRef{Database: db, Table: table}); on.has(split) {
				return split, true
			}
		}
		return dumper.TableRef{Database: t.Database, Table: args[0]}, true
	}
	return next, false
}

func (on serverViews) has(t dumper.TableRef) bool {
	_, ok := on.tables[t]
	return ok
}

// engineArgs reads the arguments of an engine, "Buffer('d', 't', 1, ...)",
// as far as they are names or strings. An argument that is neither is "",
// and is not one of those that matter; ok is false if one of the first
// three is an expression.
func engineArgs(e tableEngine) (args []string, ok bool) {
	r := &clauseReader{rest: e.full}
	if !r.words(e.name) || !r.sign('(') {
		return nil, false
	}
	for !r.sign(')') {
		var arg string
		if r.at('\'') {
			arg, ok = r.quoted('\'')
		} else {
			arg, ok = r.name()
		}
		if !ok || !r.at(',') && !r.at(')') {
			if len(args) < 3 {
				return nil, false
			}
			for arg = ""; !r.at(',') && !r.at(')'); {
				if !r.skip() {
					return nil, false
				}
			}
		}
		args = append(args, arg)
		r.sign(',')
	}
	return args, true
}

// readTable reads the name and the engine of a table from its CREATE
// statement, for a table that a schema file is about to create.
func readTable(statement string) (t dumper.TableRef, e tableEngine, ok bool) {
	r := &clauseReader{rest: statement}
	if !r.words("CREATE", "TABLE") {
		return t, e, false
	}
	r.words("IF", "NOT", "EXISTS")
	if t, ok = r.table(); !ok || r.words("UUID") && !r.str() {
		return t, e, false
	}
	for !r.words("ENGINE") {
		if !r.skip() {
			return t, e, false
		}
	}
	if !r.sign('=') {
		return t, e, false
	}
	e.full = strings.TrimSpace(r.rest)
	e.name = r.word()
	return t, e, e.name != ""
}
