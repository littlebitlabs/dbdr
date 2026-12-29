package main

import (
	"archive/zip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/store"
)

// Issue #36 at the level of the commands. The servers' part is in the
// integration cases resume-dump and resume-restore.

// fakeResumable makes the fake engine dump three tables of each database
// into a real archive. It fails in the middle of the table *failAt names,
// and appends each table it reads to *read.
func fakeResumable(t *testing.T, failAt *string, read *[]string) {
	t.Helper()
	resetFake(t)
	resetOutcome(t)
	resume.SaveAlways()
	t.Cleanup(func() { fakeNative = nil; store.Suspend() })
	fakeNative = func(ctx context.Context, zipPath string, cfg *config.Config) ([]string, error) {
		a, err := compress.CreateArchive(zipPath, cfg, formatver.Current)
		if err != nil {
			return nil, err
		}
		for _, name := range []string{"t1", "t2", "t3"} {
			if cfg.Resume.Finished(cfg.Database, name) != nil {
				continue
			}
			full := cfg.Database + "/" + name
			*read = append(*read, full)
			w, err := a.Entry(full + ".native")
			if err != nil {
				return nil, err
			}
			cfg.Report.Begin(cfg.Database, name)
			if _, err := w.Write([]byte("rows of " + full)); err != nil {
				return nil, err
			}
			if full == *failAt {
				_ = a.Abort()
				return nil, errors.New("server went away")
			}
			cfg.Report.End(cfg.Database, name, 1)
			if err := a.EndEntry(); err != nil {
				return nil, err
			}
			if err := a.TableDone(ctx, cfg.Database, name, resume.Finished{}); err != nil {
				return nil, err
			}
		}
		return []string{"t1", "t2", "t3"}, a.Close()
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestDumpResumed(t *testing.T) {
	var failAt string
	var read []string
	fakeResumable(t, &failAt, &read)
	pub, priv := keyPair(t)
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "state")
	out := filepath.Join(dir, "d.zip")
	args := []string{"-e=mysql", "-un=u", "-db=a,b", "--only=data", "-fmt=native", "-o=" + out, "--encrypt-to=" + pub, "--resume=" + state}

	failAt = "b/t2"
	err := run(args)
	if err == nil || !strings.Contains(err.Error(), "4 table(s)") || !strings.Contains(err.Error(), "same command again") {
		t.Fatalf("the interrupted run: %v", err)
	}
	if got, want := names(t, dir), []string{"d_a.zip.enc.partial", "d_b.zip.enc.partial"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
	// Neither restore nor verify takes a file that is not finished.
	err = runRestore([]string{"-e=mysql", "-un=u", "-d=" + filepath.Join(dir, "d_a.zip.enc.partial"), "--decrypt-key=" + priv})
	if err == nil || !strings.Contains(err.Error(), "partial") {
		t.Errorf("restore of a partial file: %v", err)
	}

	failAt = "b/t3" // interrupted a second time
	if err := run(args); err == nil {
		t.Fatal("the second run succeeded")
	}
	failAt, read = "", nil
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(read, []string{"b/t3"}) {
		t.Errorf("the last run read %v", read)
	}
	if got, want := names(t, dir), []string{"d.zip.manifest.json", "d_a.zip.enc", "d_b.zip.enc"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("files %v, want %v", got, want)
	}
	if left := names(t, filepath.Dir(state)); len(left) > 0 {
		t.Errorf("left beside the state: %v", left)
	}
	said := captureStdout(t, func() {
		if err := runVerify([]string{out + ".manifest.json", "--decrypt-key=" + priv}); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(said, "2 file(s)") {
		t.Errorf("verify said %s", said)
	}
	rep := outcome.rep
	if len(rep.Databases) != 2 || len(rep.Databases[0].Tables) != 3 || len(rep.Databases[1].Tables) != 3 || len(rep.Resumed) != 2 || rep.Encryption.Container != 2 {
		t.Errorf("manifest: %+v", rep)
	}
	for _, db := range []string{"a", "b"} {
		plain := filepath.Join(t.TempDir(), "p.zip")
		data := captureStdout(t, func() {
			if err := runDecrypt([]string{"--decrypt-key=" + priv, filepath.Join(dir, "d_"+db+".zip.enc")}); err != nil {
				t.Error(err)
			}
		})
		if err := os.WriteFile(plain, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		zr, err := zip.OpenReader(plain)
		if err != nil {
			t.Fatal(err)
		}
		if len(zr.File) != 3 {
			t.Errorf("%s: %d entries", db, len(zr.File))
		}
		zr.Close()
	}
}

// A run that finished no table leaves nothing, as one without --resume.
func TestDumpResumeNothingFinished(t *testing.T) {
	failAt := "a/t1"
	var read []string
	fakeResumable(t, &failAt, &read)
	dir := t.TempDir()
	err := run([]string{"-e=mysql", "-un=u", "-db=a", "--only=data", "-fmt=native", "-o=" + filepath.Join(dir, "d.zip"), "--resume=" + filepath.Join(dir, "state")})
	if err == nil || strings.Contains(err.Error(), "again") {
		t.Errorf("%v", err)
	}
	if left := names(t, dir); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// The state is deleted at the end, so it cannot be a file of the dump.
func TestResumeFileIsNotTheDump(t *testing.T) {
	var failAt string
	var read []string
	fakeResumable(t, &failAt, &read)
	dir := t.TempDir()
	for _, state := range []string{"d.zip", "d.zip.partial", "d.zip.manifest.json"} {
		err := run([]string{"-e=mysql", "-un=u", "-db=a", "--only=data", "-fmt=native", "-o=" + filepath.Join(dir, "d"), "--resume=" + filepath.Join(dir, ".", state)})
		if exitcode.Of(err) != exitcode.Usage {
			t.Errorf("--resume=%s: %v", state, err)
		}
		if left := names(t, dir); len(left) > 0 {
			t.Errorf("--resume=%s left %v", state, left)
		}
	}
}

func TestResumeUsage(t *testing.T) {
	resetFake(t)
	base := []string{"-e=mysql", "-un=u", "-db=a", "--resume=x"}
	for _, more := range [][]string{
		{"-o=y"},
		{"-o=y", "--only=schema"},
		{"-o=y", "--only=data", "-fmt=portable", "--compress=gzip"},
		{"-o=y", "--only=data", "-fmt=native", "--dry-run"},
		{"--only=data", "-fmt=native"},
		{"-o=y", "--only=data", "-fmt=native", "--resume=s3://b/x"},
	} {
		if err := run(append(append([]string{}, base...), more...)); err == nil || !strings.Contains(err.Error(), "--resume") {
			t.Errorf("%v: %v", more, err)
		}
	}
	for _, more := range [][]string{{"--append"}, {"--dry-run"}, {"--resume=s3://b/x"}} {
		if err := runRestore(append([]string{"-e=mysql", "-un=u", "-d=y.zip", "--resume=x"}, more...)); err == nil || !strings.Contains(err.Error(), "--resume") {
			t.Errorf("restore %v: %v", more, err)
		}
	}
}
