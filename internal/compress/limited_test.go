package compress

import (
	"bytes"
	"math/rand"
	"os"
	"testing"
)

// limited is the spool of a dump to object storage, holding limit bytes.
func limited(t *testing.T, limit int64) *Spool {
	t.Helper()
	old := MaxSpoolLimit
	MaxSpoolLimit = limit
	t.Cleanup(func() { MaxSpoolLimit = old })
	t.Setenv("TMPDIR", t.TempDir())
	s, err := OpenSpool("s3://b/x.zip", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// Issue #37: a range larger than the spool may be goes on to the archive
// as it arrives, whole and in order, less what the caller leaves out at
// both ends.
func TestSpoolPassesOnWhatDoesNotFit(t *testing.T) {
	const limit = 100_000
	for _, size := range []int{0, 30, 5_000, limit - 1, limit, limit + 1, limit + 5000, 10*limit + 17} {
		s := limited(t, limit)
		data := make([]byte, size)
		rand.New(rand.NewSource(int64(size))).Read(data)
		for range 2 { // the spool is used for one range after another
			var out bytes.Buffer
			s.PassTo(&out, 19)
			for i := 0; i < size; i += 7000 {
				if _, err := s.Write(data[i:min(i+7000, size)]); err != nil {
					t.Fatal(err)
				}
				if n, _ := s.Size(); n > limit+7000 {
					t.Fatalf("size %d: the spool holds %d bytes", size, n)
				}
			}
			if got, want := s.Passed(), size > limit; got != want {
				t.Errorf("size %d: Passed is %v", size, got)
			}
			tail, err := s.Tail(SpoolTail)
			if err != nil || !bytes.Equal(tail, data[max(0, size-SpoolTail):]) {
				t.Errorf("size %d: the tail differs (%d bytes, %v)", size, len(tail), err)
			}
			if size < 21 {
				break
			}
			if err := s.CopyTo(&out, 19, 2); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Bytes(), data[19:size-2]) {
				t.Errorf("size %d: %d bytes arrived, and they differ", size, out.Len())
			}
			if err := s.Reset(); err != nil {
				t.Fatal(err)
			}
		}
		if left, _ := os.ReadDir(os.TempDir()); len(left) != 0 {
			t.Errorf("the spool has a name in the temporary directory: %v", left)
		}
	}
}

func TestSpoolLimit(t *testing.T) {
	for free, want := range map[int64]int64{0: 1 << 20, 4 << 20: 2 << 20, 1 << 40: 1 << 30} {
		if got := SpoolLimit(free); got != want {
			t.Errorf("SpoolLimit(%d) = %d, want %d", free, got, want)
		}
	}
}
