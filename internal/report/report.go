// Package report is the record of one dump: which dbdr and server took
// it, when, which tables it holds and how many rows of each, what was
// left out, and which files it wrote, each with its size and SHA-256.
//
// A dump collects it as it goes and writes it beside its files as the
// manifest (issue #21). `dbdr verify` reads it back.
package report

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// ManifestVersion is the version of the manifest's own layout.
const ManifestVersion = 1

// LargeObjectsVersion is that of a manifest with large objects (bug 0033).
// An older dbdr does not look at the format version in verify and --base: it
// would call such a dump verified, and make an increment without them.
const LargeObjectsVersion = 2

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
	// SealedChecksum is the checksum encrypted to the dump's keys, in an
	// encrypted dump made with --resume.
	SealedChecksum []byte `json:"sealed_checksum,omitempty"`
	// Definition, Fingerprint and Partitions are what an increment on top
	// of this dump compares the table with (issue #35). Fingerprint is a
	// PostgreSQL table's, Partitions are a ClickHouse table's.
	Definition  string      `json:"definition,omitempty"`
	Fingerprint string      `json:"fingerprint,omitempty"`
	Partitions  []Partition `json:"partitions,omitempty"`
	// Held says how much of the table an increment holds: "none" if it
	// did not change, "partitions" if some did. Empty is all of it. Rows
	// and Checksum are of the whole table in any case.
	Held string `json:"held,omitempty"`
	// ExtensionRows is set for a table that a PostgreSQL extension makes: the
	// condition by which the extension says which rows are a user's, "" for
	// all of them. Rows and Checksum are of those rows.
	ExtensionRows *string `json:"extension_rows,omitempty"`
	// Bytes is the size of the table's data as dbdr wrote it, before any
	// compression of the output file.
	Bytes int64 `json:"bytes"`
	// DurationMS is how long reading and writing the table took.
	DurationMS int64 `json:"duration_ms"`

	begun    time.Time
	shape    string // see SetShape
	profiled bool   // SetProfile was called, with counted rows
	counted  int64
}

// Partition is a partition of a table and the fingerprint of what it
// held. No fingerprint means that it was being written to.
type Partition struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Values of Table.Held.
const (
	HeldNone       = "none"
	HeldPartitions = "partitions"
)

// Base names the dump an increment was made on top of.
type Base struct {
	DumpID   string `json:"dump_id"`
	Manifest string `json:"manifest"` // where it was, for a person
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
	// NotOneMoment is true for a PostgreSQL database whose tables were
	// read in several snapshots, because the dump was interrupted and
	// resumed (issue #36). Rows of two tables may then disagree.
	NotOneMoment bool `json:"not_one_moment,omitempty"`
	// LargeObjects is set if the dump holds the database's large objects,
	// or, with a count of 0, says that those of its base are gone.
	LargeObjects *LargeObjects `json:"large_objects,omitempty"`
}

// AskedLarge ends the line of LeftOut about large objects that a run was told
// to leave out.
const AskedLarge = " (--large-objects=none)"

// LargeObjects are the large objects of a PostgreSQL database, all of them as
// one: how many, and the bytes of their content.
type LargeObjects struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
	// Held is "none" in an increment whose base has the same. Count, Bytes
	// and Checksum are of what a restore of the chain gives.
	Held string `json:"held,omitempty"`
	// Checksum is of numbers and content (--manifest-checksums), computed by
	// dbdr; see package largeobject. SealedChecksum and Fingerprint are as
	// for a table. The fingerprint also covers owners, privileges and
	// comments.
	Checksum       string `json:"checksum,omitempty"`
	SealedChecksum []byte `json:"sealed_checksum,omitempty"`
	Fingerprint    string `json:"fingerprint,omitempty"`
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
	ManifestVersion int    `json:"manifest_version"`
	DbdrVersion     string `json:"dbdr_version"`
	// DumpID is random. An increment names its base by it.
	DumpID        string `json:"dump_id,omitempty"`
	Base          *Base  `json:"base,omitempty"`
	Engine        string `json:"engine"`
	ServerVersion string `json:"server_version,omitempty"`
	Format        string `json:"format"`
	FormatVersion int    `json:"format_version"`
	// EscapedNames: a PostgreSQL table's name is its key, with "." and "%"
	// in the schema written as %2E and %25 (see package tablekey). Not set
	// if no schema has one, or in a manifest from before v0.24.1.
	EscapedNames bool      `json:"escaped_names,omitempty"`
	Only         string    `json:"only,omitempty"`
	Started      time.Time `json:"started"`
	Finished     time.Time `json:"finished"`
	// Resumed is when an interrupted dump was gone on with.
	Resumed   []time.Time `json:"resumed,omitempty"`
	Databases []Database  `json:"databases"`
	Files     []File      `json:"files"`

	// Encryption is set if the files are encrypted. File sizes and
	// hashes are then those of the encrypted files.
	Encryption *Encryption `json:"encryption,omitempty"`
	// SealedChecksums is the tables' checksums, encrypted to the same
	// keys. A checksum of a small table's content lets a reader test a
	// guess at it, so an encrypted dump does not show them.
	SealedChecksums []byte `json:"sealed_checksums,omitempty"`

	// FingerprintKeyID recognises the --fingerprint-key.
	FingerprintKeyID string `json:"fingerprint_key_id,omitempty"`

	fpKey    []byte
	sealEach bool
	to       []*envelope.PublicKey
	paths    []string // files as written, before they are hashed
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
		if l := d.LargeObjects; l != nil && l.Checksum != "" {
			if sums[d.Name] == nil {
				sums[d.Name] = map[string]string{}
			}
			sums[d.Name][largeObjectsName] = l.Checksum
			l.Checksum = ""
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

// largeObjectsName stands for the large objects where checksums are sealed by
// table. No table's name is empty.
const largeObjectsName = ""

// unsealOne opens a sealed_checksum. The table's name is sealed with it, so
// that one table's cannot be put in the place of another's.
func unsealOne(database, name, what string, sealed []byte, key *envelope.PrivateKey) (string, error) {
	plain, err := envelope.Unseal("the manifest's sealed_checksum of "+what, sealed, key)
	if err != nil {
		return "", err
	}
	sum, ok := strings.CutPrefix(string(plain), database+"\x00"+name+"\x00")
	if !ok {
		return "", fmt.Errorf("the manifest's sealed_checksum of %s belongs to another table", what)
	}
	return sum, nil
}

// UnsealChecksums puts the sealed checksums back into the tables.
func (r *Run) UnsealChecksums(key *envelope.PrivateKey) error {
	for i := range r.Databases {
		d := &r.Databases[i]
		for j := range d.Tables {
			t := &d.Tables[j]
			if len(t.SealedChecksum) == 0 {
				continue
			}
			var err error
			if t.Checksum, err = unsealOne(d.Name, t.Name, t.Name, t.SealedChecksum, key); err != nil {
				return err
			}
		}
		if l := d.LargeObjects; l != nil && len(l.SealedChecksum) > 0 {
			var err error
			if l.Checksum, err = unsealOne(d.Name, largeObjectsName, "the large objects", l.SealedChecksum, key); err != nil {
				return err
			}
		}
	}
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
		if sum := sums[d.Name][largeObjectsName]; sum != "" && d.LargeObjects != nil {
			d.LargeObjects.Checksum = sum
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
func (r *Run) SetChecksum(database, table, checksum string) error {
	if r == nil {
		return nil
	}
	t := r.database(database).table(table)
	// The checksum is of the table's content. Under no key its hash would
	// let a reader of the manifest of an encrypted dump test a guess.
	if t.shape != "" && (len(r.to) == 0 || r.fpKey != nil) {
		t.Fingerprint = keyed(r.fpKey, database, table, t.shape, checksum)
	}
	if r.sealEach && len(r.to) > 0 {
		var err error
		t.SealedChecksum, err = envelope.Seal([]byte(database+"\x00"+table+"\x00"+checksum), r.to)
		return err
	}
	t.Checksum = checksum
	return nil
}

// SetLargeObjects records the large objects of a database. checksum is empty
// if it was not asked for; meta identifies what is not content (see
// largeobject.ListWriter.Meta).
func (r *Run) SetLargeObjects(database string, l LargeObjects, checksum, meta string) error {
	if r == nil {
		return nil
	}
	if checksum != "" {
		l.Checksum, l.Fingerprint = checksum, r.LargeObjectsFingerprint(database, checksum, meta)
	}
	if checksum != "" && r.sealEach && len(r.to) > 0 {
		var err error
		if l.SealedChecksum, err = envelope.Seal([]byte(database+"\x00"+largeObjectsName+"\x00"+checksum), r.to); err != nil {
			return err
		}
		l.Checksum = ""
	}
	r.database(database).LargeObjects = &l
	return nil
}

// LargeObjectsFingerprint is what an increment compares, or "" if this
// manifest may not have one: see SetChecksum.
func (r *Run) LargeObjectsFingerprint(database, checksum, meta string) string {
	if r == nil || len(r.to) > 0 && r.fpKey == nil {
		return ""
	}
	return keyed(r.fpKey, database, "large objects", meta, checksum)
}

// LargeObjects returns what is recorded of a database's large objects, or nil.
func (r *Run) LargeObjects(database string) *LargeObjects {
	if r == nil {
		return nil
	}
	return r.database(database).LargeObjects
}

// keyed is an HMAC-SHA-256 of the parts, each with its length.
func keyed(key []byte, parts ...string) string {
	h := hmac.New(sha256.New, key)
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// UseFingerprintKey makes the fingerprints of PostgreSQL tables HMACs
// under key.
func (r *Run) UseFingerprintKey(key []byte) {
	if len(key) > 0 {
		r.fpKey = key
		r.FingerprintKeyID = keyed(key, "dbdr fingerprint key")
	}
}

// FingerprintKey returns the key given to UseFingerprintKey, or nil.
func (r *Run) FingerprintKey() []byte { return r.fpKey }

// SetShape gives a table's definition, in a form of the caller's, for the
// fingerprint that SetChecksum records. It is not in the manifest.
func (r *Run) SetShape(database, table, shape string) {
	if r != nil {
		r.database(database).table(table).shape = shape
	}
}

// SetExtensionRows records the condition of a table of an extension.
func (r *Run) SetExtensionRows(database, table, condition string) {
	if r != nil {
		r.database(database).table(table).ExtensionRows = &condition
	}
}

// SetProfile is SetChecksum for a table that was counted and summed before
// it was dumped. Profiled then returns the count.
func (r *Run) SetProfile(database, table string, rows int64, checksum string) error {
	if r == nil {
		return nil
	}
	t := r.database(database).table(table)
	t.profiled, t.counted = true, rows
	return r.SetChecksum(database, table, checksum)
}

// Profiled returns the count given to SetProfile.
func (t *Table) Profiled() (rows int64, ok bool) { return t.counted, t.profiled }

// SetPartitions records what a table's partitions held.
func (r *Run) SetPartitions(database, table, definition string, p []Partition) {
	if r != nil {
		t := r.database(database).table(table)
		t.Definition, t.Partitions = definition, p
	}
}

// SetHeld records that an increment does not hold all of a table.
func (r *Run) SetHeld(database, table, held string) {
	if r != nil {
		r.database(database).table(table).Held = held
	}
}

// Table returns a copy of what is recorded of a table so far.
func (r *Run) Table(database, table string) Table {
	if r == nil {
		return Table{}
	}
	return *r.database(database).table(table)
}

// SealEach makes SetChecksum encrypt each checksum as it is recorded, for
// a record that is written to disk before the run is finished: that of a
// dump made with --resume, whose files are series of containers.
func (r *Run) SealEach() {
	r.sealEach = true
	if r.Encryption != nil {
		r.Encryption.Container = envelope.SeriesVersion
	}
}

// HasSealedChecksums reports whether checksums are in the manifest that
// take a private key to read.
func (r *Run) HasSealedChecksums() bool {
	for _, d := range r.Databases {
		for _, t := range d.Tables {
			if len(t.SealedChecksum) > 0 {
				return true
			}
		}
		if d.LargeObjects != nil && len(d.LargeObjects.SealedChecksum) > 0 {
			return true
		}
	}
	return len(r.SealedChecksums) > 0
}

// SetNotOneMoment records that database was read in several snapshots.
func (r *Run) SetNotOneMoment(database string) {
	if r != nil {
		r.database(database).NotOneMoment = true
	}
}

// NotOneMoment lists the databases read in several snapshots.
func (r *Run) NotOneMoment() []string {
	var names []string
	for _, d := range r.Databases {
		if d.NotOneMoment {
			names = append(names, d.Name)
		}
	}
	return names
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

// NeedsVersion records that a file of the dump has format version v.
func (r *Run) NeedsVersion(v int) {
	if r != nil {
		r.FormatVersion = max(r.FormatVersion, v)
	}
}

// SetEscapedNames sets EscapedNames.
func (r *Run) SetEscapedNames() {
	if r != nil {
		r.EscapedNames = true
	}
}

// Key is the key of a table of this name in the manifest.
func (r *Run) Key(name string) string {
	if r.Engine != "postgres" || r.EscapedNames {
		return name
	}
	return tablekey.FromPlain(name)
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
	f, err := store.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, f.Size()))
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
	if slices.ContainsFunc(r.Databases, func(d Database) bool { return d.LargeObjects != nil }) {
		r.ManifestVersion = LargeObjectsVersion
	}
	r.Finished = finished
	dir := store.Dir(manifestPath)

	r.Files = make([]File, 0, len(r.paths))
	for _, p := range r.paths {
		// An object was hashed as it was uploaded: the credential of a
		// dump need not be able to read it back.
		n, sum, ok := store.Uploaded(p)
		if !ok {
			var err error
			if n, sum, err = HashFile(p); err != nil {
				return fmt.Errorf("manifest: read %s: %w", p, err)
			}
		}
		r.Files = append(r.Files, File{Path: store.Rel(dir, p), Bytes: n, SHA256: sum})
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
	if err := store.WriteFile(manifestPath, append(data, '\n')); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}

// Load reads a manifest.
func Load(manifestPath string) (*Run, error) {
	data, err := store.ReadFile(manifestPath)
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
	if r.ManifestVersion > LargeObjectsVersion {
		return nil, fmt.Errorf("%s has manifest version %d, written by dbdr %s; this dbdr reads versions up to %d", manifestPath, r.ManifestVersion, r.DbdrVersion, LargeObjectsVersion)
	}
	return &r, nil
}

// VerifyFiles checks every file the manifest lists against the file on
// disk beside it, and returns one line per problem: a missing file, one
// of another size (truncated or grown), one whose content changed.
func (r *Run) VerifyFiles(manifestPath string) []string {
	dir := store.Dir(manifestPath)
	var problems []string
	for _, f := range r.Files {
		p := store.Join(dir, f.Path)
		size, err := store.Size(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			problems = append(problems, fmt.Sprintf("%s: missing", f.Path))
			continue
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", f.Path, err))
			continue
		case size < f.Bytes:
			problems = append(problems, fmt.Sprintf("%s: truncated: %d bytes, the manifest says %d", f.Path, size, f.Bytes))
			continue
		case size > f.Bytes:
			problems = append(problems, fmt.Sprintf("%s: changed: %d bytes, the manifest says %d", f.Path, size, f.Bytes))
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
