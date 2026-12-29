package report

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/envelope"
)

func fingerprint(t *testing.T, r *Run, shape, sum string) string {
	t.Helper()
	r.SetShape("db", "t", shape)
	if err := r.SetChecksum("db", "t", sum); err != nil {
		t.Fatal(err)
	}
	return r.Table("db", "t").Fingerprint
}

func TestFingerprint(t *testing.T) {
	plain := fingerprint(t, &Run{}, "s", "1")
	if plain == "" || plain != fingerprint(t, &Run{}, "s", "1") {
		t.Error("not the same for the same table")
	}
	if plain == fingerprint(t, &Run{}, "s", "2") || plain == fingerprint(t, &Run{}, "r", "1") || plain == fingerprint(t, &Run{}, "s1", "") {
		t.Error("the same for another table")
	}

	// An encrypted dump: none without a key, since the manifest is
	// readable and the fingerprint is of the content.
	enc := func() *Run { return &Run{to: []*envelope.PublicKey{{}}} }
	if fp := fingerprint(t, enc(), "s", "1"); fp != "" {
		t.Errorf("an encrypted dump without a key shows %s", fp)
	}
	keyed := func(key string) (*Run, string) {
		r := enc()
		r.UseFingerprintKey([]byte(key))
		return r, fingerprint(t, r, "s", "1")
	}
	k1, a := keyed(strings.Repeat("a", 32))
	k2, b := keyed(strings.Repeat("b", 32))
	if a == "" || a == b || a == plain || k1.FingerprintKeyID == "" || k1.FingerprintKeyID == k2.FingerprintKeyID {
		t.Errorf("under two keys: %s %s", a, b)
	}
}

// Bug 0033: the large objects of a database, in the manifest.
func TestLargeObjects(t *testing.T) {
	const sum = "the-sum-of-the-content"
	record := func(r *Run) *LargeObjects {
		t.Helper()
		if err := r.SetLargeObjects("db", LargeObjects{Count: 2, Bytes: 9}, sum, "meta"); err != nil {
			t.Fatal(err)
		}
		return r.LargeObjects("db")
	}
	plain := record(&Run{})
	if plain.Checksum != sum || plain.Fingerprint == "" || plain.Fingerprint == (&Run{}).LargeObjectsFingerprint("db", sum, "another owner") {
		t.Errorf("%+v", plain)
	}
	if n := (*Run)(nil); n.SetLargeObjects("db", LargeObjects{}, "", "") != nil || n.LargeObjects("db") != nil {
		t.Error("a nil Run recorded something")
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, kind string, der []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	privDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	pub, err := envelope.LoadPublicKey(write("pub", "PUBLIC KEY", pubDER))
	if err != nil {
		t.Fatal(err)
	}
	key, err := envelope.LoadPrivateKey(write("key", "PRIVATE KEY", privDER))
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range []bool{false, true} {
		r := &Run{}
		r.EncryptedTo([]*envelope.PublicKey{pub})
		if each {
			r.SealEach()
		}
		if l := record(r); l.Fingerprint != "" || each && l.Checksum != "" {
			t.Errorf("sealed each %v: %+v", each, l)
		}
		p := filepath.Join(dir, "m")
		if err := r.Finish(p, r.Started); err != nil {
			t.Fatal(err)
		}
		if data, _ := os.ReadFile(p); strings.Contains(string(data), sum) {
			t.Errorf("sealed each %v: the checksum is readable in the manifest of an encrypted dump", each)
		}
		got, err := Load(p)
		if err != nil || got.ManifestVersion != LargeObjectsVersion || !got.HasSealedChecksums() {
			t.Fatalf("%v %+v", err, got)
		}
		if err := got.UnsealChecksums(key); err != nil || got.LargeObjects("db").Checksum != sum {
			t.Errorf("sealed each %v: %v %+v", each, err, got.LargeObjects("db"))
		}
		// It cannot be put in the place of another database's.
		if each {
			got, _ = Load(p)
			got.Databases[0].Name = "other"
			if got.UnsealChecksums(key) == nil {
				t.Error("the checksum of another database was taken")
			}
		}
	}

	// A dump without any has the manifest it always had.
	r := &Run{}
	r.StartDatabase("db")
	p := filepath.Join(dir, "none")
	if err := r.Finish(p, r.Started); err != nil || r.ManifestVersion != 1 {
		t.Errorf("%v, version %d", err, r.ManifestVersion)
	}
}
