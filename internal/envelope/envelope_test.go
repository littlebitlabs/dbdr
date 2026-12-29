package envelope

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// Issue #28. These tests also run with GODEBUG=fips140=only (see
// ci.yml), where Go refuses an algorithm that FIPS does not approve.

type pair struct {
	pub  *PublicKey
	priv *PrivateKey
}

func writePEM(t *testing.T, name, blockType string, der []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func newPair(t *testing.T, private any, public any) pair {
	t.Helper()
	pub, err := LoadPublicKey(writePEM(t, "k.pub", "PUBLIC KEY", must(x509.MarshalPKIXPublicKey(public)), 0o644))
	if err != nil {
		t.Fatal(err)
	}
	priv, err := LoadPrivateKey(writePEM(t, "k.pem", "PRIVATE KEY", must(x509.MarshalPKCS8PrivateKey(private)), 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if pub.ID() != priv.ID() || len(pub.ID()) != 64 {
		t.Fatalf("key ids: public %q, private %q", pub.ID(), priv.ID())
	}
	return pair{pub, priv}
}

func ecPair(t *testing.T) pair {
	k := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	return newPair(t, k, &k.PublicKey)
}

var rsaTestKey = sync.OnceValue(func() *rsa.PrivateKey { return must(rsa.GenerateKey(rand.Reader, 2048)) })

func rsaPair(t *testing.T) pair {
	k := rsaTestKey()
	return newPair(t, k, &k.PublicKey)
}

func content(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func seal(t *testing.T, plain []byte, to ...*PublicKey) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewWriter(&buf, to)
	if err != nil {
		t.Fatal(err)
	}
	// Uneven writes, so that they do not line up with the chunks.
	for rest := plain; len(rest) > 0; {
		n := min(len(rest), 10007)
		if _, err := w.Write(rest[:n]); err != nil {
			t.Fatal(err)
		}
		rest = rest[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// open opens and checks a container the way dbdr does before it uses one.
func open(sealed []byte, key *PrivateKey) (*Reader, error) {
	r, err := NewReader("f.enc", bytes.NewReader(sealed), int64(len(sealed)), key)
	if err != nil {
		return nil, err
	}
	return r, r.Verify()
}

func readAll(t *testing.T, r *Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(io.NewSectionReader(r, 0, r.Size()))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	for name, k := range map[string]pair{"EC P-256": ecPair(t), "RSA": rsaPair(t)} {
		for _, n := range []int{0, 1, ChunkSize - 1, ChunkSize, ChunkSize + 1, 2 * ChunkSize, 3*ChunkSize + 17} {
			plain := content(n)
			sealed := seal(t, plain, k.pub)
			r, err := open(sealed, k.priv)
			if err != nil {
				t.Fatalf("%s, %d bytes: %v", name, n, err)
			}
			if r.Size() != int64(n) || !bytes.Equal(readAll(t, r), plain) {
				t.Errorf("%s, %d bytes: the content did not come back", name, n)
			}
			if n > 64 && bytes.Contains(sealed, plain[:32]) {
				t.Errorf("%s, %d bytes: the container holds plain content", name, n)
			}
		}
	}
}

func TestReadAtAnyPosition(t *testing.T) {
	k := ecPair(t)
	plain := content(3*ChunkSize + 100)
	r, err := open(seal(t, plain, k.pub), k.priv)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ off, n int }{{0, 10}, {ChunkSize - 5, 10}, {2 * ChunkSize, ChunkSize + 50}, {5, 3 * ChunkSize}, {len(plain) - 1, 1}, {1, 3}} {
		got := make([]byte, c.n)
		if n, err := r.ReadAt(got, int64(c.off)); err != nil || n != c.n || !bytes.Equal(got, plain[c.off:c.off+c.n]) {
			t.Errorf("ReadAt(%d bytes at %d) = %d, %v", c.n, c.off, n, err)
		}
	}
	if n, err := r.ReadAt(make([]byte, 20), int64(len(plain)-5)); n != 5 || err != io.EOF {
		t.Errorf("past the end: %d, %v; want 5, EOF", n, err)
	}
	if n, err := r.ReadAt(make([]byte, 1), int64(len(plain))); n != 0 || err != io.EOF {
		t.Errorf("at the end: %d, %v; want 0, EOF", n, err)
	}
	if _, err := r.ReadAt(make([]byte, 1), -1); err == nil {
		t.Error("a negative offset was accepted")
	}
}

func TestSeveralRecipients(t *testing.T) {
	a, b, c, stranger := ecPair(t), rsaPair(t), ecPair(t), ecPair(t)
	plain := content(ChunkSize + 9)
	sealed := seal(t, plain, a.pub, b.pub, c.pub)
	for i, k := range []pair{a, b, c} {
		r, err := open(sealed, k.priv)
		if err != nil {
			t.Fatalf("recipient %d: %v", i, err)
		}
		if !bytes.Equal(readAll(t, r), plain) {
			t.Errorf("recipient %d: the content did not come back", i)
		}
	}
	_, err := open(sealed, stranger.priv)
	wantArchive(t, "a key it is not encrypted to", err)
	if !strings.Contains(err.Error(), stranger.priv.ID()) || !strings.Contains(err.Error(), a.pub.ID()) {
		t.Errorf("the message names neither key: %v", err)
	}
}

func wantArchive(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: accepted", what)
	} else if exitcode.Of(err) != exitcode.Archive {
		t.Errorf("%s: class %s, want archive (%v)", what, exitcode.Of(err), err)
	}
}

func headerEnd(sealed []byte) int {
	return len(Magic) + 4 + int(binary.BigEndian.Uint32(sealed[len(Magic):]))
}

func TestFlippedByteIsFound(t *testing.T) {
	for name, k := range map[string]pair{"EC P-256": ecPair(t), "RSA": rsaPair(t)} {
		sealed := seal(t, content(2*ChunkSize+50), k.pub)
		start := headerEnd(sealed)
		// Every byte before the data, and a spread of the rest.
		var at []int
		for i := 0; i < start; i++ {
			at = append(at, i)
		}
		for i := start; i < len(sealed); i += 4099 {
			at = append(at, i)
		}
		at = append(at, start+sealedChunk-1, start+sealedChunk, len(sealed)-1)
		for _, i := range at {
			bad := bytes.Clone(sealed)
			bad[i] ^= 1
			_, err := open(bad, k.priv)
			if err == nil {
				t.Errorf("%s: byte %d of %d flipped: accepted", name, i, len(sealed))
			}
		}
	}
}

func TestTruncationIsFound(t *testing.T) {
	k := ecPair(t)
	for _, n := range []int{3 * ChunkSize, 2*ChunkSize + 50} {
		sealed := seal(t, content(n), k.pub)
		start := headerEnd(sealed)
		for _, cut := range []int{0, 5, start - 1, start, start + 1, start + overhead, start + sealedChunk - 1,
			start + sealedChunk, start + sealedChunk + 1, start + 2*sealedChunk, len(sealed) - 1} {
			if cut >= len(sealed) {
				continue
			}
			_, err := open(sealed[:cut], k.priv)
			wantArchive(t, "truncated", err)
		}
		_, err := open(append(bytes.Clone(sealed), 0), k.priv)
		wantArchive(t, "one byte appended", err)
		_, err = open(append(bytes.Clone(sealed), sealed[start:start+sealedChunk]...), k.priv)
		wantArchive(t, "a chunk appended", err)
	}
}

func TestReorderedAndSplicedChunksAreFound(t *testing.T) {
	k := ecPair(t)
	sealed := seal(t, content(4*ChunkSize), k.pub)
	other := seal(t, content(4*ChunkSize), k.pub)
	start := headerEnd(sealed)
	chunk := func(b []byte, i int) []byte { return b[start+i*sealedChunk : start+(i+1)*sealedChunk] }
	build := func(chunks ...[]byte) []byte {
		out := bytes.Clone(sealed[:start])
		for _, c := range chunks {
			out = append(out, c...)
		}
		return out
	}
	if _, err := open(build(chunk(sealed, 0), chunk(sealed, 1), chunk(sealed, 2), chunk(sealed, 3)), k.priv); err != nil {
		t.Fatalf("the unchanged chunks: %v", err)
	}
	for name, bad := range map[string][]byte{
		"two chunks swapped":        build(chunk(sealed, 1), chunk(sealed, 0), chunk(sealed, 2), chunk(sealed, 3)),
		"a chunk repeated":          build(chunk(sealed, 0), chunk(sealed, 0), chunk(sealed, 2), chunk(sealed, 3)),
		"a chunk removed":           build(chunk(sealed, 0), chunk(sealed, 2), chunk(sealed, 3)),
		"the last chunk removed":    build(chunk(sealed, 0), chunk(sealed, 1), chunk(sealed, 2)),
		"a chunk of another file":   build(chunk(sealed, 0), chunk(other, 1), chunk(sealed, 2), chunk(sealed, 3)),
		"another file's whole body": build(other[headerEnd(other):]),
	} {
		_, err := open(bad, k.priv)
		wantArchive(t, name, err)
	}
}

// A writer that was never closed (a dump that was killed) leaves a file
// that does not open, also if what is there ends between two chunks.
func TestUnfinishedFileDoesNotOpen(t *testing.T) {
	k := ecPair(t)
	var buf bytes.Buffer
	w, err := NewWriter(&buf, []*PublicKey{k.pub})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(content(3 * ChunkSize)); err != nil {
		t.Fatal(err)
	}
	if buf.Len() < 2*ChunkSize {
		t.Fatalf("only %d bytes were written; the writer holds the content back", buf.Len())
	}
	_, err = open(buf.Bytes(), k.priv)
	wantArchive(t, "an unfinished file", err)
}

// A file altered after it was checked fails when the altered part is
// read; no altered byte is handed out.
func TestChangeAfterVerifyIsFound(t *testing.T) {
	k := ecPair(t)
	plain := content(2 * ChunkSize)
	sealed := seal(t, plain, k.pub)
	r, err := open(sealed, k.priv)
	if err != nil {
		t.Fatal(err)
	}
	sealed[len(sealed)-10] ^= 1
	got := make([]byte, len(plain))
	n, err := r.ReadAt(got, 0)
	wantArchive(t, "a later change", err)
	if n > ChunkSize {
		t.Errorf("%d bytes were handed out, past the last good chunk", n)
	}
}

func TestWriteErrorIsReported(t *testing.T) {
	k := ecPair(t)
	w, err := NewWriter(&failAfter{n: 2000}, []*PublicKey{k.pub})
	if err != nil {
		t.Fatal(err)
	}
	_, werr := w.Write(content(3 * ChunkSize))
	if werr == nil {
		t.Error("a failed write was not reported")
	}
	if w.Close() == nil {
		t.Error("Close succeeded after a failed write")
	}
}

type failAfter struct{ n int }

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n -= len(p); f.n < 0 {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

func TestNotAContainerAndNewerVersion(t *testing.T) {
	k := ecPair(t)
	if IsContainer([]byte("PK\x03\x04 a zip file")) || IsContainer(nil) {
		t.Error("something else was taken for a container")
	}
	sealed := seal(t, []byte("x"), k.pub)
	if !IsContainer(sealed) {
		t.Error("a container was not recognised")
	}
	sealed[len(Magic)-1] = 3
	if !IsContainer(sealed) {
		t.Error("a container of a later version was not recognised")
	}
	_, err := open(sealed, k.priv)
	wantArchive(t, "a later version", err)
	if err != nil && !strings.Contains(err.Error(), "newer dbdr") {
		t.Errorf("message: %v", err)
	}
}

func TestNoRecipients(t *testing.T) {
	if _, err := NewWriter(io.Discard, nil); err == nil {
		t.Error("a writer without a recipient was accepted")
	}
}

func TestKeyFormats(t *testing.T) {
	ec := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	rk := rsaTestKey()
	for name, path := range map[string]string{
		"SEC 1":   writePEM(t, "k", "EC PRIVATE KEY", must(x509.MarshalECPrivateKey(ec)), 0o600),
		"PKCS #1": writePEM(t, "k", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rk), 0o600),
	} {
		if _, err := LoadPrivateKey(path); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := LoadPublicKey(writePEM(t, "k", "RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(&rk.PublicKey), 0o644)); err != nil {
		t.Errorf("PKCS #1 public key: %v", err)
	}
	// "openssl ecparam -genkey" puts the curve's name before the key.
	path := writePEM(t, "k", "EC PARAMETERS", []byte{6, 8, 0x2a, 0x86, 0x48, 0xce, 0x3d, 3, 1, 7}, 0o600)
	b := append(must(os.ReadFile(path)), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: must(x509.MarshalECPrivateKey(ec))})...)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPrivateKey(path); err != nil {
		t.Errorf("EC PARAMETERS before the key: %v", err)
	}
}

func TestKeysThatAreRefused(t *testing.T) {
	p256 := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	p384 := must(ecdsa.GenerateKey(elliptic.P384(), rand.Reader))
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	p256DER := must(x509.MarshalPKCS8PrivateKey(p256))
	pubDER := must(x509.MarshalPKIXPublicKey(&p256.PublicKey))
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	two := writePEM(t, "two", "PUBLIC KEY", pubDER, 0o644)
	if err := os.WriteFile(two, bytes.Repeat(must(os.ReadFile(two)), 2), 0o644); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct{ path, want string }{
		"a private key":  {writePEM(t, "k", "PRIVATE KEY", p256DER, 0o600), "private key"},
		"P-384":          {writePEM(t, "k", "PUBLIC KEY", must(x509.MarshalPKIXPublicKey(&p384.PublicKey)), 0o644), "P-256"},
		"Ed25519":        {writePEM(t, "k", "PUBLIC KEY", must(x509.MarshalPKIXPublicKey(ed.Public())), 0o644), "P-256"},
		"no PEM":         {empty, "PEM"},
		"two keys":       {two, "more than one"},
		"a missing file": {filepath.Join(t.TempDir(), "none"), "none"},
		"damaged":        {writePEM(t, "k", "PUBLIC KEY", pubDER[:20], 0o644), "public key"},
	} {
		if _, err := LoadPublicKey(c.path); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("public, %s: got %v, want a message with %q", name, err, c.want)
		}
	}

	refusals := map[string]struct{ path, want string }{
		"a public key": {writePEM(t, "k", "PUBLIC KEY", pubDER, 0o600), "public key"},
		"P-384":        {writePEM(t, "k", "PRIVATE KEY", must(x509.MarshalPKCS8PrivateKey(p384)), 0o600), "P-256"},
		"encrypted":    {writePEM(t, "k", "ENCRYPTED PRIVATE KEY", p256DER, 0o600), "passphrase"},
		"no PEM":       {empty, "PEM"},
	}
	if runtime.GOOS != "windows" {
		refusals["readable by others"] = struct{ path, want string }{writePEM(t, "k", "PRIVATE KEY", p256DER, 0o644), "readable by group or others"}
	}
	for name, c := range refusals {
		if _, err := LoadPrivateKey(c.path); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("private, %s: got %v, want a message with %q", name, err, c.want)
		}
	}
}

// RSA below 2048 bits is refused. The key is not generated: Go refuses
// to make one that small in FIPS mode.
func TestSmallRSAKeyIsRefused(t *testing.T) {
	small := &rsa.PublicKey{N: new(big.Int).SetBit(big.NewInt(1), 1023, 1), E: 65537}
	path := writePEM(t, "k", "RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(small), 0o644)
	if _, err := LoadPublicKey(path); err == nil || !strings.Contains(err.Error(), "2048") {
		t.Errorf("got %v, want a refusal that names 2048 bits", err)
	}
}

func TestDuplicateRecipientsAreOne(t *testing.T) {
	k := ecPair(t)
	sealed := seal(t, []byte("x"), k.pub, k.pub)
	if n := bytes.Count(sealed, []byte(k.pub.ID())); n != 1 {
		t.Errorf("the key is listed %d times, want once", n)
	}
}

// Each file has its own data key and its own ephemeral key.
func TestNothingIsReusedBetweenFiles(t *testing.T) {
	k := ecPair(t)
	a, b := seal(t, []byte("same content"), k.pub), seal(t, []byte("same content"), k.pub)
	if bytes.Equal(a[headerEnd(a):], b[headerEnd(b):]) || bytes.Equal(a[:headerEnd(a)], b[:headerEnd(b)]) {
		t.Error("two files of the same content share a header or a body")
	}
}
