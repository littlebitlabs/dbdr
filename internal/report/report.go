// Package report is the record of one dump: which dbdr and server took
// it, when, which tables it holds and how many rows of each, what was
// left out, and which files it wrote, each with its size and SHA-256.
//
// A dump collects it as it goes and writes it beside its files as the
// manifest (issue #21). `dbdr verify` reads it back.
package report

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/littlebitlabs/dbdr/internal/envelope"
)

// ManifestVersion is the version of the manifest's own layout.
const ManifestVersion = 1

// ManifestSuffix is appended to a dump's output path to name its
// manifest.
const ManifestSuffix = ".manifest.json"

// Table is one table of a dump.
type Table struct {
	Name string `json:"name"`
	Rows int64  `json:"rows"`
	// RowsExact is true when Rows counts the rows that are in the dump:
	// dbdr counted them as it wrote them, or the server reported them
	// for the very statements that produced the data. It is false when
	// Rows comes from a count taken before the table was read (the
	// ClickHouse native format, which dbdr copies without decoding): on
	// a table that is being written to, the dump can then hold a few
	// rows more or fewer.
	RowsExact bool `json:"rows_exact"`
	// Checksum is a checksum of the table's content, computed by the
	// server (--manifest-checksums). Empty if it was not asked for.
	Checksum string `json:"checksum,omitempty"`
	// Bytes is the size of the table's data as dbdr wrote it, before any
	// compression of the output file.
	Bytes int64 `json:"bytes"`
	// DurationMS is how long reading and writing the table took.
	DurationMS int64 `json:"duration_ms"`

	begun time.Time
}

// Counter counts the bytes written through it.
type Counter struct {
	W io.Writer
	N int64
}

func (c *Counter) Write(p []byte) (int, error) {
	n, err := c.W.Write(p)
	c.N += int64(n)
	return n, err
}

// Begin marks the moment work on a table starts.
func (r *Run) Begin(database, table string) {
	if r != nil {
		r.database(database).table(table).begun = time.Now()
	}
}

// End records the bytes written for a table and the time since Begin.
func (r *Run) End(database, table string, bytes int64) {
	if r == nil {
		return
	}
	t := r.database(database).table(table)
	t.Bytes += bytes
	if !t.begun.IsZero() {
		t.DurationMS += time.Since(t.begun).Milliseconds()
		t.begun = time.Time{}
	}
}

// Database is one database of a dump.
type Database struct {
	Name   string  `json:"name"`
	Tables []Table `json:"tables"`
	// LeftOut names what the source has and the dump does not hold:
	// tables left out by --include-table/--exclude-table, and, on
	// Postgres, the kinds of object a schema dump does not write.
	LeftOut []string `json:"left_out,omitempty"`
}

// File is one file a dump wrote. Path is relative to the manifest.
type File struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// Encryption says how a dump's files are encrypted (issue #28).
type Encryption struct {
	Container int    `json:"container_version"`
	Cipher    string `json:"cipher"`
	// KeyIDs are the public keys; any one of the private keys decrypts.
	KeyIDs []string `json:"key_ids"`
}

// Run is the record of one dump. A nil *Run records nothing, so code
// that reports to it need not ask whether anyone is listening.
type Run struct {
	ManifestVersion int        `json:"manifest_version"`
	DbdrVersion     string     `json:"dbdr_version"`
	Engine          string     `json:"engine"`
	ServerVersion   string     `json:"server_version,omitempty"`
	Format          string     `json:"format"`
	FormatVersion   int        `json:"format_version"`
	Only            string     `json:"only,omitempty"`
	Started         time.Time  `json:"started"`
	Finished        time.Time  `json:"finished"`
	Databases       []Database `json:"databases"`
	Files           []File     `json:"files"`

	// Encryption is set if the files are encrypted. File sizes and
	// hashes are then those of the encrypted files.
	Encryption *Encryption `json:"encryption,omitempty"`
	// SealedChecksums is the tables' checksums, encrypted to the same
	// keys. A checksum of a small table's content lets a reader test a
	// guess at it, so an encrypted dump does not show them.
	SealedChecksums []byte `json:"sealed_checksums,omitempty"`

	to    []*envelope.PublicKey
	paths []string // files as written, before they are hashed
}

func (r *Run) database(name string) *Database {
	for i := range r.Databases {
		if r.Databases[i].Name == name {
			return &r.Databases[i]
		}
	}
	r.Databases = append(r.Databases, Database{Name: name, Tables: []Table{}})
	return &r.Databases[len(r.Databases)-1]
}

func (d *Database) table(name string) *Table {
	for i := range d.Tables {
		if d.Tables[i].Name == name {
			return &d.Tables[i]
		}
	}
	d.Tables = append(d.Tables, Table{Name: name, RowsExact: true})
	return &d.Tables[len(d.Tables)-1]
}

// EncryptedTo records that every file of the dump is encrypted to keys.
// None records nothing.
func (r *Run) EncryptedTo(keys []*envelope.PublicKey) {
	if r == nil || len(keys) == 0 {
		return
	}
	r.to = keys
	r.Encryption = &Encryption{Container: envelope.Version, Cipher: envelope.Cipher}
	for _, k := range keys {
		if !slices.Contains(r.Encryption.KeyIDs, k.ID()) {
			r.Encryption.KeyIDs = append(r.Encryption.KeyIDs, k.ID())
		}
	}
}

// sealChecksums moves the tables' checksums into SealedChecksums.
func (r *Run) sealChecksums() error {
	sums := map[string]map[string]string{}
	for i := range r.Databases {
		d := &r.Databases[i]
		for j := range d.Tables {
			t := &d.Tables[j]
			if t.Checksum == "" {
				continue
			}
			if sums[d.Name] == nil {
				sums[d.Name] = map[string]string{}
			}
			sums[d.Name][t.Name] = t.Checksum
			t.Checksum = ""
		}
	}
	if len(sums) == 0 {
		return nil
	}
	plain, err := json.Marshal(sums)
	if err != nil {
		return err
	}
	r.SealedChecksums, err = envelope.Seal(plain, r.to)
	return err
}

// UnsealChecksums puts the sealed checksums back into the tables.
func (r *Run) UnsealChecksums(key *envelope.PrivateKey) error {
	if len(r.SealedChecksums) == 0 {
		return nil
	}
	plain, err := envelope.Unseal("the manifest's sealed_checksums", r.SealedChecksums, key)
	if err != nil {
		return err
	}
	var sums map[string]map[string]string
	if err := json.Unmarshal(plain, &sums); err != nil {
		return fmt.Errorf("the manifest's sealed_checksums: %w", err)
	}
	for i := range r.Databases {
		d := &r.Databases[i]
		for j := range d.Tables {
			if sum := sums[d.Name][d.Tables[j].Name]; sum != "" {
				d.Tables[j].Checksum = sum
			}
		}
	}
	return nil
}

// StartDatabase records that database is part of the dump, also if it
// turns out to hold no table.
func (r *Run) StartDatabase(database string) {
	if r != nil {
		r.database(database)
	}
}

// AddRows adds rows to a table's count, creating the table's entry. A
// table read in several pieces reports each piece. One inexact piece
// makes the table's count inexact.
func (r *Run) AddRows(database, table string, rows int64, exact bool) {
	if r == nil {
		return
	}
	t := r.database(database).table(table)
	t.Rows += rows
	t.RowsExact = t.RowsExact && exact
}

// SetChecksum records a table's server-computed checksum.
func (r *Run) SetChecksum(database, table, checksum string) {
	if r != nil {
		r.database(database).table(table).Checksum = checksum
	}
}

// AddLeftOut records things the source has and the dump does not hold.
func (r *Run) AddLeftOut(database string, items ...string) {
	if r == nil || len(items) == 0 {
		return
	}
	d := r.database(database)
	for _, it := range items {
		seen := false
		for _, have := range d.LeftOut {
			if have == it {
				seen = true
				break
			}
		}
		if !seen {
			d.LeftOut = append(d.LeftOut, it)
		}
	}
}

// Tables returns a copy of the tables recorded for database so far.
func (r *Run) Tables(database string) []Table {
	if r == nil {
		return nil
	}
	return append([]Table(nil), r.database(database).Tables...)
}

// AddFile records a file the dump wrote. It is hashed by Finish.
func (r *Run) AddFile(path string) {
	if r != nil && path != "" {
		r.paths = append(r.paths, path)
	}
}

// Paths returns the files recorded so far.
func (r *Run) Paths() []string {
	if r == nil {
		return nil
	}
	return append([]string(nil), r.paths...)
}

// HashFile returns a file's size and SHA-256.
func HashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// Finish hashes every recorded file, sorts the tables, and writes the
// manifest to manifestPath, readable by its owner only. File paths are
// stored relative to the manifest, so the dump can be moved as a whole.
func (r *Run) Finish(manifestPath string, finished time.Time) error {
	r.ManifestVersion = ManifestVersion
	r.Finished = finished
	dir := filepath.Dir(manifestPath)

	r.Files = make([]File, 0, len(r.paths))
	for _, p := range r.paths {
		n, sum, err := HashFile(p)
		if err != nil {
			return fmt.Errorf("manifest: read %s: %w", p, err)
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			rel = p
		}
		r.Files = append(r.Files, File{Path: filepath.ToSlash(rel), Bytes: n, SHA256: sum})
	}
	for i := range r.Databases {
		d := &r.Databases[i]
		sort.Slice(d.Tables, func(a, b int) bool { return d.Tables[a].Name < d.Tables[b].Name })
	}

	if len(r.to) > 0 {
		if err := r.sealChecksums(); err != nil {
			return fmt.Errorf("manifest: %w", err)
		}
	}

	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp := manifestPath + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	if err := os.Rename(tmp, manifestPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}

// Load reads a manifest.
func Load(manifestPath string) (*Run, error) {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	var r Run
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("parse %s: %w", manifestPath, err)
	}
	if r.ManifestVersion < 1 {
		return nil, fmt.Errorf("%s is not a dbdr manifest (no manifest_version)", manifestPath)
	}
	if r.ManifestVersion > ManifestVersion {
		return nil, fmt.Errorf("%s has manifest version %d, written by dbdr %s; this dbdr reads versions up to %d", manifestPath, r.ManifestVersion, r.DbdrVersion, ManifestVersion)
	}
	return &r, nil
}

// VerifyFiles checks every file the manifest lists against the file on
// disk beside it, and returns one line per problem: a missing file, one
// of another size (truncated or grown), one whose content changed.
func (r *Run) VerifyFiles(manifestPath string) []string {
	dir := filepath.Dir(manifestPath)
	var problems []string
	for _, f := range r.Files {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		info, err := os.Stat(p)
		switch {
		case os.IsNotExist(err):
			problems = append(problems, fmt.Sprintf("%s: missing", f.Path))
			continue
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", f.Path, err))
			continue
		case info.Size() < f.Bytes:
			problems = append(problems, fmt.Sprintf("%s: truncated: %d bytes, the manifest says %d", f.Path, info.Size(), f.Bytes))
			continue
		case info.Size() > f.Bytes:
			problems = append(problems, fmt.Sprintf("%s: changed: %d bytes, the manifest says %d", f.Path, info.Size(), f.Bytes))
			continue
		}
		_, sum, err := HashFile(p)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", f.Path, err))
		} else if sum != f.SHA256 {
			problems = append(problems, fmt.Sprintf("%s: changed: same size, but its SHA-256 is %s and the manifest says %s", f.Path, sum, f.SHA256))
		}
	}
	return problems
}
