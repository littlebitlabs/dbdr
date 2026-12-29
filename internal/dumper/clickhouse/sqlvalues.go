package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// The rows of a --format=sql dump are written by the server: it knows
// every type it has, and dbdr does not. They used to be built here from
// the driver's Go values, which cannot tell a named tuple from a map or a
// Time from a DateTime, and made text of bytes that are not (bug 0026).

// sqlRows is how the rows of one table are read as SQL text.
type sqlRows struct {
	columns  []string
	settings []setting
}

// serverSetting is a setting as the login has it.
type serverSetting struct {
	value string
	fixed bool // the login may not change it
}

// rowSettings are the settings that change how a row is written, with the
// values a dump needs. types limits one to the tables that have a column
// of such a type.
var rowSettings = []struct {
	setting
	types []string
}{
	// Without a time zone in the text, a time in the hour the clocks go
	// back, or read by a server in another zone, is another time.
	{setting{"date_time_output_format", "iso"}, []string{"DateTime", "DateTime32", "DateTime64"}},
	{setting{"output_format_values_escape_quote_with_quote", "0"}, nil},
	{setting{"output_format_float_precision", "0"}, nil}, // 0: all of them
	{setting{"output_format_trim_fixed_string", "0"}, nil},
	{setting{"output_format_always_write_decimal_point_in_float_and_decimal", "0"}, nil},
	{setting{"interval_output_format", "numeric"}, nil},
	{setting{"composed_data_type_output_format_mode", "default"}, nil},
	{setting{"bool_true_representation", "true"}, nil},
	{setting{"bool_false_representation", "false"}, nil},
}

// neededSettings returns the settings to change for a table with columns
// of these types. have is what the server says; it may not know them all.
// One that is right already is left alone: a login with readonly = 1 may
// change none.
func neededSettings(types []string, have map[string]serverSetting) ([]setting, error) {
	var names []string
	for _, t := range types {
		names = append(names, typeNames(t)...)
	}
	var out []setting
	for _, s := range rowSettings {
		h, known := have[s.name]
		if !known || h.value == s.value ||
			s.types != nil && !slices.ContainsFunc(s.types, func(t string) bool { return slices.Contains(names, t) }) {
			continue
		}
		if h.fixed {
			return nil, fmt.Errorf("its rows can only be written as SQL with the setting %s = '%s', and this login may not change settings (readonly). Add that setting to the login's own",
				s.name, s.value)
		}
		out = append(out, s.setting)
	}
	return out, nil
}

// notForSQL returns the name of the type in chType that a value written
// as SQL does not keep, or "". Such a column holds values of several
// types, and their text does not say which: 5 may be an Int32 or an
// Int64, and comes back as what the server takes it for.
func notForSQL(chType string) string {
	for _, n := range typeNames(chType) {
		switch n {
		case "Variant", "Dynamic", "JSON", "Object", "Geometry":
			return n
		}
	}
	return ""
}

// typeNames returns the names of the types in chType, and the numbers
// among their parameters, in order: Array and DateTime for
// Array(DateTime('UTC')). The names of a tuple's elements and strings are
// not among them.
func typeNames(chType string) []string {
	var out []string
	word := ""
	end := func() {
		if word != "" {
			out = append(out, word)
		}
		word = ""
	}
	for i := 0; i < len(chType); i++ {
		switch c := chType[i]; c {
		case '(', ')', ',':
			end()
		case ' ', '\n', '\t', '=':
			// "name Type": what comes before a space is not the type.
			word = ""
		case '\'', '`', '"':
			for i++; i < len(chType) && chType[i] != c; i++ {
				if chType[i] == '\\' {
					i++
				}
			}
			word = "" // a doubled quote starts the next run at once
		default:
			word += string(c)
		}
	}
	end()
	return out
}

// planSQLRows finds out how to read the rows of each of entities as SQL
// text. It refuses, before anything is written, if one cannot be.
func planSQLRows(ctx context.Context, d *Dumper, entities []*entity) error {
	if len(entities) == 0 {
		return nil
	}
	have, err := d.rowSettings(ctx)
	if err != nil {
		return err
	}
	var refused []string
	for _, e := range entities {
		columns, types, err := d.rowColumns(ctx, e)
		if err != nil {
			return fmt.Errorf("%s.%s: read its columns: %w", e.Database, e.Name, err)
		}
		var bad []string
		for i, t := range types {
			if n := notForSQL(t); n != "" {
				bad = append(bad, fmt.Sprintf("%s (%s)", columns[i], n))
			}
		}
		if len(bad) > 0 {
			refused = append(refused, fmt.Sprintf("%s.%s: a value of type Variant, Dynamic, JSON or Geometry does not keep its type when it is written as SQL: %s", e.Database, e.Name, strings.Join(bad, ", ")))
			continue
		}
		settings, err := neededSettings(types, have)
		if err != nil {
			refused = append(refused, fmt.Sprintf("%s.%s: %v", e.Database, e.Name, err))
			continue
		}
		e.sqlRows = &sqlRows{columns: columns, settings: settings}
	}
	if len(refused) > 0 {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s. Use --format=native, or leave the table(s) out with --exclude-table", strings.Join(refused, "; ")))
	}
	return nil
}

// rowSettings returns those of rowSettings that the server knows.
func (d *Dumper) rowSettings(ctx context.Context) (map[string]serverSetting, error) {
	names := make([]string, len(rowSettings))
	for i, s := range rowSettings {
		names[i] = quoteString(s.name)
	}
	rows, err := d.conn.Query(ctx, "SELECT name, value, toString(readonly) FROM system.settings WHERE name IN ("+strings.Join(names, ", ")+")")
	if err != nil {
		return nil, fmt.Errorf("read system.settings: %w", err)
	}
	defer rows.Close()
	have := map[string]serverSetting{}
	for rows.Next() {
		var name, value, readonly string
		if err := rows.Scan(&name, &value, &readonly); err != nil {
			return nil, fmt.Errorf("read system.settings: %w", err)
		}
		have[name] = serverSetting{value: value, fixed: readonly != "0"}
	}
	return have, rows.Err()
}

// rowColumns returns the names and types of the columns of e that a dump
// holds. Unlike system.columns, it fails if the login may not read one.
func (d *Dumper) rowColumns(ctx context.Context, e *entity) (columns, types []string, err error) {
	rows, err := d.conn.Query(ctx, fmt.Sprintf("DESCRIBE (SELECT %s FROM %s.%s)", e.selectList(), quoteIdent(e.Database), quoteIdent(e.Name)))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	dest := make([]any, max(2, len(rows.Columns())))
	for i := range dest {
		dest[i] = new(string)
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		columns = append(columns, *dest[0].(*string))
		types = append(types, *dest[1].(*string))
	}
	return columns, types, rows.Err()
}

// selectSQLRows is the query for the rows of e that predicate selects,
// each as the text "(1,'a')". Not with formatRowNoNewline, which on 24.8
// cuts off the last character, whatever it is.
func (e *entity) selectSQLRows(predicate string, keyExprs []string) string {
	query := fmt.Sprintf("SELECT formatRow('Values', %s) FROM %s.%s%s",
		strings.Join(quoteIdents(e.sqlRows.columns), ", "), quoteIdent(e.Database), quoteIdent(e.Name), where(predicate))
	if len(keyExprs) > 0 {
		query += " ORDER BY " + strings.Join(keyExprs, ", ")
	}
	return query
}

// completeRow returns the text of a row without a line break after it, and
// an error if it is not a whole row: a dump would be written that no
// server can read.
func completeRow(row string) (string, error) {
	row = strings.TrimRight(row, "\n")
	if !strings.HasPrefix(row, "(") || !strings.HasSuffix(row, ")") {
		return "", errors.New("this server did not write the row as (value, ...); use --format=native")
	}
	return row, nil
}

// withSettings returns ctx for a query with these settings.
func withSettings(ctx context.Context, settings []setting) context.Context {
	if len(settings) == 0 {
		return ctx
	}
	m := ch.Settings{}
	for _, s := range settings {
		m[s.name] = s.value
	}
	return ch.Context(ctx, ch.WithSettings(m))
}

// timeInput lets a server read the times of a dump, 2026-01-02T03:04:05Z.
// It is the default of new releases, and 'basic' that of older ones.
var timeInput = setting{"date_time_input_format", "best_effort"}

// writeTimeInput writes timeInput into a dump that holds rows.
func writeTimeInput(w io.Writer, cfg *config.Config) {
	if !cfg.SchemaOnly {
		fmt.Fprintf(w, "SET %s = '%s';\n\n", timeInput.name, timeInput.value)
	}
}

// sayReadsOtherwise warns if this server changes some of the values in the
// text of an SQL dump. 24.8 does: it adds a fraction of a second before
// 1970 where it has to take it away, and reads some floating-point numbers
// as the one next to them.
func (d *Dumper) sayReadsOtherwise(ctx context.Context) {
	var ms int64
	var f float64
	err := d.conn.QueryRow(ctx, "SELECT toUnixTimestamp64Milli(parseDateTime64BestEffort('1969-12-31T23:59:58.750Z', 3, 'UTC')), toFloat64(toFloat32('3.4028235e38'))").Scan(&ms, &f)
	if err == nil && (ms != -1250 || f != math.MaxFloat32) {
		fmt.Fprintln(safe.Stderr, "warning: this server is of an older release that reads some values of an SQL dump as others: times before 1970 with a fraction of a second, and the last digit of some Float32 and Float64. A dump with --format=native keeps them")
	}
}
