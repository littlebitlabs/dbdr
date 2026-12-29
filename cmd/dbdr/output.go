package main

import (
	"io"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// openOutput creates the dump's output file at path, streaming through a
// compressor per compression and encrypting to the keys in to, if any.
// See internal/compress for details.
func openOutput(path string, compression config.Compression, to []*envelope.PublicKey) (io.WriteCloser, string, error) {
	return compress.Open(path, compression, to...)
}

// ensureExt appends ext to path if it doesn't already end with it.
func ensureExt(path, ext string) string {
	return compress.EnsureExt(path, ext)
}

// perDatabasePath inserts "_<database>" before base's extension, so
// per-database output files derived from either a user-supplied --output
// or the computed default both get a distinct, self-describing name.
func perDatabasePath(base, database string) string {
	return compress.InsertSuffix(base, safe.FilePart(database))
}
