package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// How values go into and come out of a portable dump (bugs 0027, 0028).

// portableTextSQL makes the text of a value the same whatever the
// database, the role or the server has set, for the transaction.
const portableTextSQL = `SELECT pg_catalog.set_config(name, value, true) FROM (VALUES
	('DateStyle', 'ISO'), ('IntervalStyle', 'postgres'), ('TimeZone', 'UTC'),
	('bytea_output', 'hex'), ('extra_float_digits', '3')) AS s(name, value)`

// portableSelect is the select list of a portable dump of e. pgx has no
// Go value for some types, and for others none that keeps every digit;
// those are read as the server's own text.
func portableSelect(e *entity) string {
	out := make([]string, len(e.Columns))
	for i, c := range e.Columns {
		name := quoteIdent(c.Name)
		t, ok := schema.ParsePGType(c.Type)
		in := t.Innermost()
		switch asText := in.Kind == schema.KindJSON || in.Unlimited(); {
		case !ok:
			// Not ::text, which takes the padding off a domain over
			// character(n).
			out[i] = fmt.Sprintf("CASE WHEN %s IS DISTINCT FROM NULL THEN pg_catalog.format('%%s', %s) END", name, name)
		case asText && t.Kind == schema.KindArray:
			out[i] = name + "::text[]"
		case asText:
			out[i] = name + "::text"
		default:
			out[i] = name
		}
	}
	return strings.Join(out, ", ")
}

// maxDimensions is the most an array of PostgreSQL has.
const maxDimensions = 6

// tableFacts is what a table's rows say about how to dump them.
type tableFacts struct {
	rows int64
	// arrays has, for the index of each array column, its number of
	// dimensions, 0 if every array is empty, and whether an element is NULL.
	arrays map[int]arrayFacts
	wide   bool // a value needs formatver.WideValues
}

type arrayFacts struct {
	dims  int
	nulls bool
}

// tooWide is the condition that a date or time from low to high is not
// one that every format version holds.
func tooWide(low, high string) string {
	return fmt.Sprintf("%s < '1677-09-22' OR %s > '2262-04-11'", low, high)
}

// factsOf is, for each column of e that decides how it is dumped, an
// expression over all rows: an array of its fewest and most dimensions,
// and, as 0 or 1, whether an array does not begin at 1, whether an
// element is NULL, and whether a value is too wide.
func factsOf(e *entity) (columns []int, exprs []string) {
	for i, c := range e.Columns {
		t, ok := schema.ParsePGType(c.Type)
		if !ok {
			continue
		}
		name := quoteIdent(c.Name)
		in := t.Innermost()
		moment := in.Kind == schema.KindDate || in.Kind == schema.KindDateTime
		flag := func(cond string) string { return "coalesce((" + cond + ")::int, 0)" }
		var expr string
		switch {
		case t.Kind == schema.KindArray:
			var lower []string
			for d := 1; d <= maxDimensions; d++ {
				lower = append(lower, fmt.Sprintf("array_lower(%s, %d) <> 1", name, d))
			}
			some := func(cond string) string {
				return flag(fmt.Sprintf("bool_or(EXISTS (SELECT FROM unnest(%s) AS u(v) WHERE %s))", name, cond))
			}
			wide := "0"
			if moment {
				wide = some(tooWide("v", "v"))
			}
			expr = fmt.Sprintf("ARRAY[coalesce(min(array_ndims(%s)), 0), coalesce(max(array_ndims(%s)), 0), %s, %s, %s]",
				name, name, flag("bool_or("+strings.Join(lower, " OR ")+")"), some("v IS NULL"), wide)
		case moment:
			expr = "ARRAY[0, 0, 0, 0, " + flag(tooWide("min("+name+")", "max("+name+")")) + "]"
		default:
			continue
		}
		columns, exprs = append(columns, i), append(exprs, expr)
	}
	return columns, exprs
}

// readFacts counts e's rows and looks through the columns of factsOf.
func readFacts(ctx context.Context, conn *pgx.Conn, e *entity) (*tableFacts, error) {
	columns, exprs := factsOf(e)
	f := &tableFacts{arrays: map[int]arrayFacts{}}
	got := make([][]int32, len(columns))
	dest := []any{&f.rows}
	for i := range got {
		dest = append(dest, &got[i])
	}
	query := fmt.Sprintf("SELECT %s FROM %s", strings.Join(append([]string{"count(*)"}, exprs...), ", "), e.dataSource())
	if err := conn.QueryRow(ctx, query).Scan(dest...); err != nil {
		return nil, fmt.Errorf("postgres: count rows for %s: %w", e.qualifiedName(), explainRowSecurity(err))
	}
	for i, at := range columns {
		c, v := e.Columns[at], got[i]
		low, high, moved, nulls, wide := v[0], v[1], v[2] != 0, v[3] != 0, v[4] != 0
		if low != high {
			return nil, exitcode.Wrap(exitcode.Refused, fmt.Errorf("postgres: %s.%s: column %q has arrays of %d and of %d dimensions, and the portable format has no type for that. Dump it with --format=native, or leave the table out with --exclude-table", e.Schema, e.Name, c.Name, low, high))
		}
		if moved {
			fmt.Fprintf(safe.Stderr, "warning: %s.%s: column %q has arrays that are not numbered from 1, such as '[0:1]={7,8}'; in this dump they are\n", e.Schema, e.Name, c.Name)
		}
		if strings.HasSuffix(c.Type, "[]") {
			f.arrays[at] = arrayFacts{dims: int(high), nulls: nulls}
		}
		f.wide = f.wide || wide || nulls || high > 1
	}
	return f, nil
}

// apply makes the types of t's arrays what their values are: PostgreSQL
// calls an array of arrays integer[] too.
func (f *tableFacts) apply(t *schema.Table) {
	for i, a := range f.arrays {
		was := t.Columns[i].Type
		if was.Kind != schema.KindArray {
			continue
		}
		dims := a.dims
		if dims == 0 {
			dims = was.Depth()
		}
		in := was.Innermost()
		in.Nullable = a.nulls
		for ; dims > 0; dims-- {
			elem := in
			in = schema.Type{Kind: schema.KindArray, Elem: &elem}
		}
		t.Columns[i].Type = in
	}
}

// portableFacts looks through the rows of tables, before anything is
// written, for what decides how they are dumped. It corrects the types in
// schemaTables, and returns the format version the dump needs and the
// facts, nil for a table it did not have to read: a schema alone needs
// only those with a date, a time or an array.
func (d *Dumper) portableFacts(ctx context.Context, conn *pgx.Conn, cfg *config.Config, tables []*entity, schemaTables []schema.Table) (int, []*tableFacts, error) {
	facts := make([]*tableFacts, len(tables))
	wide := false
	var read []*entity
	for _, e := range tables {
		if columns, _ := factsOf(e); len(columns) > 0 {
			read = append(read, e)
		}
	}
	if cfg.SchemaOnly {
		if err := checkRowSecurity(ctx, conn, cfg.Database, read); err != nil {
			return 0, nil, err
		}
	}
	for i, e := range tables {
		columns, _ := factsOf(e)
		if cfg.SchemaOnly && len(columns) == 0 || !cfg.SchemaOnly && cfg.Resume.Finished(cfg.Database, e.key()) != nil {
			continue
		}
		key := cfg.Database + "/" + e.key()
		f := d.facts[key]
		if f == nil {
			var err error
			if f, err = readFacts(ctx, conn, e); err != nil {
				return 0, nil, err
			}
			if d.facts == nil {
				d.facts = map[string]*tableFacts{}
			}
			d.facts[key] = f // the snapshot is the same for the data
		}
		f.apply(&schemaTables[i])
		facts[i], wide = f, wide || f.wide
	}
	version := portable.VersionFor(schemaTables)
	if wide {
		version = formatver.WideValues
	}
	return version, facts, nil
}

// portableValues returns the current row, arrays of arrays as such: pgx
// gives their elements in one list.
func portableValues(conn *pgx.Conn, rows pgx.Rows, cols []schema.Column) ([]any, error) {
	vals, err := rows.Values()
	if err != nil {
		return nil, err
	}
	for i, c := range cols {
		if _, ok := vals[i].([]any); !ok || c.Type.Kind != schema.KindArray {
			continue
		}
		fd := rows.FieldDescriptions()[i]
		var a pgtype.Array[any]
		if err := conn.TypeMap().Scan(fd.DataTypeOID, fd.Format, rows.RawValues()[i], &a); err != nil {
			return nil, fmt.Errorf("column %q: %w", c.Name, err)
		}
		if n := len(a.Dims); n > 0 && n != c.Type.Depth() {
			return nil, fmt.Errorf("column %q has an array of %d dimensions, and had only arrays of %d when the dump began. Run the dump again", c.Name, n, c.Type.Depth())
		}
		vals[i] = nest(a.Elements, a.Dims)
	}
	return vals, nil
}

func nest(elems []any, dims []pgtype.ArrayDimension) []any {
	if len(dims) < 2 {
		return elems
	}
	out := make([]any, dims[0].Length)
	size := len(elems) / len(out)
	for i := range out {
		out[i] = nest(elems[i*size:(i+1)*size], dims[1:])
	}
	return out
}

// pgInfinity is infinity or -infinity for a column of any of the three
// types that have it.
type pgInfinity pgtype.InfinityModifier

func (i pgInfinity) DateValue() (pgtype.Date, error) {
	return pgtype.Date{InfinityModifier: pgtype.InfinityModifier(i), Valid: true}, nil
}

func (i pgInfinity) TimestampValue() (pgtype.Timestamp, error) {
	return pgtype.Timestamp{InfinityModifier: pgtype.InfinityModifier(i), Valid: true}, nil
}

func (i pgInfinity) TimestamptzValue() (pgtype.Timestamptz, error) {
	return pgtype.Timestamptz{InfinityModifier: pgtype.InfinityModifier(i), Valid: true}, nil
}

// pgColumn converts the values of one column of a portable file for a
// load, and counts those that PostgreSQL does not hold whole.
type pgColumn struct {
	schema.Column
	cut     int // had more digits of a second
	emptied int // had empty arrays in an array
}

// warn says what was counted.
func (c *pgColumn) warn(table string) {
	if c.cut > 0 {
		fmt.Fprintf(safe.Stderr, "warning: %s: column %q: %d value(s) had more than the 6 digits of a second that PostgreSQL holds; the rest was cut off\n", table, c.Name, c.cut)
	}
	if c.emptied > 0 {
		fmt.Fprintf(safe.Stderr, "warning: %s: column %q: %d array(s) of nothing but empty arrays are empty arrays now; PostgreSQL has no other\n", table, c.Name, c.emptied)
	}
}

// value converts a portable-decoded canonical value (see
// internal/portable's doc) into the concrete Go type pgx's CopyFrom
// expects for the given neutral type.
func (c *pgColumn) value(v any, t schema.Type) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t.Kind {
	case schema.KindInt:
		return v.(int64), nil // pgx accepts int64 for any integer-family column via implicit assignment casting
	case schema.KindUint:
		n := v.(uint64)
		if t.Width > 32 {
			// A full 64-bit unsigned value (e.g. a UInt64 hash column)
			// can exceed math.MaxInt64, which int64 can't represent --
			// RenderPG maps this width to numeric(20,0), so hand it a
			// decimal text literal instead (same path as KindDecimal
			// below; pgx's binary COPY encodes a numeric destination
			// from a text string fine).
			return strconv.FormatUint(n, 10), nil
		}
		return int64(n), nil // fits any narrower integer-family column via implicit assignment casting
	case schema.KindFloat:
		return v.(float64), nil
	case schema.KindDecimal:
		s := v.(string)
		return s, nil // pgx/Postgres parse a text numeric literal via CopyFrom's binary encoder fine
	case schema.KindBytes:
		return []byte(v.(string)), nil // pgx takes no text for a bytea
	case schema.KindDate, schema.KindDateTime:
		switch v := v.(type) {
		case pgtype.InfinityModifier:
			return pgInfinity(v), nil
		case time.Time:
			if v.Nanosecond()%1000 != 0 {
				c.cut++
			}
		}
		return v, nil
	case schema.KindArray:
		return c.array(v.([]any), t)
	default:
		// String/UUID/INet/JSON/Bool all already decode to the exact Go
		// type pgx expects (string, bool).
		return v, nil
	}
}

var errRagged = errors.New("holds arrays of unequal length inside one array, such as [[1,2],[3]], and PostgreSQL has none")

// array converts an array, and arrays in it, into one list of elements
// with its dimensions, as PostgreSQL has them.
func (c *pgColumn) array(elems []any, t schema.Type) (any, error) {
	// Not nil: pgx would store NULL.
	out := pgtype.Array[any]{Elements: []any{}, Dims: []pgtype.ArrayDimension{}, Valid: true}
	level, inner := elems, t
	size := len(elems)
	for depth := t.Depth(); ; depth-- {
		out.Dims = append(out.Dims, pgtype.ArrayDimension{Length: int32(size), LowerBound: 1})
		if inner.Elem != nil {
			inner = *inner.Elem
		} else {
			inner = schema.Type{Kind: schema.KindString}
		}
		if depth <= 1 || len(level) == 0 {
			break
		}
		var next []any
		size = -1
		for _, e := range level {
			sub, _ := e.([]any)
			if size >= 0 && len(sub) != size {
				return nil, errRagged
			}
			size = len(sub)
			next = append(next, sub...)
		}
		level = next
	}
	if len(level) == 0 {
		if len(elems) > 0 {
			c.emptied++
		}
		out.Dims = out.Dims[:0]
		return out, nil
	}
	for _, e := range level {
		v, err := c.value(e, inner)
		if err != nil {
			return nil, err
		}
		out.Elements = append(out.Elements, v)
	}
	return out, nil
}
