package jsonentry

import (
	"bytes"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// fill is n bytes of 'a'.
type fill struct{ n int }

func (f *fill) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, io.EOF
	}
	n := min(len(p), f.n)
	copy(p, bytes.Repeat([]byte{'a'}, n))
	f.n -= n
	return n, nil
}

// quoted is a JSON string that takes size bytes, with the line end that an
// encoder adds.
func quoted(size int) io.Reader {
	return io.MultiReader(strings.NewReader(`"`), &fill{size - 3}, strings.NewReader("\"\n"))
}

func TestDecode(t *testing.T) {
	var s string
	if err := Decode(quoted(Max), "x.json", &s); err != nil || len(s) != Max-3 {
		t.Fatalf("an entry of the longest size: %d bytes, %v", len(s), err)
	}
	for name, r := range map[string]io.Reader{
		"one byte more": quoted(Max + 1),
		"far more":      quoted(400 << 20),
		"no end":        io.MultiReader(strings.NewReader(`"`), &fill{1 << 40}),
		"spaces":        io.LimitReader(spaces{}, 1<<40),
	} {
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		err := Decode(r, "x.json", &s)
		runtime.ReadMemStats(&b)
		if err == nil || exitcode.Of(err) != exitcode.Archive || !strings.Contains(err.Error(), "x.json is longer than 64 MiB") {
			t.Errorf("%s: got %v (class %s)", name, err, exitcode.Of(err))
		}
		if got := (b.TotalAlloc - a.TotalAlloc) >> 20; got > 512 {
			t.Errorf("%s: asked for %d MiB", name, got)
		}
	}
	// A cut or damaged entry is not called too long.
	for _, in := range []string{"", `{"a":`, "nonsense"} {
		var v any
		err := Decode(strings.NewReader(in), "x.json", &v)
		if err == nil || exitcode.Of(err) != exitcode.Archive || !strings.Contains(err.Error(), "x.json") || strings.Contains(err.Error(), "longer") {
			t.Errorf("%q: got %v (class %s)", in, err, exitcode.Of(err))
		}
	}
}

type spaces struct{}

func (spaces) Read(p []byte) (int, error) {
	copy(p, bytes.Repeat([]byte{' '}, len(p)))
	return len(p), nil
}

func TestEncode(t *testing.T) {
	var buf bytes.Buffer
	if err := Encode(&buf, "x.json", strings.Repeat("a", Max-3), ""); err != nil || buf.Len() != Max {
		t.Fatalf("the longest: %d bytes, %v", buf.Len(), err)
	}
	var s string
	if err := Decode(&buf, "x.json", &s); err != nil {
		t.Errorf("written, and not read: %v", err)
	}
	buf.Reset()
	err := Encode(&buf, "x.json", strings.Repeat("a", Max-2), "Take a full dump")
	if err == nil || !strings.Contains(err.Error(), "x.json would be longer than 64 MiB") || !strings.Contains(err.Error(), "Take a full dump") {
		t.Errorf("one byte more: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("%d bytes were written", buf.Len())
	}
}
