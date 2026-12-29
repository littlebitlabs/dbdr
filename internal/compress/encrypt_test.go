package compress

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/envelope"
)

// Issue #28: with a public key, nothing plain reaches the disk.

func testKeys(t *testing.T) (*envelope.PublicKey, *envelope.PrivateKey) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, kind string, der []byte, err error) string {
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	pub, perr := envelope.LoadPublicKey(write("k.pub", "PUBLIC KEY", pubDER, err))
	privDER, err := x509.MarshalPKCS8PrivateKey(k)
	priv, kerr := envelope.LoadPrivateKey(write("k.key", "PRIVATE KEY", privDER, err))
	if perr != nil || kerr != nil {
		t.Fatal(perr, kerr)
	}
	return pub, priv
}

var marker = []byte("a value that must not be on disk")

func markedContent(n int) []byte { return bytes.Repeat(append(marker, '\n'), n/len(marker)+1)[:n] }

func TestOpenEncrypted(t *testing.T) {
	pub, priv := testKeys(t)
	want := markedContent(300_000)
	for _, tc := range []struct {
		c    config.Compression
		name string
	}{{config.CompressionNone, "dump.sql.enc"}, {config.CompressionGzip, "dump.sql.gz.enc"}, {config.CompressionZip, "dump.sql.zip.enc"}} {
		w, path, err := Open(filepath.Join(t.TempDir(), "dump.sql"), tc.c, pub)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(path) != tc.name {
			t.Errorf("%s: name %s, want %s", tc.c, filepath.Base(path), tc.name)
		}
		if _, err := w.Write(want); err != nil {
			t.Fatal(err)
		}
		// While the file is being written, and when it is complete.
		if b, _ := os.ReadFile(path); bytes.Contains(b, marker) || !envelope.IsContainer(b) {
			t.Errorf("%s: plain content in the unfinished file", tc.c)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil || bytes.Contains(b, marker) {
			t.Errorf("%s: plain content in the file (%v)", tc.c, err)
		}
		if info, _ := os.Stat(path); info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: mode %v", tc.c, info.Mode())
		}

		plain, err := envelope.Unseal(path, b, priv)
		if err != nil {
			t.Fatal(err)
		}
		var r io.Reader = bytes.NewReader(plain)
		switch tc.c {
		case config.CompressionGzip:
			if r, err = gzip.NewReader(r); err != nil {
				t.Fatal(err)
			}
		case config.CompressionZip:
			zr, err := zip.NewReader(bytes.NewReader(plain), int64(len(plain)))
			if err != nil {
				t.Fatal(err)
			}
			if zr.File[0].Name != "dump.sql" {
				t.Errorf("zip entry %q", zr.File[0].Name)
			}
			if r, err = zr.File[0].Open(); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: the content did not come back (%v)", tc.c, err)
		}
	}
}

func TestSealedSpool(t *testing.T) {
	s, err := NewSealedSpool(filepath.Join(t.TempDir(), "dump.zip.enc"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, n := range []int{0, 10, envelope.ChunkSize, 200_000} {
		if err := s.Reset(); err != nil {
			t.Fatal(err)
		}
		want := markedContent(n)
		for rest := want; len(rest) > 0; {
			m := min(len(rest), 7001)
			if _, err := s.Write(rest[:m]); err != nil {
				t.Fatal(err)
			}
			rest = rest[m:]
		}
		if size, err := s.Size(); err != nil || size != int64(n) {
			t.Errorf("%d bytes: Size = %d, %v", n, size, err)
		}
		if b, _ := os.ReadFile(s.Path()); bytes.Contains(b, marker) {
			t.Errorf("%d bytes: plain content in the spool file", n)
		}
		tail, err := s.Tail(4096)
		if err != nil || !bytes.Equal(tail, want[max(0, n-4096):]) {
			t.Errorf("%d bytes: Tail returned %d bytes, %v", n, len(tail), err)
		}
		if n < 10 {
			continue
		}
		var got bytes.Buffer
		if err := s.CopyTo(&got, 3, 2); err != nil || !bytes.Equal(got.Bytes(), want[3:n-2]) {
			t.Errorf("%d bytes: CopyTo: %v", n, err)
		}
	}
	// The disk is given back between ranges.
	if err := s.Reset(); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(s.Path()); info.Size() != 0 {
		t.Errorf("%d bytes left after Reset", info.Size())
	}
}

func TestSealedSpoolAlteredFileIsFound(t *testing.T) {
	s, err := NewSealedSpool(filepath.Join(t.TempDir(), "dump.zip.enc"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Write(markedContent(200_000)); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.Path(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("xxxx"), 70_000); err != nil {
		t.Fatal(err)
	}
	if err := s.CopyTo(io.Discard, 0, 0); err == nil {
		t.Error("an altered spool file was copied into the archive")
	}
}
