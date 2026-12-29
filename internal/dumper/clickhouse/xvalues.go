package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// How values go into and come out of a portable dump (bugs 0027, 0028).

// portableColumns takes out of each table's columns those that hold no
// data, and says so.
func portableColumns(tables []*entity, byTable map[string][]chColumn) map[string][]chColumn {
	out := make(map[string][]chColumn, len(tables))
	for _, e := range tables {
		for _, c := range byTable[e.Name] {
			switch c.Kind {
			case "ALIAS", "EPHEMERAL":
				fmt.Fprintf(safe.Stderr, "%s.%s.%s: %s column, holds no data, left out\n", e.Database, e.Name, c.Name, c.Kind)
				continue
			case "MATERIALIZED":
				// Its expression is not a default and is not carried as one.
				fmt.Fprintf(safe.Stderr, "%s.%s.%s: MATERIALIZED column, carried as plain values\n", e.Database, e.Name, c.Name)
				c.DefaultExpr = ""
			}
			out[e.Name] = append(out[e.Name], c)
		}
	}
	return out
}

// mapArray applies expr, a function of the SQL expression x, to x, or to
// each element of it if t is an array, however deep.
func mapArray(x string, t schema.Type, expr func(x string) string) string {
	if t.Kind != schema.KindArray || t.Elem == nil {
		return expr(x)
	}
	return "arrayMap(x -> " + mapArray("x", *t.Elem, expr) + ", " + x + ")"
}

// ticks is the exact time since 1970 of a DateTime64 with this precision:
// microseconds, or for 7 and 8 digits seconds as a decimal. The driver
// has no time.Time of it outside 1677 to 2262. With 9 digits the server
// has none either, and "" leaves the value to the driver.
func ticks(precision int, x string) string {
	switch {
	case precision <= 6:
		return "toUnixTimestamp64Micro(" + x + ")"
	case precision < 9:
		return fmt.Sprintf("toDecimal128(%s, %d)", x, precision)
	}
	return ""
}

func isTicks(t schema.Type) bool {
	in := t.Innermost()
	return in.Kind == schema.KindDateTime && in.Width == 64 && in.Precision < 9
}

// portableSelect is the select list of a portable dump of a table with
// these columns. Types without a neutral equivalent are read as the
// server's own text.
func portableSelect(columns []chColumn) string {
	out := make([]string, len(columns))
	for i, c := range columns {
		name := quoteIdent(c.Name)
		t, _, ok := schema.ParseCHType(c.Type)
		switch {
		case !ok:
			out[i] = "toString(" + name + ")"
		case isTicks(t):
			out[i] = mapArray(name, t, func(x string) string { return ticks(t.Innermost().Precision, x) })
		default:
			out[i] = name
		}
	}
	return strings.Join(out, ", ")
}

// fromTicks turns the values portableSelect has read as ticks into times.
func fromTicks(v any) any {
	switch v := v.(type) {
	case int64:
		return time.UnixMicro(v).UTC()
	case decimal.Decimal:
		secs, nanos := new(big.Int).DivMod(v.Shift(9).BigInt(), big.NewInt(1e9), new(big.Int))
		return time.Unix(secs.Int64(), nanos.Int64()).UTC()
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer:
		if rv.IsNil() {
			return nil
		}
		return fromTicks(rv.Elem().Interface())
	case reflect.Slice:
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = fromTicks(rv.Index(i).Interface())
		}
		return out
	}
	return v
}

// tooWide is the condition that a row, or if there is none any row, has a
// value that needs formatver.WideValues; "" if the column cannot have one.
func tooWide(c chColumn) string {
	t, _, ok := schema.ParseCHType(c.Type)
	if !ok {
		return ""
	}
	name := quoteIdent(c.Name)
	in := t.Innermost()
	number, low, high := "", "", "" // of a date or time
	switch {
	case in.Kind == schema.KindDate && in.Width == 32:
		number, low, high = "toInt32(%s)", "-106751", "106751"
	case isTicks(t) && in.Precision <= 6:
		number, low, high = ticks(in.Precision, "%s"), "-9223372036000000", "9223372036000000"
	case isTicks(t):
		number, low, high = ticks(in.Precision, "%s"), "-9223372036", "9223372036"
	}
	outside := func(a, b string) string {
		return fmt.Sprintf("%s < %s OR %s > %s", fmt.Sprintf(number, a), low, fmt.Sprintf(number, b), high)
	}
	if t.Kind != schema.KindArray {
		if number == "" {
			return ""
		}
		return fmt.Sprintf("ifNull(%s, 0)", outside("min("+name+")", "max("+name+")"))
	}
	var cond string
	switch {
	case number != "":
		cond = fmt.Sprintf("ifNull(%s, 1)", outside("x", "x")) // 1 for NULL
	case in.Nullable:
		cond = "isNull(x)"
	default:
		return ""
	}
	return fmt.Sprintf("max(arrayExists(x -> %s, arrayFlatten(%s)))", cond, name)
}

// tableFacts is what a table's rows say about how to dump them.
type tableFacts struct {
	rows uint64
	wide bool // a value needs formatver.WideValues
}

// portableFacts looks through the rows of tables, before anything is
// written. It returns the format version the dump needs, and the facts,
// nil for a table it did not have to read: a schema alone needs only
// those with a type that may need a later version.
func (d *Dumper) portableFacts(ctx context.Context, cfg *config.Config, tables []*entity, byTable map[string][]chColumn, schemaTables []schema.Table) (int, []*tableFacts, error) {
	facts := make([]*tableFacts, len(tables))
	version := portable.VersionFor(schemaTables)
	for i, e := range tables {
		var conds []string
		for _, c := range byTable[e.Name] {
			if cond := tooWide(c); cond != "" {
				conds = append(conds, "("+cond+")")
			}
		}
		if cfg.SchemaOnly && len(conds) == 0 || !cfg.SchemaOnly && cfg.Resume.Finished(cfg.Database, e.Name) != nil {
			continue
		}
		key := cfg.Database + "/" + e.Name
		f := d.facts[key]
		if f == nil {
			f = &tableFacts{}
			var wide uint8
			query := fmt.Sprintf("SELECT count(), toUInt8(%s) FROM %s.%s", strings.Join(append(conds, "0"), " OR "), quoteIdent(e.Database), quoteIdent(e.Name))
			if err := d.conn.QueryRow(ctx, query).Scan(&f.rows, &wide); err != nil {
				return 0, nil, fmt.Errorf("clickhouse: count rows for %s: %w", e.Name, err)
			}
			f.wide = wide != 0
			if d.facts == nil {
				d.facts = map[string]*tableFacts{}
			}
			d.facts[key] = f
		}
		facts[i] = f
		if f.wide {
			version = formatver.WideValues
		}
	}
	return version, facts, nil
}

// columnType is the type a column of a portable file gets. fromPG says
// that the dump is of PostgreSQL. A file by an older dbdr does not say
// what the source could hold, but there it is always the same; and a time
// without a time zone is to be shown as it was, whatever the server's.
func columnType(t schema.Type, fromPG bool) string {
	switch {
	case t.Kind == schema.KindArray && t.Elem != nil:
		elem := columnType(*t.Elem, fromPG)
		if t.Elem.Nullable {
			elem = "Nullable(" + elem + ")"
		}
		return "Array(" + elem + ")"
	case fromPG && t.Kind == schema.KindDate && t.Width == 0:
		return "Date32"
	case fromPG && t.Kind == schema.KindDateTime && t.Width != 32:
		p := t.Precision
		if t.Width == 0 {
			p = 6
		}
		return fmt.Sprintf("DateTime64(%d, 'UTC')", p)
	}
	return t.RenderCH()
}

// What a time.Time can be for the driver to send it as a DateTime64: it
// counts nanoseconds in 64 bits, whatever the precision.
var (
	driverMin = time.Unix(0, -1<<63).UTC()
	driverMax = time.Unix(0, 1<<63-1).UTC()
)

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// span is the first and the last day of a type.
type span struct{ first, last time.Time }

func (s span) has(t time.Time) bool {
	return !t.Before(s.first) && t.Before(s.last.AddDate(0, 0, 1))
}

// The days that Date32 and DateTime64 have had in one version or another.
var knownSpans = []span{
	{day(0, 1, 1), day(9999, 12, 31)},
	{day(1900, 1, 1), day(2299, 12, 31)},
	{day(1925, 1, 1), day(2283, 11, 11)},
}

// readSpan asks the server for the days its Date32 and DateTime64 have:
// it changes a day it does not have into another one, without an error.
func (d *Dumper) readSpan(ctx context.Context) span {
	if d.span == nil {
		d.span = &knownSpans[len(knownSpans)-1]
		for i, s := range knownSpans {
			if d.hasDay(ctx, s.first) && d.hasDay(ctx, s.last) {
				d.span = &knownSpans[i]
				break
			}
		}
	}
	return *d.span
}

func (d *Dumper) hasDay(ctx context.Context, t time.Time) bool {
	want := t.Format(time.DateOnly)
	var date, moment string
	query := fmt.Sprintf("SELECT ifNull(toString(toDate32OrNull('%s')), ''), toString(fromUnixTimestamp64Micro(toInt64(%d), 'UTC'))", want, t.UnixMicro())
	err := d.conn.QueryRow(ctx, query).Scan(&date, &moment)
	return err == nil && date == want && strings.HasPrefix(moment, want)
}

// chColumnLoad converts the values of one column of a portable file for
// a load, by the type the destination's column has, which may have been
// made by hand. The driver cuts and wraps a date or time that does not
// fit, and says nothing.
type chColumnLoad struct {
	schema.Column
	table string // `db`.`t`, for messages
	typ   string // at the destination
	dest  schema.Type
	span  span // of Date32 and DateTime64
	// fromPG says that the file is known to be from PostgreSQL.
	fromPG bool

	cut     int // had more digits of a second than the column
	emptied int // were NULL, in an array column
}

func newColumnLoad(c schema.Column, table, typ string, s span, fromPG bool) *chColumnLoad {
	dest, _, _ := schema.ParseCHType(typ)
	return &chColumnLoad{Column: c, table: table, typ: typ, dest: dest, span: s, fromPG: fromPG}
}

// warn says what was counted.
func (c *chColumnLoad) warn() {
	if c.cut > 0 {
		fmt.Fprintf(safe.Stderr, "warning: %s: column %q: %d value(s) had a fraction of a second that %s does not hold; it was cut off\n", c.table, c.Name, c.cut, c.typ)
	}
	if c.emptied > 0 {
		fmt.Fprintf(safe.Stderr, "warning: %s: column %q: %d row(s) had NULL, which ClickHouse does not have for an array; they have an empty array now\n", c.table, c.Name, c.emptied)
	}
}

// row converts the column's value in one row.
func (c *chColumnLoad) row(v any) (any, error) {
	if c.Type.Kind == schema.KindArray && c.dest.Kind != "" && c.dest.Depth() != c.Type.Depth() {
		return nil, fmt.Errorf("holds %s, and the column is %s. Create it as %s", columnType(c.Type, c.fromPG), c.typ, columnType(c.Type, c.fromPG))
	}
	if v == nil && c.Type.Kind == schema.KindArray {
		c.emptied++
		v = []any{}
	}
	return c.value(v, c.Type, c.dest)
}

// value converts a portable-decoded canonical value (see
// internal/portable's doc) into the concrete Go type clickhouse-go's
// batch.Append expects for the given neutral type.
func (c *chColumnLoad) value(v any, t, dest schema.Type) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t.Kind {
	case schema.KindInt:
		n := v.(int64)
		switch {
		case t.Width <= 8:
			return int8(n), nil
		case t.Width <= 16:
			return int16(n), nil
		case t.Width <= 32:
			return int32(n), nil
		default:
			return n, nil
		}
	case schema.KindUint:
		n := v.(uint64)
		switch {
		case t.Width <= 8:
			return uint8(n), nil
		case t.Width <= 16:
			return uint16(n), nil
		case t.Width <= 32:
			return uint32(n), nil
		default:
			return n, nil
		}
	case schema.KindFloat:
		f := v.(float64)
		if t.Width <= 32 {
			return float32(f), nil
		}
		return f, nil
	case schema.KindDecimal:
		s := v.(string)
		if dest.Kind == schema.KindString {
			return s, nil
		}
		dec, err := decimal.NewFromString(s)
		if err != nil {
			return nil, err
		}
		return dec, nil
	case schema.KindDate, schema.KindDateTime:
		return c.moment(v, t, dest)
	case schema.KindArray:
		return c.array(v.([]any), t, dest)
	default:
		// String/Bytes/UUID/INet/JSON/Bool all already decode to the
		// exact Go type clickhouse-go expects (string, bool).
		return v, nil
	}
}

var timeType = reflect.TypeFor[time.Time]()

// goType is the type of what value returns.
func goType(t, dest schema.Type) reflect.Type {
	switch t.Kind {
	case schema.KindInt:
		return map[string]reflect.Type{"Int8": reflect.TypeFor[int8](), "Int16": reflect.TypeFor[int16](), "Int32": reflect.TypeFor[int32](), "Int64": reflect.TypeFor[int64]()}[t.RenderCH()]
	case schema.KindUint:
		return map[string]reflect.Type{"UInt8": reflect.TypeFor[uint8](), "UInt16": reflect.TypeFor[uint16](), "UInt32": reflect.TypeFor[uint32](), "UInt64": reflect.TypeFor[uint64]()}[t.RenderCH()]
	case schema.KindFloat:
		if t.Width <= 32 {
			return reflect.TypeFor[float32]()
		}
		return reflect.TypeFor[float64]()
	case schema.KindBool:
		return reflect.TypeFor[bool]()
	case schema.KindDecimal:
		if dest.Kind != schema.KindString {
			return reflect.TypeFor[decimal.Decimal]()
		}
	case schema.KindDate, schema.KindDateTime:
		if dest.Kind != schema.KindString {
			return timeType
		}
	case schema.KindArray:
		elem, destElem := elemTypes(t, dest)
		et := goType(elem, destElem)
		if destElem.Nullable {
			et = reflect.PointerTo(et)
		}
		return reflect.SliceOf(et)
	}
	return reflect.TypeFor[string]()
}

func elemTypes(t, dest schema.Type) (elem, destElem schema.Type) {
	elem = schema.Type{Kind: schema.KindString}
	if t.Elem != nil {
		elem = *t.Elem
	}
	if dest.Elem != nil {
		destElem = *dest.Elem
	}
	return elem, destElem
}

// array builds the slice from the column's type, not from an element:
// there may be none.
func (c *chColumnLoad) array(elems []any, t, dest schema.Type) (any, error) {
	elem, destElem := elemTypes(t, dest)
	out := reflect.MakeSlice(goType(t, dest), len(elems), len(elems))
	for i, e := range elems {
		v, err := c.value(e, elem, destElem)
		switch {
		case err != nil:
			return nil, err
		case v == nil && !destElem.Nullable:
			return nil, fmt.Errorf("holds an array with a NULL in it, and the column is %s. Create it as %s", c.typ, c.retype("Nullable("+innerType(c.typ)+")"))
		case v == nil:
		case destElem.Nullable:
			p := reflect.New(out.Type().Elem().Elem())
			p.Elem().Set(reflect.ValueOf(v))
			out.Index(i).Set(p)
		default:
			out.Index(i).Set(reflect.ValueOf(v))
		}
	}
	return out.Interface(), nil
}

// moment checks that the destination holds a date or time.
func (c *chColumnLoad) moment(v any, t, dest schema.Type) (any, error) {
	if dest.Kind == schema.KindString {
		return momentText(v, t), nil
	}
	tm, ok := v.(time.Time)
	if !ok { // infinity
		return nil, c.doesNotHold(v, t, "String")
	}
	var fits bool
	whole := t.Kind == schema.KindDate || day(tm.Date()).Equal(tm) // no time of day is lost
	switch {
	case dest.Kind == schema.KindDate && dest.Width == 16:
		fits = span{day(1970, 1, 1), day(2149, 6, 6)}.has(tm) && whole
	case dest.Kind == schema.KindDate:
		fits = c.span.has(tm) && whole
	case dest.Kind == schema.KindDateTime && dest.Width == 32:
		fits = tm.Unix() >= 0 && tm.Unix() < 1<<32
	case dest.Kind == schema.KindDateTime:
		fits = c.span.has(tm) && !tm.Before(driverMin) && !tm.After(driverMax)
	default:
		return v, nil // not a date's type; the driver says so
	}
	if !fits {
		wider := "String"
		switch {
		case t.Kind == schema.KindDate && c.span.has(tm):
			wider = "Date32"
		case t.Kind == schema.KindDateTime && c.span.has(tm) && !tm.Before(driverMin) && !tm.After(driverMax):
			wider = c.widest(t)
		}
		return nil, c.doesNotHold(v, t, wider)
	}
	if dest.Kind == schema.KindDateTime && tm.Nanosecond()%pow10(9-dest.Precision) != 0 {
		if t.Width == 0 && !c.fromPG && dest.Width == 32 {
			// The file is by an older dbdr, which did not say that the
			// source was a DateTime64, so the column became a DateTime.
			return nil, c.doesNotHold(v, t, c.widest(t))
		}
		c.cut++
	}
	if tm.IsZero() {
		// The driver takes 0001-01-01, the zero value of a time.Time, for
		// a missing one and stores 1970-01-01.
		return tm.Add(1), nil
	}
	return v, nil
}

func pow10(n int) int {
	p := 1
	for ; n > 0; n-- {
		p *= 10
	}
	return p
}

// widest is the DateTime64 that holds every value of a column of type t
// that the driver can send.
func (c *chColumnLoad) widest(t schema.Type) string {
	switch {
	case t.Width == 64:
		return fmt.Sprintf("DateTime64(%d)", t.Precision)
	case t.Width == 0 && !c.fromPG:
		return "DateTime64(9)"
	}
	return "DateTime64(6)"
}

// innerType is the type inside the arrays and wrappers of typ.
func innerType(typ string) string {
	for _, w := range []string{"Array(", "Nullable(", "LowCardinality("} {
		if in, ok := strings.CutPrefix(typ, w); ok {
			return innerType(strings.TrimSuffix(in, ")"))
		}
	}
	return typ
}

// retype is the destination's type with another one inside.
func (c *chColumnLoad) retype(inner string) string {
	in := innerType(c.typ)
	if strings.HasPrefix(inner, "Nullable(") && strings.Contains(c.typ, "Nullable("+in+")") {
		in = "Nullable(" + in + ")"
	}
	return strings.Replace(c.typ, in, inner, 1)
}

// doesNotHold is the error for a date or time that would be changed, with
// the type that holds it.
func (c *chColumnLoad) doesNotHold(v any, t schema.Type, wider string) error {
	return fmt.Errorf("holds %s, which cannot be loaded as %s. Restore with --schema alone into a new database, run ALTER TABLE %s MODIFY COLUMN %s %s there, and restore with --data alone. (A column of the sorting key cannot be altered; create its table by hand.)",
		momentText(v, t), c.typ, c.table, quoteIdent(c.Name), c.retype(wider))
}

// momentText writes a date or time as PostgreSQL does.
func momentText(v any, t schema.Type) string {
	tm, ok := v.(time.Time)
	if !ok {
		if i, ok := v.(pgtype.InfinityModifier); ok {
			return i.String()
		}
		return fmt.Sprint(v)
	}
	y, m, d := tm.Date()
	era := ""
	if y < 1 {
		y, era = 1-y, " BC"
	}
	s := fmt.Sprintf("%04d-%02d-%02d", y, m, d)
	if t.Kind == schema.KindDateTime {
		s += tm.Format(" 15:04:05.999999999")
	}
	return s + era
}

// columnLoads pairs the columns of a file with those of the destination,
// whose types the batch has from the server.
func (d *Dumper) columnLoads(ctx context.Context, t schema.Table, table string, batch driver.Batch) ([]*chColumnLoad, error) {
	s := d.readSpan(ctx)
	dest := batch.Columns()
	if len(dest) != len(t.Columns) {
		return nil, errors.New("the server did not say what types the columns have")
	}
	out := make([]*chColumnLoad, len(t.Columns))
	for i, c := range t.Columns {
		out[i] = newColumnLoad(c, table, string(dest[i].Type()), s, t.Schema != "")
	}
	return out, nil
}
