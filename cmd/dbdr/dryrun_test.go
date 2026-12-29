package main

import (
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/disk"
	"github.com/littlebitlabs/dbdr/internal/dumper"
)

func TestDiskCheck(t *testing.T) {
	const mib = 1 << 20
	est := dumper.DumpEstimate{DataBytes: 100 * mib, SpoolBytes: 10 * mib, Tables: 3}
	for _, tc := range []struct {
		name   string
		cfg    config.Config
		free   int64
		status string
		has    string
	}{
		{"room for all", config.Config{Format: config.FormatNative, Compression: config.CompressionNone}, 200 * mib, dumper.CheckOK, "spool file of up to 10.0 MiB"},
		{"too little, uncompressed", config.Config{Format: config.FormatNative, Compression: config.CompressionNone}, 105 * mib, dumper.CheckFail, "105.0 MiB free"},
		{"too little, compressed", config.Config{Format: config.FormatNative, Compression: config.CompressionZip}, 50 * mib, dumper.CheckNote, "depends on how well the data compresses"},
		{"not even the spool", config.Config{Format: config.FormatNative, Compression: config.CompressionZip}, 5 * mib, dumper.CheckFail, "does not hold even the spool file"},
		{"sql", config.Config{Format: config.FormatSQL, Compression: config.CompressionNone}, 111 * mib, dumper.CheckOK, "as SQL text it is usually larger"},
		{"sql has a spool", config.Config{Format: config.FormatSQL, Compression: config.CompressionNone}, 101 * mib, dumper.CheckFail, "spool file of up to 10.0 MiB"},
		{"portable has none", config.Config{Format: config.FormatPortable, Compression: config.CompressionNone}, 101 * mib, dumper.CheckOK, "101.0 MiB free"},
		{"schema only", config.Config{Format: config.FormatSQL, SchemaOnly: true}, 1, dumper.CheckOK, "writes no table data"},
	} {
		c := diskCheck(&tc.cfg, est, tc.free, "/backups")
		if c.Status != tc.status || !strings.Contains(c.Detail, tc.has) || c.Name != "disk" {
			t.Errorf("%s: %+v, want %s containing %q", tc.name, c, tc.status, tc.has)
		}
	}
}

func TestDiskFree(t *testing.T) {
	free, err := disk.Free(t.TempDir())
	if err != nil || free <= 0 {
		t.Errorf("diskFree: %d, %v", free, err)
	}
	if _, err := disk.Free("/no/such/dir/anywhere"); err == nil {
		t.Error("a directory that does not exist must be an error")
	}
}

func TestHuman(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB", 5 << 30: "5.0 GiB"} {
		if got := human(n); got != want {
			t.Errorf("human(%d) = %q, want %q", n, got, want)
		}
	}
}
