package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// Issue #28 at the level of the commands.

// keyPair writes a new key pair and returns the two files' paths.
func keyPair(t *testing.T) (pub, priv string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err1 := x509.MarshalPKIXPublicKey(&k.PublicKey)
	privDER, err2 := x509.MarshalPKCS8PrivateKey(k)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	return writeFile(t, "k.pub", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})),
		writeFile(t, "k.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
}

// encryptFile writes an encrypted copy of path beside it, named .enc.
func encryptFile(t *testing.T, path, pub string) string {
	t.Helper()
	plain, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return writeEncrypted(t, path+envelope.Ext, plain, pub)
}

func writeEncrypted(t *testing.T, path string, plain []byte, pub string) string {
	t.Helper()
	key, err := envelope.LoadPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := envelope.Seal(plain, []*envelope.PublicKey{key})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// captureStdout returns what f writes to stdout.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	old := os.Stdout
	defer func() { os.Stdout = old }()
	tmp, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	os.Stdout = tmp
	f()
	b, err := os.ReadFile(tmp.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEncryptedDump(t *testing.T) {
	resetFake(t)
	resetOutcome(t)
	pub, priv := keyPair(t)
	dir := t.TempDir()
	// An --output that already has the extension does not get it twice.
	if err := run([]string{"-e=mysql", "-un=u", "-db=a", "-o=" + filepath.Join(dir, "dump.sql.enc"), "--encrypt-to=" + pub}); err != nil {
		t.Fatal(err)
	}
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"dump.sql.enc", "dump.sql.manifest.json"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("files %v, want %v", names, want)
	}
	sealed, _ := os.ReadFile(filepath.Join(dir, "dump.sql.enc"))
	if bytes.Contains(sealed, []byte("CREATE TABLE")) {
		t.Error("the dump is plain")
	}
	manifest := filepath.Join(dir, "dump.sql.manifest.json")
	m, err := report.Load(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if m.Encryption == nil || len(m.Encryption.KeyIDs) != 1 || m.Encryption.Cipher != "AES-256-GCM" || m.Files[0].Path != "dump.sql.enc" {
		t.Errorf("manifest: %+v, files %v", m.Encryption, m.Files)
	}

	enc := filepath.Join(dir, "dump.sql.enc")
	out := captureStdout(t, func() { err = run([]string{"decrypt", "--decrypt-key=" + priv, enc}) })
	if err != nil || !strings.Contains(out, "CREATE TABLE t (a Int8);") {
		t.Errorf("decrypt: %q, %v", out, err)
	}
	// verify: without the key, with it, with another one.
	out = captureStdout(t, func() { err = run([]string{"verify", manifest}) })
	if err != nil || !strings.Contains(out, "note encrypted to key") {
		t.Errorf("verify without the key: %q, %v", out, err)
	}
	out = captureStdout(t, func() { err = run([]string{"verify", manifest, "--decrypt-key=" + priv}) })
	if err != nil || !strings.Contains(out, "every chunk is authentic") {
		t.Errorf("verify with the key: %q, %v", out, err)
	}
	_, other := keyPair(t)
	out = captureStdout(t, func() { err = run([]string{"verify", manifest, "--decrypt-key=" + other}) })
	if exitcode.Of(err) != exitcode.VerifyFailed || !strings.Contains(out, "wrong key") {
		t.Errorf("verify with another key: %q, %v", out, err)
	}
}

func TestFailedEncryptedDumpLeavesNothing(t *testing.T) {
	resetFake(t)
	fakeDumpErr = errors.New("server went away")
	defer func() { fakeDumpErr = nil }()
	pub, _ := keyPair(t)
	for _, extra := range [][]string{nil, {"--compress=gzip"}, {"--compress=zip"}, {"--only=schema", "-fmt=portable"}} {
		dir := t.TempDir()
		args := append([]string{"-e=mysql", "-un=u", "-db=a", "-o=" + filepath.Join(dir, "d.sql"), "--encrypt-to=" + pub}, extra...)
		if err := run(args); err == nil {
			t.Fatal("the dump did not fail")
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%v: left behind: %v", extra, entries)
		}
	}
}

// A key that cannot be used stops the dump before it writes anything.
func TestEncryptToRefusals(t *testing.T) {
	resetFake(t)
	_, priv := keyPair(t)
	for name, arg := range map[string]string{"a private key": priv, "a missing file": "/nonexistent/k.pub", "an empty value": ""} {
		dir := t.TempDir()
		err := run([]string{"-e=mysql", "-un=u", "-db=a", "-o=" + filepath.Join(dir, "d.sql"), "--encrypt-to=" + arg})
		if exitcode.Of(err) != exitcode.Usage {
			t.Errorf("%s: %v, want a usage error", name, err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%s: files were written", name)
		}
	}
}

func TestRestoreEncrypted(t *testing.T) {
	resetFake(t)
	pub, priv := keyPair(t)
	data := encryptFile(t, nativeZip(t, "shop/orders.native", "shop/items.native"), pub)
	sch := encryptFile(t, schemaFile(t, "CREATE DATABASE IF NOT EXISTS shop;\nCREATE TABLE shop.orders (a Int8);\n"), pub)
	if err := runRestore([]string{"-e=mysql", "-un=u", "-s=" + sch, "-d=" + data, "--decrypt-key=" + priv}); err != nil {
		t.Fatal(err)
	}
	if got, want := loads(lastFake.events), []string{"shop.orders", "shop.items"}; !reflect.DeepEqual(got, want) {
		t.Errorf("loaded %v, want %v", got, want)
	}
}

// The heart of the issue: the server is not even connected to.
func TestRestoreRefusesBeforeConnecting(t *testing.T) {
	pub, priv := keyPair(t)
	_, other := keyPair(t)
	good := encryptFile(t, nativeZip(t, "shop/orders.native"), pub)
	plain := nativeZip(t, "shop/orders.native")
	sealed, _ := os.ReadFile(good)
	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-30] ^= 1
	blob, _ := json.Marshal(schema.Database{Name: "shop"})
	goodSchema := writeEncrypted(t, filepath.Join(t.TempDir(), "s.dbschema.enc"), blob, pub)
	badRows := bytes.Clone(sealed)
	badRows[len(badRows)-1] ^= 1

	for name, tc := range map[string]struct {
		args  []string
		class exitcode.Class
		want  string
	}{
		"no key":        {[]string{"-d=" + good}, exitcode.Usage, "--decrypt-key"},
		"wrong key":     {[]string{"-d=" + good, "--decrypt-key=" + other}, exitcode.Archive, "wrong key"},
		"altered":       {[]string{"-d=" + writeFile(t, "f.zip.enc", flipped), "--decrypt-key=" + priv}, exitcode.Archive, "not authentic"},
		"cut short":     {[]string{"-d=" + writeFile(t, "c.zip.enc", sealed[:len(sealed)-9]), "--decrypt-key=" + priv}, exitcode.Archive, "cut short"},
		"plain archive": {[]string{"-d=" + plain, "--decrypt-key=" + priv}, exitcode.Archive, "not an encrypted file"},
		// The schema is good; the rows are not. Nothing may be created.
		"good schema, altered rows": {[]string{"-s=" + goodSchema, "-d=" + writeFile(t, "r.dbdata.enc", badRows), "--decrypt-key=" + priv}, exitcode.Archive, "not authentic"},
		// The name does not say that the file is encrypted.
		"renamed, no key": {[]string{"-d=" + writeFile(t, "n.zip", sealed)}, exitcode.Usage, "is encrypted"},
	} {
		resetFake(t)
		err := runRestore(append([]string{"-e=mysql", "-un=u"}, tc.args...))
		if err == nil || exitcode.Of(err) != tc.class || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v (class %s), want class %s and %q", name, err, exitcode.Of(err), tc.class, tc.want)
		}
		if lastFake != nil && lastFake.connected {
			t.Errorf("%s: the server was connected to", name)
		}
	}
}

func TestDiscoverEncryptedPortableFiles(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"shop.dbdata.enc", "shop_orders.dbdata.enc", "shop_items.dbdata", "shop.dbdata"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{filepath.Join(dir, "shop.dbdata.enc"), filepath.Join(dir, "shop_orders.dbdata.enc")}
	for _, tables := range [][]schema.Table{nil, {{Name: "orders"}, {Name: "items"}}} {
		got, err := discoverPortableDataFiles(want[0], tables)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("tables %v: got %v, %v", tables, got, err)
		}
	}
}

func TestDecryptCommand(t *testing.T) {
	pub, priv := keyPair(t)
	enc := encryptFile(t, writeFile(t, "a.sql", []byte("INSERT 1;\n")), pub)
	out := filepath.Join(t.TempDir(), "plain.sql")
	if err := run([]string{"decrypt", enc, "--decrypt-key=" + priv, "-o=" + out}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	if info, _ := os.Stat(out); string(b) != "INSERT 1;\n" || info.Mode().Perm() != 0o600 {
		t.Errorf("got %q, mode %v", b, info.Mode())
	}
	if err := run([]string{"decrypt", enc, "--decrypt-key=" + priv, "-o=" + enc}); exitcode.Of(err) != exitcode.Usage {
		t.Errorf("writing over the encrypted file: %v", err)
	}
	if err := run([]string{"decrypt", enc}); exitcode.Of(err) != exitcode.Usage {
		t.Errorf("no key: %v", err)
	}

	// Of an altered file not one byte is written, though its first
	// chunk is good.
	big := encryptFile(t, writeFile(t, "b.sql", bytes.Repeat([]byte("x"), 200_000)), pub)
	sealed, _ := os.ReadFile(big)
	sealed[len(sealed)-1] ^= 1
	bad := writeFile(t, "bad.sql.enc", sealed)
	var err error
	if got := captureStdout(t, func() { err = run([]string{"decrypt", "--decrypt-key=" + priv, bad}) }); got != "" || exitcode.Of(err) != exitcode.Archive {
		t.Errorf("altered: %d bytes written, %v", len(got), err)
	}
}

type fixedProfiler struct{ sum string }

func (p fixedProfiler) ProfileTable(context.Context, *config.Config, string, string, bool) (int64, string, error) {
	return 5, p.sum, nil
}

// The checksums of an encrypted dump are readable only with a key.
func TestSealedChecksums(t *testing.T) {
	resetOutcome(t)
	pubPath, privPath := keyPair(t)
	pub, _ := envelope.LoadPublicKey(pubPath)
	priv, _ := envelope.LoadPrivateKey(privPath)
	dir := t.TempDir()
	rep := &report.Run{Engine: "postgres"}
	rep.EncryptedTo([]*envelope.PublicKey{pub})
	rep.AddRows("shop", "public.t", 5, true)
	rep.SetChecksum("shop", "public.t", "sum:12345678")

	// The JSON result of a run that failed before the manifest was written.
	outcome.command, outcome.rep = "dump", rep
	js, _ := json.Marshal(buildResult(nil, time.Unix(1, 0), time.Unix(2, 0), errors.New("x")))
	if bytes.Contains(js, []byte("12345678")) {
		t.Error("the JSON result shows the checksum")
	}

	path := filepath.Join(dir, "m.manifest.json")
	if err := rep.Finish(path, time.Unix(2, 0)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); bytes.Contains(b, []byte("12345678")) || !bytes.Contains(b, []byte("sealed_checksums")) {
		t.Errorf("manifest: %s", b)
	}

	m, err := report.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{DatabaseType: config.Postgres}
	var out bytes.Buffer
	if n := compareTables(context.Background(), &out, fixedProfiler{"sum:other"}, cfg, m, &verifyArgs{}, true); n != 0 || !strings.Contains(out.String(), "checksums not compared") {
		t.Errorf("without a key: %d failures, %s", n, out.String())
	}
	va := &verifyArgs{Manifest: path, Key: priv}
	if n := verifyEncrypted(io.Discard, va, m); n != 0 {
		t.Errorf("verifyEncrypted: %d failures", n)
	}
	if n := compareTables(context.Background(), io.Discard, fixedProfiler{"sum:12345678"}, cfg, m, va, true); n != 0 {
		t.Errorf("the right checksum: %d failures", n)
	}
	if n := compareTables(context.Background(), io.Discard, fixedProfiler{"sum:other"}, cfg, m, va, true); n != 1 {
		t.Errorf("another checksum: %d failures, want 1", n)
	}
}
