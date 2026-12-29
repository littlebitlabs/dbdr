package envelope

import (
	"bytes"
	"io"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// seriesFile writes the pieces as one series, each in a container of its
// own, by a new writer each time, as a resumed dump does. It returns the
// file and where each container starts.
func seriesFile(t *testing.T, to []*PublicKey, pieces ...[]byte) ([]byte, []int) {
	t.Helper()
	var buf bytes.Buffer
	var starts []int
	file, parts := "", 0
	for i, p := range pieces {
		starts = append(starts, buf.Len())
		s, err := NewSeries(&buf, to, file, parts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write(p); err != nil {
			t.Fatal(err)
		}
		if i == len(pieces)-1 {
			err = s.Close()
		} else {
			err = s.EndPart()
		}
		if err != nil {
			t.Fatal(err)
		}
		file, parts = s.Position()
	}
	return buf.Bytes(), append(starts, buf.Len())
}

func openSeriesFile(data []byte, key *PrivateKey) ([]byte, error) {
	r, err := NewReader("f", bytes.NewReader(data), int64(len(data)), key)
	if err != nil {
		return nil, err
	}
	if err := r.Verify(); err != nil {
		return nil, err
	}
	return io.ReadAll(io.NewSectionReader(r, 0, r.Size()))
}

func TestSeries(t *testing.T) {
	p := ecPair(t)
	key, to := p.priv, []*PublicKey{p.pub}
	a := bytes.Repeat([]byte("a"), ChunkSize) // ends on a chunk's end
	b := bytes.Repeat([]byte("b"), 3*ChunkSize+17)
	c := []byte("c")
	file, at := seriesFile(t, to, a, nil, b, c)
	want := bytes.Join([][]byte{a, b, c}, nil)

	got, err := openSeriesFile(file, key)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("round trip: %v, %d bytes, want %d", err, len(got), len(want))
	}
	r, _ := NewReader("f", bytes.NewReader(file), int64(len(file)), key)
	for _, off := range []int64{0, ChunkSize - 3, ChunkSize, 2*ChunkSize + 5, int64(len(want)) - 4} {
		got := make([]byte, 4)
		if _, err := r.ReadAt(got, off); err != nil || !bytes.Equal(got, want[off:off+4]) {
			t.Errorf("ReadAt %d: %q, %v", off, got, err)
		}
	}

	part := func(i int) []byte { return file[at[i]:at[i+1]] }
	other, oat := seriesFile(t, to, a, nil, b, c)
	join := func(p ...[]byte) []byte { return bytes.Join(p, nil) }
	flipped := bytes.Clone(file)
	flipped[at[2]+2000] ^= 1
	for name, bad := range map[string][]byte{
		"last container missing":    join(part(0), part(1), part(2)),
		"first container missing":   join(part(1), part(2), part(3)),
		"middle container missing":  join(part(0), part(2), part(3)),
		"containers swapped":        join(part(0), part(2), part(1), part(3)),
		"container repeated":        join(part(0), part(0), part(1), part(2), part(3)),
		"container of another file": join(part(0), part(1), other[oat[2]:oat[3]], part(3)),
		"cut inside a container":    file[:at[2]+100],
		"cut inside the trailer":    file[:len(file)-3],
		"bytes added":               append(bytes.Clone(file), 0),
		"a byte changed":            flipped,
	} {
		if _, err := openSeriesFile(bad, key); err == nil {
			t.Errorf("%s: opened", name)
		} else if exitcode.Of(err) != exitcode.Archive {
			t.Errorf("%s: class %s: %v", name, exitcode.Of(err), err)
		}
	}
}

func TestSeriesEmpty(t *testing.T) {
	p := ecPair(t)
	key := p.priv
	var buf bytes.Buffer
	s, err := NewSeries(&buf, []*PublicKey{p.pub}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EndPart(); err != nil || buf.Len() != 0 {
		t.Fatalf("EndPart with nothing written: %v, %d bytes", err, buf.Len())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := openSeriesFile(buf.Bytes(), key); err != nil || len(got) != 0 {
		t.Fatalf("empty series: %q, %v", got, err)
	}
}
