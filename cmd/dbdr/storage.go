package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/store"
)

// useStorage sets up object storage if the command names an object.
func useStorage(ctx context.Context, o *store.Options) (*store.S3, error) {
	if o == nil {
		return nil, nil
	}
	s, err := store.NewS3(ctx, *o)
	if err != nil {
		return nil, err
	}
	store.Use(s)
	return s, nil
}

// interruptible returns a context that an interrupt or a SIGTERM ends, so
// that a run can take back what it began. A second signal ends the
// process as usual.
func interruptible() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

// setPartSize fits the size of the upload parts to the largest database
// of the run. One object holds a database at most.
func setPartSize(ctx context.Context, s *store.S3, d dumper.Dumper, cfg *config.Config) {
	pf, ok := d.(dumper.Preflighter)
	if !ok || cfg.S3.PartSize != 0 || cfg.SchemaOnly {
		return
	}
	var largest int64
	for _, name := range cfg.Databases {
		one := *cfg
		one.Database, one.Report = name, nil
		if _, est, err := pf.PreflightDump(ctx, &one); err == nil {
			largest = max(largest, est.DataBytes)
		}
	}
	// As SQL text, or in a format without the server's compression, the
	// data can be several times the size the server reports.
	n := store.PartSizeFor(largest * 4)
	s.SetPartSize(n)
	if n > store.DefaultPartSize {
		fmt.Fprintf(safe.Stderr, "uploading in parts of %s (two are held in memory; --s3-part-size sets another size)\n", human(n))
	}
}

// rollback gives up the objects of a run that failed.
func rollback() {
	for _, l := range store.Rollback() {
		fmt.Fprintf(safe.Stderr, "warning: left behind: %s\n", l)
	}
}

// wrote reports whether the run wrote the file at path.
func wrote(cfg *config.Config, path string) bool {
	if cfg.Resume != nil {
		return cfg.Resume.Wrote(path)
	}
	if store.IsRemote(path) {
		_, _, ok := store.Uploaded(path)
		return ok
	}
	_, err := os.Stat(path)
	return err == nil
}
