package portable

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

func TestRoundTrip(t *testing.T) {
	columns := []schema.Column{
		{Name: "id", Type: schema.Type{Kind: schema.KindUint, Width: 64}},
		{Name: "name", Type: schema.Type{Kind: schema.KindString}},
		{Name: "price", Type: schema.Type{Kind: schema.KindFloat, Width: 64}},
		{Name: "tags", Type: schema.Type{Kind: schema.KindArray, Elem: &schema.Type{Kind: schema.KindString}}},
		{Name: "active", Type: schema.Type{Kind: schema.KindBool}},
		{Name: "created", Type: schema.Type{Kind: schema.KindDateTime}},
		{Name: "note", Type: schema.Type{Kind: schema.KindString}, Nullable: true},
	}

	now := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	const bigUint64 = uint64(18446744073709551615) // math.MaxUint64, well above math.MaxInt64
	rows := [][]any{
		{uint64(1), "Foo", 9.99, []any{"red", "blue"}, true, now, "hello"},
		{uint64(2), "Bar", 19.5, []any{}, false, now, nil},
		{bigUint64, "Baz", 0.0, []any{}, false, now, nil},
	}

	var buf bytes.Buffer
	w := NewWriter(&buf)
	if err := w.WriteTable("widgets", columns); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if err := w.WriteRow(columns, row); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.EndTable(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	r := NewReader(&buf)
	name, gotCols, ok, err := r.NextTable()
	if err != nil || !ok {
		t.Fatalf("NextTable: ok=%v err=%v", ok, err)
	}
	if name != "widgets" || len(gotCols) != len(columns) {
		t.Fatalf("got table %q with %d columns, want widgets/%d", name, len(gotCols), len(columns))
	}

	var gotRows [][]any
	for {
		vals, ok, err := r.NextRow(gotCols)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		gotRows = append(gotRows, vals)
	}
	if len(gotRows) != 3 {
		t.Fatalf("got %d rows, want 3", len(gotRows))
	}

	row0 := gotRows[0]
	if row0[0].(uint64) != 1 {
		t.Errorf("row0 id = %v, want 1", row0[0])
	}
	if row0[1].(string) != "Foo" {
		t.Errorf("row0 name = %v, want Foo", row0[1])
	}
	if row0[2].(float64) != 9.99 {
		t.Errorf("row0 price = %v, want 9.99", row0[2])
	}
	tags := row0[3].([]any)
	if len(tags) != 2 || tags[0] != "red" || tags[1] != "blue" {
		t.Errorf("row0 tags = %v, want [red blue]", tags)
	}
	if row0[4].(bool) != true {
		t.Errorf("row0 active = %v, want true", row0[4])
	}
	if !row0[5].(time.Time).Equal(now) {
		t.Errorf("row0 created = %v, want %v", row0[5], now)
	}
	if row0[6].(string) != "hello" {
		t.Errorf("row0 note = %v, want hello", row0[6])
	}

	row1 := gotRows[1]
	if row1[6] != nil {
		t.Errorf("row1 note = %v, want nil", row1[6])
	}
	tags1 := row1[3].([]any)
	if len(tags1) != 0 {
		t.Errorf("row1 tags = %v, want empty", tags1)
	}

	row2 := gotRows[2]
	if row2[0].(uint64) != bigUint64 {
		t.Errorf("row2 id = %v, want %v (a uint64 above math.MaxInt64 must round-trip losslessly)", row2[0], bigUint64)
	}

	// End of stream.
	_, _, ok, err = r.NextTable()
	if err != nil || ok {
		t.Fatalf("expected end of stream, got ok=%v err=%v", ok, err)
	}
}

// Issue #33: a .dbdata stream says which format version it is.
func TestHeader_WrittenAndRead(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	cols := []schema.Column{{Name: "id", Type: schema.Type{Kind: schema.KindInt}}}
	if err := w.WriteTable("t", cols); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRow(cols, []any{int64(7)}); err != nil {
		t.Fatal(err)
	}
	_ = w.EndTable()
	_ = w.Close()
	if !bytes.HasPrefix(buf.Bytes(), []byte("DBDR")) {
		t.Fatalf("stream does not start with the magic: % x", buf.Bytes()[:8])
	}

	r := NewReader(bytes.NewReader(buf.Bytes()))
	v, writer, err := r.Header()
	if err != nil || v != formatver.Current || writer != formatver.Writer {
		t.Fatalf("Header() = %d, %q, %v", v, writer, err)
	}
	name, _, ok, err := r.NextTable()
	if err != nil || !ok || name != "t" {
		t.Fatalf("NextTable() = %q, %v, %v", name, ok, err)
	}
}

// A stream from before versioning has no header and must still be read.
func TestHeader_UnversionedStreamStillReads(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.headerDone = true // write the stream the way dbdr did before versioning
	cols := []schema.Column{{Name: "id", Type: schema.Type{Kind: schema.KindInt}}}
	_ = w.WriteTable("old", cols)
	_ = w.WriteRow(cols, []any{int64(1)})
	_ = w.EndTable()
	_ = w.Close()

	r := NewReader(bytes.NewReader(buf.Bytes()))
	if v, _, err := r.Header(); err != nil || v != 0 {
		t.Fatalf("Header() = %d, %v; want version 0", v, err)
	}
	name, _, ok, err := r.NextTable()
	if err != nil || !ok || name != "old" {
		t.Fatalf("NextTable() = %q, %v, %v", name, ok, err)
	}
	// An empty unversioned stream is just the end marker.
	r = NewReader(bytes.NewReader([]byte{0}))
	if _, _, ok, err := r.NextTable(); ok || err != nil {
		t.Fatalf("empty stream: ok=%v err=%v", ok, err)
	}
}

func TestHeader_NewerVersionIsRefused(t *testing.T) {
	stream := append([]byte("DBDR"), 99, 2, 'v', '9', 0)
	r := NewReader(bytes.NewReader(stream))
	_, _, _, err := r.NextTable()
	if err == nil || !strings.Contains(err.Error(), "format version 99") {
		t.Fatalf("got %v, want a refusal naming version 99", err)
	}
}

func TestSkipTable(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	cols := []schema.Column{{Name: "id", Type: schema.Type{Kind: schema.KindInt}}}
	for _, name := range []string{"skipped", "kept"} {
		_ = w.WriteTable(name, cols)
		_ = w.WriteRow(cols, []any{int64(1)})
		_ = w.WriteRow(cols, []any{nil})
		_ = w.EndTable()
	}
	_ = w.Close()

	r := NewReader(bytes.NewReader(buf.Bytes()))
	if _, c, _, err := r.NextTable(); err != nil || r.SkipTable(c) != nil {
		t.Fatalf("skip: %v", err)
	}
	name, c, ok, err := r.NextTable()
	if err != nil || !ok || name != "kept" {
		t.Fatalf("after the skipped table: %q, %v, %v", name, ok, err)
	}
	if v, ok, err := r.NextRow(c); err != nil || !ok || v[0] != int64(1) {
		t.Fatalf("first row of the kept table: %v, %v, %v", v, ok, err)
	}
}

// A file that is not a .dbdata stream is refused at its first byte, as
// an unreadable archive, before any row is read (issue #31).
func TestReader_NotAStream(t *testing.T) {
	_, _, err := NewReader(strings.NewReader("not a dbdr file")).Header()
	if err == nil || exitcode.Of(err) != exitcode.Archive {
		t.Fatalf("got %v (class %s), want an archive error", err, exitcode.Of(err))
	}
	// A truncated stream is an archive error too, not a lost connection.
	var buf bytes.Buffer
	w := NewWriter(&buf)
	cols := []schema.Column{{Name: "a", Type: schema.Type{Kind: schema.KindString}}}
	if err := w.WriteTable("t", cols); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRow(cols, []any{"hello, world"}); err != nil {
		t.Fatal(err)
	}
	r := NewReader(bytes.NewReader(buf.Bytes()[:buf.Len()-4]))
	if _, _, _, err := r.NextTable(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.NextRow(cols); err == nil || exitcode.Of(err) != exitcode.Archive {
		t.Fatalf("truncated row: got %v (class %s), want an archive error", err, exitcode.Of(err))
	}
}
