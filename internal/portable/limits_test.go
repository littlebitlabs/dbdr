package portable

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// Bug 0037: what a file says of its own lengths is not believed.

func num(n uint64) []byte     { return binary.AppendUvarint(nil, n) }
func text(s string) []byte    { return append(num(uint64(len(s))), s...) }
func join(b ...[]byte) []byte { return bytes.Join(b, nil) }
func start() []byte           { return join(magic[:], num(formatver.WideValues), text("v0.25.3"), []byte{1}) }
func plain(kind string) []byte {
	return join(text("c"), text(kind), num(0), num(0), num(0), []byte{0, 0})
}

// nested is a column of arrays in arrays, levels deep, of strings.
func nested(levels int) []byte {
	open := join(text(""), text("array"), num(0), num(0), num(0), []byte{1})
	return join(bytes.Repeat(open, levels), text(""), text("string"), num(0), num(0), num(0), []byte{0, 0}, make([]byte, levels))
}

// readThrough reads a stream to its end or its first error.
func readThrough(data []byte) error {
	r := NewReader(bytes.NewReader(data))
	for {
		_, cols, ok, err := r.NextTable()
		if err != nil || !ok {
			return err
		}
		if err := r.SkipTable(cols); err != nil {
			return err
		}
	}
}

// allocated is how many bytes f asks for.
func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

func TestReader_StatedLengths(t *testing.T) {
	table := join(start(), text("t"), num(1))
	for name, prefix := range map[string][]byte{
		"writer":        magicVersion(),
		"table name":    start(),
		"columns":       join(start(), text("t")),
		"column name":   table,
		"column type":   join(table, text("c")),
		"value":         join(table, plain("string"), []byte{1, 1}),
		"array":         join(table, nested(1), []byte{1, 1}),
		"array element": join(table, nested(1), []byte{1, 1}, num(1), []byte{1}),
	} {
		for _, n := range []uint64{1 << 33, 1 << 62, 1<<64 - 1} {
			data := join(prefix, num(n))
			var err error
			got := allocated(func() { err = readThrough(data) })
			if err == nil || exitcode.Of(err) != exitcode.Archive {
				t.Errorf("%s of %d: got %v (class %s), want an archive error", name, n, err, exitcode.Of(err))
			}
			if got > 4<<20 {
				t.Errorf("%s of %d: a file of %d bytes made it ask for %d MiB", name, n, len(data), got>>20)
			}
		}
	}
}

func magicVersion() []byte { return join(magic[:], num(formatver.WideValues)) }

func TestReader_Depth(t *testing.T) {
	file := func(levels int) []byte { return join(start(), text("t"), num(1), nested(levels), []byte{0, 0}) }
	if err := readThrough(file(maxDepth)); err != nil {
		t.Errorf("%d levels: %v", maxDepth, err)
	}
	for _, levels := range []int{maxDepth + 1, 100_000} {
		if err := readThrough(file(levels)); err == nil || !strings.Contains(err.Error(), "levels") || exitcode.Of(err) != exitcode.Archive {
			t.Errorf("%d levels: got %v, want an archive error that says so", levels, err)
		}
	}
}

// sample is a small stream with every kind of thing in it.
func sample(t testing.TB) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := NewWriter(&buf)
	w.SetVersion(formatver.WideValues)
	cols := []schema.Column{
		{Name: "id", Type: schema.Type{Kind: schema.KindInt, Width: 64}},
		{Name: "s", Type: schema.Type{Kind: schema.KindString}, Nullable: true},
		{Name: "a", Type: schema.Type{Kind: schema.KindArray, Elem: &schema.Type{Kind: schema.KindString, Nullable: true}}},
	}
	for _, name := range []string{"one", "two"} {
		for _, err := range []error{
			w.WriteTable(name, cols),
			w.WriteRow(cols, []any{int64(1), "text", []any{"x", nil, "y"}}),
			w.WriteRow(cols, []any{int64(2), nil, []any{}}),
			w.EndTable(),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReader_CutAnywhere(t *testing.T) {
	data := sample(t)
	if err := readThrough(data); err != nil {
		t.Fatal(err)
	}
	for n := range data {
		err := readThrough(data[:n])
		if err == nil || exitcode.Of(err) != exitcode.Archive {
			t.Errorf("cut after %d of %d bytes: got %v, want an archive error", n, len(data), err)
		}
		if n > 0 && err != nil && (!errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "the file ends")) {
			t.Errorf("cut after %d of %d bytes: %q does not say that the file ends early", n, len(data), err)
		}
	}
}

func TestLongValuesComeBack(t *testing.T) {
	arr := schema.Type{Kind: schema.KindArray, Elem: &schema.Type{Kind: schema.KindString}}
	cols := []schema.Column{{Name: "s", Type: schema.Type{Kind: schema.KindString}}, {Name: "a", Type: arr}}
	many := make([]any, 100_000)
	for i := range many {
		many[i] = strings.Repeat("x", i%7)
	}
	const mib = 1 << 20
	var want []string
	for _, n := range []int{0, 1, mib - 1, mib, mib + 1, 5*mib + 3} {
		want = append(want, strings.Repeat("0123456789abcdef-", n/17+1)[:n])
	}
	var buf bytes.Buffer
	w := NewWriter(&buf)
	if err := w.WriteTable("t", cols); err != nil {
		t.Fatal(err)
	}
	for _, s := range want {
		if err := w.WriteRow(cols, []any{s, many}); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.EndTable(), w.Close()); err != nil {
		t.Fatal(err)
	}
	r := NewReader(&buf)
	if _, _, _, err := r.NextTable(); err != nil {
		t.Fatal(err)
	}
	for _, s := range want {
		v, ok, err := r.NextRow(cols)
		if err != nil || !ok {
			t.Fatalf("%d bytes: %v, %v", len(s), ok, err)
		}
		if v[0] != s {
			t.Errorf("a string of %d bytes came back changed", len(s))
		}
		a := v[1].([]any)
		if len(a) != len(many) {
			t.Fatalf("an array of %d came back with %d", len(many), len(a))
		}
		for i := range a {
			if a[i] != many[i] {
				t.Fatalf("element %d came back changed", i)
			}
		}
	}
}

// A dump that could not be read again fails when it is made, before
// anything of the table is written.
func TestWriter_KeepsToTheLimits(t *testing.T) {
	deep := func(levels int) schema.Type {
		ty := schema.Type{Kind: schema.KindString}
		for range levels {
			inner := ty
			ty = schema.Type{Kind: schema.KindArray, Elem: &inner}
		}
		return ty
	}
	col := func(name string, ty schema.Type) []schema.Column { return []schema.Column{{Name: name, Type: ty}} }
	str := schema.Type{Kind: schema.KindString}
	long := strings.Repeat("n", maxName)
	for name, c := range map[string]struct {
		table string
		cols  []schema.Column
		ok    bool
	}{
		"longest names":    {long, col(long, str), true},
		"table too long":   {long + "n", col("c", str), false},
		"column too long":  {"t", col(long+"n", str), false},
		"deepest array":    {"t", col("c", deep(maxDepth)), true},
		"array too nested": {"t", col("c", deep(maxDepth+1)), false},
	} {
		var buf bytes.Buffer
		w := NewWriter(&buf)
		err := w.WriteTable(c.table, c.cols)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v, want ok %v", name, err, c.ok)
			continue
		}
		if !c.ok {
			if len(err.Error()) > 500 {
				t.Errorf("%s: the message is %d bytes long", name, len(err.Error()))
			}
			if buf.Len() > 64 {
				t.Errorf("%s: %d bytes were written", name, buf.Len())
			}
			continue
		}
		if err := errors.Join(w.EndTable(), w.Close()); err != nil {
			t.Fatal(err)
		}
		if err := readThrough(buf.Bytes()); err != nil {
			t.Errorf("%s: written, and not read: %v", name, err)
		}
	}
}

// No input may make the reader panic.
func FuzzReader(f *testing.F) {
	f.Add(sample(f))
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte{1, 1, 't', 0, 0, 0})
	f.Add(join(start(), text("t"), num(1), nested(3), []byte{1, 1}, num(1<<62)))
	f.Add(join(start(), text("t"), num(1), plain("date"), []byte{1, 1}, bytes.Repeat([]byte{0xff}, 12), []byte{0, 0}))
	f.Fuzz(func(t *testing.T, data []byte) {
		if err := readThrough(data); err != nil && exitcode.Of(err) != exitcode.Archive {
			t.Errorf("class %s: %v", exitcode.Of(err), err)
		}
	})
}
