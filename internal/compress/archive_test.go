package compress

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/store"
)

func TestMain(m *testing.M) {
	resume.SaveAlways()
	os.Exit(m.Run())
}

func stopClock(t *testing.T) {
	at := time.Date(2026, 12, 29, 10, 20, 30, 0, time.UTC)
	clock = func() time.Time { return at }
	t.Cleanup(func() { clock = time.Now })
}

func entryContent(i int) []byte {
	return bytes.Repeat([]byte(fmt.Sprintf("row of table %d, ", i)), i*5000)
}

func openState(t *testing.T, path string) *resume.Dump {
	t.Helper()
	d, err := resume.OpenDump(path, "test", time.Now(), resume.Settings{"output": "x"})
	if err != nil {
		t.Fatal(err)
	}
	d.SetReport(&report.Run{})
	return d
}

var errKilled = errors.New("killed")

// writeArchive writes an archive of tables entries. With stopAt >= 0 it
// stops in the middle of that entry.
func writeArchive(path string, cfg *config.Config, tables, stopAt int) error {
	a, err := CreateArchive(path, cfg)
	if err != nil {
		return err
	}
	for i := range tables {
		name := fmt.Sprintf("t%d", i)
		if cfg.Resume.Finished("db", name) != nil {
			continue
		}
		w, err := a.Entry("db/" + name + ".native")
		if err != nil {
			return err
		}
		data := entryContent(i)
		if i == stopAt {
			_, _ = w.Write(data[:len(data)/2])
			return errKilled
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		if err := a.EndEntry(); err != nil {
			return err
		}
		if err := a.TableDone(context.Background(), "db", name, resume.Finished{Shape: "s"}); err != nil {
			return err
		}
	}
	return a.Close()
}

func checkArchive(t *testing.T, path string, tables int) {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if len(zr.File) != tables {
		t.Fatalf("%d entries, want %d", len(zr.File), tables)
	}
	for i, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, entryContent(i)) {
			t.Errorf("%s: %d bytes, %v", f.Name, len(got), err)
		}
	}
}

// An archive that was interrupted in any entry, and taken up by a new
// process, is byte for byte the one written without an interruption.
func TestArchiveResumed(t *testing.T) {
	stopClock(t)
	for _, comp := range []config.Compression{config.CompressionNone, config.CompressionZip} {
		dir := t.TempDir()
		plain := filepath.Join(dir, "plain.zip")
		if err := writeArchive(plain, &config.Config{Compression: comp}, 5, -1); err != nil {
			t.Fatal(err)
		}
		checkArchive(t, plain, 5)
		want, _ := os.ReadFile(plain)

		out, state := filepath.Join(dir, "resumed.zip"), filepath.Join(dir, "state")
		for stop := range 5 {
			cfg := &config.Config{Compression: comp, Resume: openState(t, state)}
			if err := writeArchive(out, cfg, 5, stop); !errors.Is(err, errKilled) {
				t.Fatal(err)
			}
			// Killed: nothing is closed or saved. What came after the last
			// table must not matter.
			f, err := os.OpenFile(out+store.Partial, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = f.Write([]byte("half a table"))
			_ = f.Close()
			if _, err := os.Stat(out); err == nil {
				t.Fatal("the archive has its name before it is whole")
			}
			resume.Forget(cfg.Resume)
			store.Suspend()
		}
		cfg := &config.Config{Compression: comp, Resume: openState(t, state)}
		if err := writeArchive(out, cfg, 5, -1); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Resume.AllWritten(); err != nil {
			t.Fatal(err)
		}
		if err := store.Commit(); err != nil {
			t.Fatal(err)
		}
		cfg.Resume.Succeed()
		store.Suspend()
		got, _ := os.ReadFile(out)
		if !bytes.Equal(got, want) {
			t.Errorf("%s: the resumed archive has %d bytes and differs from the plain one of %d", comp, len(got), len(want))
		}
		left, _ := filepath.Glob(filepath.Join(dir, "*"))
		if len(left) != 2 {
			t.Errorf("left behind: %v", left)
		}
	}
}

// The files of a portable dump that was interrupted after each table.
func TestRowFilesResumed(t *testing.T) {
	cols := []schema.Column{{Name: "n", Type: schema.Type{Kind: schema.KindInt, Width: 64}}}
	dir := t.TempDir()
	base, state := filepath.Join(dir, "d.dbdata"), filepath.Join(dir, "state")
	small, large := []string{"a", "b", "c"}, []string{"X", "Y"}

	// run writes tables until limit of them are done in this run.
	run := func(limit int) (files []string, whole bool) {
		cfg := &config.Config{Resume: openState(t, state)}
		defer func() { resume.Forget(cfg.Resume); store.Suspend() }()
		r := NewRowFiles(base, cfg)
		n := 0
		one := func(name string, pw *portable.Writer) bool {
			if n == limit {
				return false
			}
			n++
			for _, err := range []error{pw.WriteTable(name, cols), pw.WriteRow(cols, []any{int64(7)}), pw.EndTable()} {
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.TableDone(context.Background(), "db", name, resume.Finished{}); err != nil {
				t.Fatal(err)
			}
			return true
		}
		for _, name := range small {
			if f := cfg.Resume.Finished("db", name); f != nil {
				r.Skip(f)
				continue
			}
			pw, err := r.Small()
			if err != nil || pw == nil {
				t.Fatal(pw, err)
			}
			if !one(name, pw) {
				return nil, false
			}
		}
		if n == limit && limit > 0 {
			return nil, false // killed after the last small table
		}
		if err := r.SmallDone(); err != nil {
			t.Fatal(err)
		}
		for _, name := range large {
			if f := cfg.Resume.Finished("db", name); f != nil {
				r.Skip(f)
				continue
			}
			pw, err := r.Large(name)
			if err != nil {
				t.Fatal(err)
			}
			if !one(name, pw) {
				return nil, false
			}
		}
		if err := cfg.Resume.AllWritten(); err != nil {
			t.Fatal(err)
		}
		if err := store.Commit(); err != nil {
			t.Fatal(err)
		}
		return r.Files(), true
	}
	var files []string
	for i := 0; ; i++ {
		var whole bool
		if files, whole = run(1); whole {
			break
		}
		if i > 10 {
			t.Fatal("no progress")
		}
	}
	if len(files) != 3 {
		t.Fatalf("files: %v", files)
	}
	var got []string
	for _, p := range files {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		pr := portable.NewReader(f)
		for {
			name, cols, ok, err := pr.NextTable()
			if err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			if !ok {
				break
			}
			row, ok, err := pr.NextRow(cols)
			if err != nil || !ok || row[0] != int64(7) {
				t.Fatalf("%s: %v %v %v", name, row, ok, err)
			}
			if _, ok, _ := pr.NextRow(cols); ok {
				t.Fatalf("%s: a second row", name)
			}
			got = append(got, name)
		}
		f.Close()
	}
	if fmt.Sprint(got) != "[a b c X Y]" {
		t.Errorf("tables: %v", got)
	}
}
