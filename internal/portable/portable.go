// Package portable is the neutral binary row format cross-engine dumps
// use for data -- paired with internal/schema's IR for the DDL side. It
// deliberately isn't either engine's own wire format (ClickHouse Native
// or Postgres binary COPY): those are read-only-by-their-own-engine by
// design, which is exactly what a dump meant to be restorable into
// *either* engine can't depend on. What it is instead: a decode step
// cheap enough that the values it produces go straight into the
// destination's own bulk-insert API (pgx.CopyFrom / clickhouse-go
// batch.Append) with no SQL text anywhere on the data path -- that's
// what makes this close to native-format speed despite being neutral.
//
// Values are stored in a small set of canonical Go types per
// schema.Kind (int64 for any integer width, float64 for any float
// width, string for text/bytes/uuid/inet/json, bool, time.Time for
// date/datetime -- or pgtype.InfinityModifier --, []any for arrays, with
// nil for an element that is NULL) -- not whatever concrete type the
// source driver happened to scan. Each backend's LoadPortable converts
// these canonical values into whatever concrete Go type its own
// bulk-insert API needs for the actual destination column type (e.g. an
// int64 becomes int16 for a column rendered as Postgres "smallint").
package portable

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"io"
	"math"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// magic opens a .dbdata stream: these four bytes, the format version as
// a varint, and the dbdr version that wrote the file as a string. A
// stream from before versioning has no header and starts with a table
// marker (1) or the end marker (0), neither of which is the magic's
// first byte, so a reader tells the two apart from one byte.
var magic = [4]byte{'D', 'B', 'D', 'R'}

// Writer streams tables and their rows in the portable format.
type Writer struct {
	w          io.Writer
	headerDone bool
	version    int
	count      *countingWriter
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Bytes returns how many bytes have been written to the stream so far.
func (w *Writer) Bytes() int64 { return w.count.n }

// header writes the stream's header, once, before anything else.
func (w *Writer) header() error {
	if w.headerDone {
		return nil
	}
	w.headerDone = true
	if _, err := w.w.Write(magic[:]); err != nil {
		return err
	}
	if err := writeVarint(w.w, uint64(w.version)); err != nil {
		return err
	}
	return writeString(w.w, formatver.Writer)
}

func NewWriter(w io.Writer) *Writer {
	c := &countingWriter{w: w}
	return &Writer{w: c, count: c, version: formatver.Current}
}

// SetVersion sets the format version, before anything is written: that of
// the names WriteTable is given, and of the values.
func (w *Writer) SetVersion(v int) { w.version = v }

// ContinueWriter returns a Writer for a stream of this format version that
// already holds its header and whole tables.
func ContinueWriter(w io.Writer, version int) *Writer {
	pw := NewWriter(w)
	pw.headerDone, pw.version = true, version
	return pw
}

// WriteTable starts a new table section: name (a SectionName), then its
// column types. What a Reader would refuse is an error, and nothing of the
// table is written.
// Call WriteRow for each row, then EndTable when done with this table's
// rows. Call Close after the last table.
func (w *Writer) WriteTable(name string, columns []schema.Column) error {
	if err := checkTable(name, columns); err != nil {
		return err
	}
	if err := w.header(); err != nil {
		return err
	}
	if err := writeByte(w.w, 1); err != nil {
		return err
	}
	if err := writeString(w.w, name); err != nil {
		return err
	}
	if err := writeVarint(w.w, uint64(len(columns))); err != nil {
		return err
	}
	for _, c := range columns {
		if err := writeColumn(w.w, c); err != nil {
			return err
		}
	}
	return nil
}

// WriteRow writes one row of values, in the same order as the columns
// passed to WriteTable. A nil value encodes as SQL NULL.
func (w *Writer) WriteRow(columns []schema.Column, values []any) error {
	if len(values) != len(columns) {
		return fmt.Errorf("portable: %d values for %d columns", len(values), len(columns))
	}
	if err := writeByte(w.w, 1); err != nil {
		return err
	}
	for i, v := range values {
		v = indirect(v)
		if v == nil {
			if err := writeByte(w.w, 0); err != nil {
				return err
			}
			continue
		}
		if err := writeByte(w.w, 1); err != nil {
			return err
		}
		if err := encodeValue(w.w, w.version, columns[i].Type, v); err != nil {
			return fmt.Errorf("portable: encode column %d (%s): %w", i, columns[i].Name, err)
		}
	}
	return nil
}

// EndTable marks the end of the current table's rows.
func (w *Writer) EndTable() error {
	return writeByte(w.w, 0)
}

// Close marks the end of the whole stream (no more tables).
func (w *Writer) Close() error {
	if err := w.header(); err != nil {
		return err
	}
	return writeByte(w.w, 0)
}

// Reader reads back what Writer produced.
type Reader struct {
	r          *bufio.Reader
	headerDone bool
	version    int
	writer     string
}

// Header reads the stream's header, if it has one and it has not been
// read yet, and returns the format version (0 for a stream from before
// versioning) and the dbdr version that wrote it. It does not judge the
// version; NextTable does, and so can a caller that wants to check a
// file before anything is loaded.
func (r *Reader) header() (version int, writer string, err error) {
	if r.headerDone {
		return r.version, r.writer, nil
	}
	first, err := r.r.Peek(1)
	if err != nil {
		return 0, "", err
	}
	if first[0] != magic[0] {
		// A stream from before headers existed starts with its first
		// table marker (1) or, if it holds no table, the end marker (0).
		// Anything else is not a .dbdata stream of any age.
		if first[0] > 1 {
			return 0, "", fmt.Errorf("portable: not a .dbdata stream (it starts with %x)", first[0])
		}
		r.headerDone = true
		return 0, "", nil
	}
	var got [4]byte
	if _, err := io.ReadFull(r.r, got[:]); err != nil {
		return 0, "", err
	}
	if got != magic {
		return 0, "", fmt.Errorf("portable: not a .dbdata stream (it starts with % x)", got)
	}
	v, err := readVarint(r.r)
	if err != nil {
		return 0, "", err
	}
	if v > math.MaxInt32 {
		return 0, "", fmt.Errorf("portable: format version %d is not one dbdr ever wrote", v)
	}
	if r.writer, err = readName(r.r); err != nil {
		return 0, "", err
	}
	r.version = int(v)
	r.headerDone = true
	return r.version, r.writer, nil
}

func NewReader(r io.Reader) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, 1<<20)}
}

// NextTable returns the next table's name and column types, or ok=false
// once every table has been read (end of stream).
func (r *Reader) nextTable() (name string, columns []schema.Column, ok bool, err error) {
	if !r.headerDone {
		version, writer, err := r.header()
		if err != nil {
			return "", nil, false, err
		}
		if err := formatver.Check("the portable data", version, writer); err != nil {
			return "", nil, false, err
		}
	}
	marker, err := r.r.ReadByte()
	if err != nil {
		return "", nil, false, err
	}
	if marker == 0 {
		return "", nil, false, nil
	}
	name, err = readName(r.r)
	if err != nil {
		return "", nil, false, err
	}
	numCols, err := readVarint(r.r)
	if err != nil {
		return "", nil, false, err
	}
	for range numCols { // no room in advance: the file may not have them
		c, err := readColumn(r.r, 0)
		if err != nil {
			return "", nil, false, err
		}
		columns = append(columns, c)
	}
	return name, columns, true, nil
}

// NextRow returns the current table's next row of values, or ok=false
// once every row of the current table has been read.
func (r *Reader) nextRow(columns []schema.Column) (values []any, ok bool, err error) {
	marker, err := r.r.ReadByte()
	if err != nil {
		return nil, false, err
	}
	if marker == 0 {
		return nil, false, nil
	}
	values = make([]any, len(columns))
	for i, c := range columns {
		nullFlag, err := r.r.ReadByte()
		if err != nil {
			return nil, false, err
		}
		if nullFlag == 0 {
			continue
		}
		values[i], err = decodeValue(r.r, r.version, c.Type)
		if err != nil {
			return nil, false, fmt.Errorf("portable: decode column %d (%s): %w", i, c.Name, err)
		}
	}
	return values, true, nil
}

// SkipTable reads past the rest of the current table's rows without
// keeping them, for a load that leaves the table out.
func (r *Reader) skipTable(columns []schema.Column) error {
	for {
		_, ok, err := r.nextRow(columns)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}
}

// --- limits (bug 0037) ---

const (
	// maxName is the longest name, in bytes; that of a table counts as it
	// is written, with its schema and its escapes.
	maxName = 64 << 10
	// maxDepth is how deep arrays can be nested.
	maxDepth = 64
	// firstPiece is how much room is made for a value before any of it has
	// been read.
	firstPiece = 1 << 20
)

var errTooDeep = fmt.Errorf("portable: arrays are nested more than %d levels deep", maxDepth)

// checkTable refuses what a Reader would.
func checkTable(name string, columns []schema.Column) error {
	if len(name) > maxName {
		return fmt.Errorf("portable: the name of table %.40q... takes %d bytes, and a dump holds up to %d KiB", name, len(name), maxName>>10)
	}
	for _, c := range columns {
		if len(c.Name) > maxName {
			return fmt.Errorf("portable: table %.80q: the name of column %.40q... takes %d bytes, and a dump holds up to %d KiB", name, c.Name, len(c.Name), maxName>>10)
		}
		depth := 0
		for t := &c.Type; t.Elem != nil; t = t.Elem {
			if depth++; depth > maxDepth {
				return fmt.Errorf("table %.80q, column %.80q: %w", name, c.Name, errTooDeep)
			}
		}
	}
	return nil
}

// --- column-type framing ---

func writeColumn(w io.Writer, c schema.Column) error {
	if err := writeString(w, c.Name); err != nil {
		return err
	}
	if err := writeString(w, string(c.Type.Kind)); err != nil {
		return err
	}
	if err := writeVarint(w, uint64(c.Type.Width)); err != nil {
		return err
	}
	if err := writeVarint(w, uint64(c.Type.Precision)); err != nil {
		return err
	}
	if err := writeVarint(w, uint64(c.Type.Scale)); err != nil {
		return err
	}
	hasElem := byte(0)
	if c.Type.Elem != nil {
		hasElem = 1
	}
	if err := writeByte(w, hasElem); err != nil {
		return err
	}
	if hasElem == 1 {
		elemCol := schema.Column{Type: *c.Type.Elem, Nullable: c.Type.Elem.Nullable}
		if err := writeColumn(w, elemCol); err != nil {
			return err
		}
	}
	nullable := byte(0)
	if c.Nullable {
		nullable = 1
	}
	return writeByte(w, nullable)
}

// readColumn reads a column, or the elements of an array that is itself
// inside depth others.
func readColumn(r *bufio.Reader, depth int) (schema.Column, error) {
	if depth > maxDepth {
		return schema.Column{}, errTooDeep
	}
	name, err := readName(r)
	if err != nil {
		return schema.Column{}, err
	}
	kind, err := readName(r)
	if err != nil {
		return schema.Column{}, err
	}
	width, err := readVarint(r)
	if err != nil {
		return schema.Column{}, err
	}
	prec, err := readVarint(r)
	if err != nil {
		return schema.Column{}, err
	}
	scale, err := readVarint(r)
	if err != nil {
		return schema.Column{}, err
	}
	hasElem, err := r.ReadByte()
	if err != nil {
		return schema.Column{}, err
	}
	var elem *schema.Type
	if hasElem == 1 {
		elemCol, err := readColumn(r, depth+1)
		if err != nil {
			return schema.Column{}, err
		}
		elem = &elemCol.Type
		elem.Nullable = elemCol.Nullable
	}
	nullable, err := r.ReadByte()
	if err != nil {
		return schema.Column{}, err
	}
	return schema.Column{
		Name: name,
		Type: schema.Type{
			Kind:      schema.Kind(kind),
			Width:     int(width),
			Precision: int(prec),
			Scale:     int(scale),
			Elem:      elem,
		},
		Nullable: nullable == 1,
	}, nil
}

// --- primitives ---

func writeByte(w io.Writer, b byte) error {
	_, err := w.Write([]byte{b})
	return err
}

func writeVarint(w io.Writer, v uint64) error {
	var buf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(buf[:], v)
	_, err := w.Write(buf[:n])
	return err
}

func readVarint(r *bufio.Reader) (uint64, error) {
	return binary.ReadUvarint(r)
}

func writeString(w io.Writer, s string) error {
	if err := writeVarint(w, uint64(len(s))); err != nil {
		return err
	}
	_, err := io.WriteString(w, s)
	return err
}

func readString(r *bufio.Reader) (string, error) {
	n, err := readVarint(r)
	if err != nil {
		return "", err
	}
	return readBytes(r, n)
}

// readBytes reads n bytes. The file says what n is, so room is made for
// firstPiece at most, and then for as much again as has arrived.
func readBytes(r *bufio.Reader, n uint64) (string, error) {
	buf := make([]byte, min(n, firstPiece))
	for have := 0; ; {
		if _, err := io.ReadFull(r, buf[have:]); err != nil {
			return "", err
		}
		have = len(buf)
		left := n - uint64(have)
		if left == 0 {
			return string(buf), nil
		}
		more := int(min(left, uint64(have)))
		buf = slices.Grow(buf, more)[:have+more]
	}
}

// readName reads the name of a table, a column, a type or a dbdr.
func readName(r *bufio.Reader) (string, error) {
	n, err := readVarint(r)
	if err != nil {
		return "", err
	}
	if n > maxName {
		return "", fmt.Errorf("portable: a name of %d bytes, and none is longer than %d KiB: the file is damaged, or was not written by dbdr", n, maxName>>10)
	}
	return readBytes(r, n)
}

func writeInt64(w io.Writer, v int64) error {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(v))
	_, err := w.Write(buf[:])
	return err
}

func readInt64(r *bufio.Reader) (int64, error) {
	var buf [8]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return 0, err
	}
	return int64(binary.BigEndian.Uint64(buf[:])), nil
}

// --- value encoding ---

// errTooNarrow is a value that only a later format version than this
// dump's holds. The version was chosen by what the tables held then.
func errTooNarrow(version int, what string) error {
	return fmt.Errorf("format version %d, which this dump was begun with, does not hold %s; it was added to the table since. Run the dump again", version, what)
}

func encodeValue(w io.Writer, version int, t schema.Type, v any) error {
	switch t.Kind {
	case schema.KindInt, schema.KindUint:
		// Written as the raw 8-byte bit pattern either way -- toInt64's
		// int64(rv.Uint()) cast on the encode side and decodeValue's
		// uint64(n) cast below are exact inverses, so a uint64 above
		// math.MaxInt64 (e.g. a 64-bit hash) round-trips losslessly
		// despite the intermediate value being negative as an int64.
		n, err := toInt64(v)
		if err != nil {
			return err
		}
		return writeInt64(w, n)

	case schema.KindFloat:
		f, err := toFloat64(v)
		if err != nil {
			return err
		}
		return writeInt64(w, int64(math.Float64bits(f)))

	case schema.KindBool:
		b, ok := v.(bool)
		if !ok {
			return fmt.Errorf("expected bool, got %T", v)
		}
		if b {
			return writeByte(w, 1)
		}
		return writeByte(w, 0)

	case schema.KindDate:
		// A date is a calendar date, not an instant: stored as midnight
		// UTC of the date as the source saw it (bug 0005).
		v, err := toDate(v)
		if err != nil {
			return err
		}
		return encodeMoment(w, version, v)

	case schema.KindDateTime:
		return encodeMoment(w, version, v)

	case schema.KindString, schema.KindBytes, schema.KindUUID, schema.KindINet, schema.KindJSON, schema.KindDecimal:
		if ip, ok := v.(net.IP); ok && t.Width == 128 {
			// A mapped address, which net.IP prints as an IPv4 one.
			if a, ok := netip.AddrFromSlice(ip.To16()); ok {
				v = a
			}
		}
		s, err := toStringValue(v)
		if err != nil {
			return err
		}
		return writeString(w, s)

	case schema.KindArray:
		return encodeArray(w, version, t, v)

	default:
		return fmt.Errorf("unhandled kind %q", t.Kind)
	}
}

func decodeValue(r *bufio.Reader, version int, t schema.Type) (any, error) {
	switch t.Kind {
	case schema.KindInt:
		return readInt64(r)

	case schema.KindUint:
		// See encodeValue: reinterpret the same bit pattern as unsigned,
		// since a plain int64 can't hold a uint64 above math.MaxInt64
		// (e.g. a UInt64 hash column) without going negative.
		n, err := readInt64(r)
		if err != nil {
			return nil, err
		}
		return uint64(n), nil

	case schema.KindFloat:
		bits, err := readInt64(r)
		if err != nil {
			return nil, err
		}
		return math.Float64frombits(uint64(bits)), nil

	case schema.KindBool:
		b, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		return b == 1, nil

	case schema.KindDate, schema.KindDateTime:
		v, err := decodeMoment(r, version)
		if d, ok := v.(time.Time); ok && t.Kind == schema.KindDate {
			v = unwrapDate(d)
		}
		return v, err

	case schema.KindString, schema.KindBytes, schema.KindUUID, schema.KindINet, schema.KindJSON, schema.KindDecimal:
		return readString(r)

	case schema.KindArray:
		return decodeArray(r, version, t)

	default:
		return nil, fmt.Errorf("unhandled kind %q", t.Kind)
	}
}

// The first of the seconds that stand for infinity and -infinity, which
// PostgreSQL has as a date and as a timestamp. No date is as far away.
const (
	infinitySeconds         = math.MaxInt64
	negativeInfinitySeconds = math.MinInt64
)

// encodeMoment writes a date or time: from formatver.WideValues on as
// seconds and nanoseconds, before that as nanoseconds, which hold 1677 to
// 2262.
func encodeMoment(w io.Writer, version int, v any) error {
	var secs int64
	var nanos uint32
	switch v := v.(type) {
	case time.Time:
		if version < formatver.WideValues {
			// UnixNano wraps around and does not say so (bug 0027).
			n := v.UnixNano()
			if !unixNanoToTime(n).Equal(v) {
				return errTooNarrow(version, v.UTC().Format("2006-01-02 15:04:05"))
			}
			return writeInt64(w, n)
		}
		secs, nanos = v.Unix(), uint32(v.Nanosecond())
	case pgtype.InfinityModifier:
		if version < formatver.WideValues {
			return errTooNarrow(version, v.String())
		}
		secs = infinitySeconds
		if v == pgtype.NegativeInfinity {
			secs = negativeInfinitySeconds
		}
	default:
		return fmt.Errorf("expected time.Time, got %T", v)
	}
	if err := writeInt64(w, secs); err != nil {
		return err
	}
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], nanos)
	_, err := w.Write(buf[:])
	return err
}

func decodeMoment(r *bufio.Reader, version int) (any, error) {
	secs, err := readInt64(r)
	if err != nil {
		return nil, err
	}
	if version < formatver.WideValues {
		return unixNanoToTime(secs), nil
	}
	var buf [4]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return nil, err
	}
	switch secs {
	case infinitySeconds:
		return pgtype.Infinity, nil
	case negativeInfinitySeconds:
		return pgtype.NegativeInfinity, nil
	}
	return time.Unix(secs, int64(binary.BigEndian.Uint32(buf[:]))).UTC(), nil
}

// unwrapDate returns the date that an older dbdr meant with d. It counted
// nanoseconds in 64 bits, so a date before 1677 or after 2262 was written
// 2^64 of them off, or a multiple of that: 9999-12-31 as 1816-03-29
// 05:56:08.066 (bug 0027). A date has no fraction of a second, those have,
// and in the range of a date only one such step ends at midnight. A time
// that was written so cannot be told from a right one.
func unwrapDate(d time.Time) time.Time {
	if d.Nanosecond() == 0 {
		return d
	}
	const wrapSeconds, wrapNanos, latest = 18446744073, 709551616, 11000 // steps to 5874897-12-31
	for k := int64(1); k <= latest; k++ {
		for _, n := range []int64{k, -k} {
			t := time.Unix(d.Unix()+n*wrapSeconds, int64(d.Nanosecond())+n*wrapNanos).UTC()
			if t.Nanosecond() == 0 && t.Unix()%86400 == 0 {
				return t
			}
		}
	}
	return d
}

func encodeArray(w io.Writer, version int, t schema.Type, v any) error {
	elemType := schema.Type{Kind: schema.KindString}
	if t.Elem != nil {
		elemType = *t.Elem
	}
	elems, err := toAnySlice(v)
	if err != nil {
		return err
	}
	if err := writeVarint(w, uint64(len(elems))); err != nil {
		return err
	}
	for _, e := range elems {
		e = indirect(e)
		if version >= formatver.WideValues {
			mark := byte(1)
			if e == nil {
				mark = 0
			}
			if err := writeByte(w, mark); err != nil {
				return err
			}
		} else if e == nil {
			return errTooNarrow(version, "a NULL inside an array")
		}
		if e == nil {
			continue
		}
		if err := encodeValue(w, version, elemType, e); err != nil {
			return err
		}
	}
	return nil
}

func decodeArray(r *bufio.Reader, version int, t schema.Type) (any, error) {
	elemType := schema.Type{Kind: schema.KindString}
	if t.Elem != nil {
		elemType = *t.Elem
	}
	n, err := readVarint(r)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, min(n, 1024)) // the file says what n is
	for range n {
		if version >= formatver.WideValues {
			if mark, err := r.ReadByte(); err != nil {
				return nil, err
			} else if mark == 0 {
				out = append(out, nil)
				continue
			}
		}
		v, err := decodeValue(r, version, elemType)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// The exported Reader methods mark whatever goes wrong as an unreadable
// archive: a stream that ends early, is not a .dbdata stream, or does
// not decode. That is what tells a damaged file from a failed server in
// dbdr's exit status.

func unreadable(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = fmt.Errorf("the file ends too early, it is cut short or damaged: %w", io.ErrUnexpectedEOF)
	}
	return exitcode.Wrap(exitcode.Archive, err)
}

// Header reads the stream's header: the format version and the dbdr
// that wrote it. A stream from before headers existed reports version 0,
// and an empty one io.EOF.
func (r *Reader) Header() (version int, writer string, err error) {
	if _, err := r.r.Peek(1); err != nil && !r.headerDone {
		return 0, "", exitcode.Wrap(exitcode.Archive, err)
	}
	version, writer, err = r.header()
	return version, writer, unreadable(err)
}

// NextTable reads the next table section's name and columns. ok is
// false at the end of the stream.
func (r *Reader) NextTable() (name string, columns []schema.Column, ok bool, err error) {
	name, columns, ok, err = r.nextTable()
	return name, columns, ok, unreadable(err)
}

// NextRow reads the current table's next row. ok is false at the end of
// the table.
func (r *Reader) NextRow(columns []schema.Column) (values []any, ok bool, err error) {
	values, ok, err = r.nextRow(columns)
	return values, ok, unreadable(err)
}

// SkipTable reads past the rest of the current table's rows.
func (r *Reader) SkipTable(columns []schema.Column) error {
	return unreadable(r.skipTable(columns))
}
