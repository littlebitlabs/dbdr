// Package config parses and validates dbdr's command-line flags.
package config

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/limit"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// DatabaseType identifies which target database engine a dump run is for.
type DatabaseType string

const (
	ClickHouse DatabaseType = "clickhouse"
	Postgres   DatabaseType = "postgres"
	MySQL      DatabaseType = "mysql"
)

var defaultPorts = map[DatabaseType]int{
	ClickHouse: 9000,
	Postgres:   5432,
	MySQL:      3306,
}

// Compression identifies how (if at all) the output file is compressed.
type Compression string

const (
	CompressionNone Compression = "none"
	CompressionGzip Compression = "gzip"
	CompressionZip  Compression = "zip"
)

// Format identifies how data rows are written.
type Format string

const (
	FormatSQL      Format = "sql"      // portable INSERT statements
	FormatNative   Format = "native"   // ClickHouse's own wire format; fastest, ClickHouse-only
	FormatPortable Format = "portable" // engine-neutral IR + binary rows; the only format `dbdr restore` can render into a *different* engine than it was dumped from
)

// DefaultPort returns the conventional port for engine t, or 0 for an
// unknown engine. ClickHouse's native protocol listens on a separate port
// for TLS (9440 instead of 9000); Postgres and MySQL negotiate TLS on
// their usual port. Every subcommand that connects uses this when no port
// is given, so dump, restore and list-databases always agree.
func DefaultPort(t DatabaseType, tlsEnabled bool) int {
	if t == ClickHouse && tlsEnabled {
		return 9440
	}
	return defaultPorts[t]
}

// Config holds all settings for a single dump run.
// Column is a column of a table as a native archive records it.
type Column = resume.Column

// NativeColumnsEntry is the name, inside a database's folder of a native
// archive, of the entry that records each table's column list.
const NativeColumnsEntry = "columns.json"

// NativeColumnsFile is what that entry holds: for each table, by the
// name its .native entry has, the columns its rows carry, in order.
type NativeColumnsFile struct {
	Version int                 `json:"version"`
	Tables  map[string][]Column `json:"tables"`
	// ExtensionRows are the tables that a PostgreSQL extension makes and
	// registers for a dump, each with the condition that says which rows are
	// a user's ("" is all of them). The archive holds those rows alone.
	ExtensionRows map[string]string `json:"extension_rows,omitempty"`
}

// MarkExtensionRows records a table of an extension.
func (f *NativeColumnsFile) MarkExtensionRows(table, condition string) {
	if f.ExtensionRows == nil {
		f.ExtensionRows = map[string]string{}
	}
	f.ExtensionRows[table] = condition
}

// ExtensionRows is a table that an extension registers for a dump.
type ExtensionRows struct {
	Database, Table string // Table as in DumpColumns
	Condition       string
}

// ExtensionCondition returns the condition that a table's rows were chosen
// by. ok is false for a table of no extension.
func (c *Config) ExtensionCondition(database, table string) (condition string, ok bool) {
	for _, t := range c.ExtensionRows {
		if t.Database == database && t.Table == table {
			return t.Condition, true
		}
	}
	return "", false
}

// MarkExtensionRows adds a table to c.ExtensionRows, or changes its entry.
func (c *Config) MarkExtensionRows(database, table, condition string) {
	for i, t := range c.ExtensionRows {
		if t.Database == database && t.Table == table {
			c.ExtensionRows[i].Condition = condition
			return
		}
	}
	c.ExtensionRows = append(c.ExtensionRows, ExtensionRows{Database: database, Table: table, Condition: condition})
}

// WantsLargeObjects reports whether the large objects of a PostgreSQL database
// are part of a native dump or of its restore. Which table refers to one is
// not recorded, so a run that asks for some tables only leaves them out, like
// pg_dump does.
func (c *Config) WantsLargeObjects() bool {
	return c.LargeObjects == "all" || c.LargeObjects == "" && !c.Tables.Includes()
}

// RegisterLargeObjectsFlag adds --large-objects to fs and returns a function
// that checks its value once fs is parsed.
func RegisterLargeObjectsFlag(fs *flag.FlagSet) func() (string, error) {
	v := fs.String("large-objects", "", "PostgreSQL, --format=native: all or none of the database's large objects (default all, or none with --include-table)")
	return func() (string, error) {
		switch s := strings.ToLower(*v); s {
		case "", "all", "none":
			return s, nil
		}
		return "", fmt.Errorf("invalid --large-objects value %q: must be all or none", *v)
	}
}

type Config struct {
	// Database is the database currently being dumped. For a multi-database
	// run, the caller sets this to each entry of Databases in turn before
	// invoking Dumper.Dump.
	Database  string
	Databases []string // parsed from the comma-separated --database/-db value

	// AllDatabases is true when --database=all was given. Databases is
	// left empty at parse time (the server hasn't been contacted yet) --
	// the caller resolves the actual list via Dumper.ListDatabases after
	// connecting and fills in Databases before dumping.
	AllDatabases bool

	Username     string
	Password     string
	Hostname     string
	Port         int
	HTTPPort     int // used only by --format=native, for raw Native-format streaming
	TLS          TLS // connection encryption, for every connection (bugs 0006, 0007)
	DatabaseType DatabaseType

	SchemaOnly      bool
	DataOnly        bool
	SplitInsert     bool // true whenever SplitInsertSize > 0 (see Parse)
	SplitInsertSize int
	DataCompact     bool
	DumpMVData      bool
	// ViewsFire is for a restore: the archive was made with
	// --rebuild-mv-data, and materialized views stay on during the load.
	ViewsFire bool
	// SessionName is for a restore: what its sessions are called on a server
	// that has names for them (PostgreSQL), with a number after it. It is new
	// for each run.
	SessionName string

	// RenamedFrom is for a restore: the database that the archive was made
	// of, if --database gives its tables to another one.
	RenamedFrom string
	// PortableData is for a restore: the rows come from .dbdata files. They
	// go over the engine's own protocol alone, and so must all the rest: a
	// ClickHouse server may have its HTTP port closed.
	PortableData     bool
	AddDropStatement bool

	// Tables is --include-table / --exclude-table: which tables a dump
	// holds, or a restore loads. nil keeps every table.
	Tables *tablefilter.Filter

	// LargeObjects is --large-objects: "all", "none", or "" for what goes
	// with the other flags. See WantsLargeObjects.
	LargeObjects string
	// NoOwner and NoPrivileges are for a restore: large objects are made as
	// the login's own, and without what the archive has of privileges.
	NoOwner, NoPrivileges bool

	// Report collects what the run dumps, for the manifest. nil records
	// nothing.
	Report *report.Run

	// PortableGroups are the grouped files of all databases of a portable
	// dump, none of which may be the file of a single table.
	PortableGroups []string

	// PortableTable says which table a section of a portable data file is
	// of: version is the file's format version, section the name in it.
	// The schema is "" if nothing says it. nil goes by the section alone.
	PortableTable func(version int, section string) (schemaName, table string, err error)

	// PlainNames says that the tables' names come from an archive or a
	// manifest that does not escape them (see package tablekey): "a.b.c"
	// can be a table of the schema a or of a.b.
	PlainNames bool

	// ResumeFile is --resume; Resume is the state kept in it, set up once
	// the databases are known. nil for a dump that cannot be resumed.
	ResumeFile string
	Resume     *resume.Dump
	// Loaded is the same for a restore. BeforeTable and AfterTable are
	// then called by LoadPortableData around each table's load; the first
	// may say that the table needs none.
	Loaded      *resume.Restore
	BeforeTable func(ctx context.Context, table string) (skip bool, err error)
	AfterTable  func(ctx context.Context, table string, rows int64) error

	// BaseFile is --base, the manifest of the dump this one is an
	// increment on top of; Base is what it says, nil for a full dump.
	BaseFile string
	Base     *increment.Base
	// FingerprintKeyFile is --fingerprint-key.
	FingerprintKeyFile string

	// RequireTables is --require-table: tables the dump must hold.
	RequireTables *tablefilter.Filter

	// ManifestChecksums is --manifest-checksums: have the server compute
	// a checksum of every dumped table, for the manifest.
	ManifestChecksums bool

	// FireTriggers is restore's --fire-triggers: load rows with the
	// destination's triggers firing, instead of switching them off for
	// the load.
	FireTriggers bool

	// DumpColumns is, for a native archive being restored, the column
	// list the archive recorded for each table, keyed by
	// "<database>/<table>". A table with no entry is loaded by position.
	DumpColumns map[string][]Column

	// ExtensionRows are the tables of extensions whose rows the dump holds,
	// as far as the condition selects them: in the order of the archive for
	// a restore, which has only those it loads.
	ExtensionRows []ExtensionRows

	// DryRun is --dry-run: connect, check that the run could go ahead,
	// write nothing.
	DryRun bool

	// SchemaOutput is --schema-output: with --only=data in the native or
	// portable format, the path the same run also writes the schema to.
	SchemaOutput string

	// StrictSchema is --strict-schema: a schema dump fails, before it
	// writes anything, if the source has objects it would leave out.
	StrictSchema   bool
	FetchBatchSize int
	FetchRetries   int

	// EncryptTo is --encrypt-to: the public keys every file of the dump
	// is encrypted to. Empty writes plain files.
	EncryptTo []*envelope.PublicKey

	// Limits is --max-threads, --max-memory and --max-rate.
	Limits limit.Limits

	Output      string
	Compression Compression
	Format      Format

	// S3 is the --s3-* flags; nil if the output is local.
	S3 *store.Options
}

// Parse reads args (excluding the program name) into a Config, applying
// defaults and validating required values. It returns flag.ErrHelp when
// -h/--help was requested.
func Parse(args []string) (*Config, error) {
	fs := flag.NewFlagSet("dbdr", flag.ContinueOnError)
	fs.Usage = func() { printUsage(fs) }

	cfg := &Config{}

	var database, database2 string
	fs.StringVar(&database, "database", "", "Name of the database to dump; comma-separated for multiple (e.g. -db=a,b,c), or \"all\" to dump every database on the server")
	fs.StringVar(&database2, "db", "", "Alias for --database")

	var username, username2 string
	fs.StringVar(&username, "username", "", "Username used to connect to the target database")
	fs.StringVar(&username2, "un", "", "Alias for --username")

	var hostname, hostname2 string
	fs.StringVar(&hostname, "hostname", "localhost", "IP address or hostname of the database server")
	fs.StringVar(&hostname2, "hn", "", "Alias for --hostname")

	var port, port2 int
	fs.IntVar(&port, "port-number", 0, "Port the database server listens on (defaults per --engine)")
	fs.IntVar(&port2, "pn", 0, "Alias for --port-number")

	var httpPort int
	fs.IntVar(&httpPort, "http-port", 0, "HTTP(S) port for --format=native's raw data streaming (default 8443 with TLS, 8123 with --tls=disable); the native TCP port above is still used for introspection")

	resolveTLS := RegisterTLSFlags(fs)

	var engine, engine2 string
	fs.StringVar(&engine, "engine", string(ClickHouse), "Database engine to connect to: clickhouse, postgres, or mysql")
	fs.StringVar(&engine2, "e", "", "Alias for --engine")

	var only string
	fs.StringVar(&only, "only", "", "Dump only \"schema\" (CREATE statements, no data) or \"data\" (INSERT statements, no CREATE/DROP; assumes schema already exists at the destination); unset dumps both")

	var format, format2 string
	fs.StringVar(&format, "format", string(FormatSQL), "Data format: sql (portable INSERT statements) | native (the source engine's own binary wire format, fastest but same-engine only; requires --only=data) | portable (engine-neutral IR + binary rows; the only format restorable into a *different* engine than it was dumped from; requires --only=schema or --only=data)")
	fs.StringVar(&format2, "fmt", "", "Alias for --format")

	var splitInsertSize int
	fs.IntVar(&splitInsertSize, "split-insert-size", 0, "Rows per multi-row INSERT statement; unset (or 0) means single-row INSERTs, any positive value groups that many rows per statement")

	var dataCompact bool
	fs.BoolVar(&dataCompact, "data-compact", true, "true dumps data in compact/machine-friendly form, false in pretty/human-readable form")

	var output, output2 string
	fs.StringVar(&output, "output", "", "Path to the output .sql file (default: <database>_<timestamp>.sql)")
	fs.StringVar(&output2, "o", "", "Alias for --output")

	var dumpMVData, rebuildMVData bool
	fs.BoolVar(&dumpMVData, "dump-mv-data", true, "Dump the data of materialized views and of the tables they write to (the default; kept for older scripts)")
	fs.BoolVar(&rebuildMVData, "rebuild-mv-data", false, "Leave out the data of materialized views and of the tables they write to; the views rebuild it from their source tables on restore")

	var addDropStatement bool
	fs.BoolVar(&addDropStatement, "add-drop-statement", false, "Precede each CREATE with DROP ... IF EXISTS (default false: CREATE fails loudly on a conflict instead of silently replacing it)")

	var fetchBatchSize int
	fs.IntVar(&fetchBatchSize, "fetch-batch-size", 0, "Rows fetched per query for tables with a usable sorting key (default 100000); large tables are paginated by key range instead of read in one unbounded query")

	var fetchRetries int
	fs.IntVar(&fetchRetries, "fetch-retries", 0, "Retry attempts per chunk on a transient network/connection error before giving up (default 5)")

	limits := limit.RegisterFlags(fs)
	storage := store.RegisterFlags(fs, true)

	passwordFile := RegisterPasswordFileFlag(fs)

	tableFilter := RegisterTableFilterFlags(fs)
	largeObjects := RegisterLargeObjectsFlag(fs)

	// Read by main before the command line is parsed, so that a command
	// line that does not parse still gets its result written; registered
	// here so that it is accepted and listed.
	_ = fs.String("result-json", "", "Write one JSON result of the run to this file, or to stdout for \"-\": outcome, exit code, error class and message, every table with its rows, bytes and duration, the files written and what was left out")

	resumeFile := fs.String("resume", "", "Keep the state of the dump in this file, and go on from it if it is there")
	baseFile := fs.String("base", "", "Dump only what changed since the dump whose manifest this is")
	fingerprintKey := fs.String("fingerprint-key", "", "File with the secret under which an encrypted PostgreSQL dump records what its tables held")
	var dryRun bool
	fs.BoolVar(&dryRun, "dry-run", false, "Connect and check that the dump could run -- login, grants, server version, estimated size against free disk -- then exit without writing anything. Exit status 4 if a check fails")

	var requireTables stringList
	fs.Var(&requireTables, "require-table", "A table the dump must hold (a name or a shell pattern; repeatable, or comma-separated). If the source does not show one of them -- for example because the login may not read it -- the dump fails before writing anything")
	var manifestChecksums bool
	fs.BoolVar(&manifestChecksums, "manifest-checksums", false, "Have the server compute a checksum of every dumped table and record it in the manifest (one more read of each table); dbdr verify compares it with a restored database")

	var schemaOutput string
	fs.StringVar(&schemaOutput, "schema-output", "", "With --only=data and --format=native or portable: also write the schema to this path in the same run (schema.sql for native, .dbschema for portable). On Postgres both files then come from one snapshot")

	var strictSchema bool
	fs.BoolVar(&strictSchema, "strict-schema", false, "Postgres: fail, before writing anything, if the database has objects a schema dump leaves out (rules, casts, operators, foreign tables, default privileges, ...); by default they are listed and the dump goes on")

	var encryptTo stringList
	fs.Var(&encryptTo, "encrypt-to", "Encrypt every file of the dump, as it is written, to the public key in this PEM file (EC P-256 or RSA; repeatable, any one of the private keys decrypts). File names get .enc")

	var compress string
	fs.StringVar(&compress, "compress", string(CompressionNone), "Compress the output as it's written: none, gzip, or zip")

	if len(args) == 0 {
		// Checked after every flag above is registered: fs.PrintDefaults
		// (called from printUsage) needs them registered to list anything,
		// and calling fs.Usage() before that point would silently print
		// an empty "All flags:" section.
		fs.Usage()
		return nil, flag.ErrHelp
	}

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	cfg.Database = firstNonEmpty(database2, database)
	parsedDatabases := splitDatabases(cfg.Database)
	if len(parsedDatabases) == 1 && strings.EqualFold(parsedDatabases[0], "all") {
		cfg.AllDatabases = true
		cfg.Database = ""
	} else {
		for _, name := range parsedDatabases {
			if strings.EqualFold(name, "all") {
				return nil, fmt.Errorf("--database=all must not be combined with other database names")
			}
		}
		cfg.Databases = parsedDatabases
	}
	cfg.Username = firstNonEmpty(username2, username)
	for _, path := range encryptTo {
		if strings.TrimSpace(path) == "" {
			// A script's unset variable must not turn encryption off.
			return nil, fmt.Errorf("--encrypt-to: no file named")
		}
		key, err := envelope.LoadPublicKey(path)
		if err != nil {
			return nil, fmt.Errorf("--encrypt-to: %w", err)
		}
		cfg.EncryptTo = append(cfg.EncryptTo, key)
	}
	password, err := ResolvePassword(*passwordFile)
	if err != nil {
		return nil, err
	}
	cfg.Password = password
	cfg.Hostname = firstNonEmpty(hostname2, hostname)
	cfg.DatabaseType = DatabaseType(strings.ToLower(firstNonEmpty(engine2, engine)))
	switch strings.ToLower(strings.TrimSpace(only)) {
	case "":
	case "schema":
		cfg.SchemaOnly = true
	case "data":
		cfg.DataOnly = true
	default:
		return nil, fmt.Errorf("invalid --only value %q: must be \"schema\", \"data\", or unset", only)
	}
	cfg.Output = firstNonEmpty(output2, output)

	// fetch-retries defaults to 5, and 0 is a legitimate explicit choice
	// ("fail immediately, don't retry") rather than "unset" -- so this
	// can't just check fetchRetries != 0 the way firstNonZeroInt does for
	// every other numeric flag below.
	cfg.FetchRetries = 5
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "fetch-retries" {
			cfg.FetchRetries = fetchRetries
		}
	})

	if p := firstNonZeroInt(port2, port); p != 0 {
		cfg.Port = p
	}
	if cfg.TLS, err = resolveTLS(); err != nil {
		return nil, err
	}
	if cfg.Limits, err = limits(); err != nil {
		return nil, err
	}
	cfg.HTTPPort = httpPort
	if cfg.HTTPPort == 0 {
		cfg.HTTPPort = DefaultHTTPPort(cfg.TLS.Enabled())
	}

	formatRaw := strings.ToLower(strings.TrimSpace(firstNonEmpty(format2, format)))
	switch formatRaw {
	case "", "sql":
		cfg.Format = FormatSQL
	case "native":
		cfg.Format = FormatNative
	case "portable":
		cfg.Format = FormatPortable
	default:
		return nil, fmt.Errorf("invalid --format value %q: must be sql, native, or portable", formatRaw)
	}

	cfg.DataCompact = dataCompact

	cfg.SplitInsertSize = splitInsertSize
	if cfg.SplitInsertSize != 0 {
		// A positive size is the only way to opt into multi-row batching --
		// there's no separate on/off flag for it.
		cfg.SplitInsert = true
	} else {
		cfg.SplitInsertSize = 100
	}

	// A dump holds the data of materialized views and their target tables
	// unless the operator asks for it to be rebuilt on restore. The
	// default used to be the other way round, and a default dump then
	// silently left out every row a target held that its source no
	// longer did (bug 0013).
	dumpMVDataSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "dump-mv-data" {
			dumpMVDataSet = true
		}
	})
	if rebuildMVData && dumpMVDataSet && dumpMVData {
		return nil, fmt.Errorf("--rebuild-mv-data and --dump-mv-data contradict each other; pass one")
	}
	cfg.DumpMVData = dumpMVData && !rebuildMVData
	cfg.AddDropStatement = addDropStatement
	cfg.StrictSchema = strictSchema
	cfg.SchemaOutput = schemaOutput
	cfg.ManifestChecksums = manifestChecksums
	cfg.DryRun = dryRun
	cfg.ResumeFile = *resumeFile
	cfg.BaseFile, cfg.FingerprintKeyFile = *baseFile, *fingerprintKey
	if cfg.RequireTables, err = tablefilter.New(requireTables, nil); err != nil {
		return nil, fmt.Errorf("--require-table: %w", err)
	}
	if cfg.Tables, err = tableFilter(); err != nil {
		return nil, err
	}

	if cfg.LargeObjects, err = largeObjects(); err != nil {
		return nil, err
	}

	cfg.FetchBatchSize = fetchBatchSize
	if cfg.FetchBatchSize == 0 {
		cfg.FetchBatchSize = 100_000
	}

	compressRaw := strings.ToLower(strings.TrimSpace(compress))
	switch compressRaw {
	case "", "none":
		cfg.Compression = CompressionNone
	case "gzip", "gz":
		cfg.Compression = CompressionGzip
	case "zip":
		cfg.Compression = CompressionZip
	default:
		return nil, fmt.Errorf("invalid --compress value %q: must be one of none, gzip, zip", compressRaw)
	}

	if err := cfg.applyDefaultsAndValidate(); err != nil {
		return nil, err
	}
	if cfg.SchemaOutput != "" && store.IsRemote(cfg.SchemaOutput) != store.IsRemote(cfg.Output) {
		return nil, fmt.Errorf("--output and --schema-output must both be in object storage or both be local: one manifest names both files")
	}
	if store.IsRemote(cfg.BaseFile) && !store.IsRemote(cfg.Output) {
		return nil, fmt.Errorf("--base can be in object storage only if --output is; copy the manifest here first")
	}
	if cfg.S3, err = storage(cfg.Output, cfg.SchemaOutput, cfg.BaseFile); err != nil {
		return nil, err
	}
	if cfg.S3 != nil && cfg.SchemaOutput != "" && cfg.S3.Buckets[0] != cfg.S3.Buckets[1] {
		return nil, fmt.Errorf("--output and --schema-output must be in one bucket: one manifest names both files")
	}

	return cfg, nil
}

func (c *Config) applyDefaultsAndValidate() error {
	switch c.DatabaseType {
	case ClickHouse, Postgres, MySQL:
	default:
		return fmt.Errorf("unsupported --engine %q: must be one of clickhouse, postgres, mysql", c.DatabaseType)
	}

	if err := CheckLimits(c.DatabaseType, c.Limits); err != nil {
		return err
	}

	if c.Username == "" {
		return fmt.Errorf("--username (or -un) is required")
	}

	if !c.AllDatabases && len(c.Databases) == 0 {
		return fmt.Errorf("--database (or -db) is required")
	}

	if c.Format == FormatNative && !c.DataOnly {
		return fmt.Errorf("--format=native requires --only=data (Native-format files carry data only, no schema; pair with a separate --only=schema SQL dump)")
	}
	if c.Format == FormatNative && c.Compression == CompressionGzip {
		return fmt.Errorf("--format=native doesn't support --compress=gzip (its output is always one .zip archive holding every table; use --compress=zip to compress the entries inside it, or none to store them uncompressed)")
	}

	if c.SchemaOutput != "" && (!c.DataOnly || c.Format == FormatSQL) {
		return fmt.Errorf("--schema-output goes with --only=data and --format=native or --format=portable (it names the schema file the same run also writes); a plain --format=sql dump already holds both")
	}
	if c.Format == FormatPortable && !c.SchemaOnly && !c.DataOnly {
		return fmt.Errorf("--format=portable requires --only=schema or --only=data (schema and data are separate files in this format, same as --format=native)")
	}

	if c.LargeObjects != "" && (c.DatabaseType != Postgres || c.Format != FormatNative) {
		return fmt.Errorf("--large-objects is for a dump of PostgreSQL with --only=data and --format=native, the only one that can hold large objects")
	}
	if c.BaseFile != "" {
		if !c.DataOnly || c.Format != FormatNative {
			return fmt.Errorf("--base goes with --only=data and --format=native (add --schema-output for the schema)")
		}
		if c.DatabaseType == ClickHouse && !c.DumpMVData {
			return fmt.Errorf("--base and --rebuild-mv-data do not go together: on restore the views would count the partitions an increment replaces twice")
		}
		if c.DatabaseType == Postgres {
			c.ManifestChecksums = true // what an increment finds a change by
		}
	}
	if c.FingerprintKeyFile != "" && (c.DatabaseType != Postgres || len(c.EncryptTo) == 0 || !c.ManifestChecksums) {
		return fmt.Errorf("--fingerprint-key is for an encrypted dump of PostgreSQL with --manifest-checksums or --base; no other needs it")
	}

	if c.ResumeFile != "" {
		switch {
		case c.SchemaOnly || c.Format == FormatSQL:
			return fmt.Errorf("--resume goes with --only=data and --format=native or --format=portable: a dump as SQL text cannot be continued (add --schema-output for the schema)")
		case c.Format == FormatPortable && c.Compression != CompressionNone:
			return fmt.Errorf("--resume and --compress do not go together with --format=portable")
		case c.DryRun:
			return fmt.Errorf("--resume and --dry-run do not go together: a dry run writes nothing that could be continued")
		case c.Output == "":
			return fmt.Errorf("--resume needs --output: the default name has the time in it, and the run that continues must name the same file")
		case store.IsRemote(c.ResumeFile):
			return fmt.Errorf("--resume names a local file")
		}
	}

	if c.Port == 0 {
		c.Port = DefaultPort(c.DatabaseType, c.TLS.Enabled())
	}

	if c.SplitInsertSize < 1 {
		return fmt.Errorf("--split-insert-size must be a positive integer, got %d", c.SplitInsertSize)
	}

	if c.FetchBatchSize < 1 {
		return fmt.Errorf("--fetch-batch-size must be a positive integer, got %d", c.FetchBatchSize)
	}
	if c.FetchRetries < 0 {
		return fmt.Errorf("--fetch-retries must not be negative, got %d", c.FetchRetries)
	}

	if len(c.EncryptTo) > 0 {
		// The extension is added to each file as it is created, after
		// those of the format and the compression.
		c.Output = strings.TrimSuffix(c.Output, envelope.Ext)
		c.SchemaOutput = strings.TrimSuffix(c.SchemaOutput, envelope.Ext)
	}

	prefix := ""
	if store.IsRemote(c.Output) && strings.HasSuffix(c.Output, "/") {
		prefix, c.Output = c.Output, ""
	}
	if c.Output == "" {
		ts := time.Now().Format("20060102_150405")
		switch {
		case c.Format == FormatNative:
			// One .zip archive per database, holding one <table>.native
			// entry per table; see cmd/dbdr's per-database naming for
			// the multi-database case.
			c.Output = fmt.Sprintf("dbdr_native_%s.zip", ts)
		case c.Format == FormatPortable && c.SchemaOnly:
			// JSON IR -- no destination engine is named anywhere in this
			// file; see internal/schema.
			c.Output = fmt.Sprintf("dbdr_portable_%s.dbschema", ts)
		case c.Format == FormatPortable:
			// Binary rows, paired with a .dbschema file; see
			// internal/portable. This is a base name, not necessarily the
			// only file written -- a large table gets its own
			// <base>_<table>.dbdata alongside it; see DumpPortableData.
			c.Output = fmt.Sprintf("dbdr_portable_%s.dbdata", ts)
		case len(c.Databases) == 1:
			c.Output = fmt.Sprintf("%s_%s.sql", safe.FilePart(c.Databases[0]), ts)
		default:
			// Multiple databases always split one file per database (see
			// cmd/dbdr's perDatabasePath), so this base deliberately
			// doesn't bake in any one database's name.
			c.Output = fmt.Sprintf("dbdr_%s.sql", ts)
		}
		c.Output = prefix + c.Output
	}

	if len(c.Databases) > 0 {
		c.Database = c.Databases[0]
	}

	return nil
}

// CheckLimits refuses a limit engine has no way to hold.
func CheckLimits(engine DatabaseType, l limit.Limits) error {
	if engine == Postgres && l.Memory != 0 {
		return fmt.Errorf("--max-memory is for --engine=clickhouse: PostgreSQL has no limit on the memory of a query")
	}
	return nil
}

// splitDatabases parses a comma-separated --database/-db value into
// individual, trimmed, non-empty database names.
func splitDatabases(raw string) []string {
	if raw == "" {
		return nil
	}
	var names []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstNonZeroInt(vals ...int) int {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

// printUsage prints dbdr's full help text, in three parts, in order:
// a handwritten, grouped summary of every flag; the raw alphabetical
// flag list from fs.PrintDefaults() as an exhaustive cross-check; and
// worked examples last. If a flag is added to Parse, add it to the
// grouped summary below too -- fs.PrintDefaults() alone won't show its
// grouping or the -X/--X alias relationship.
func printUsage(fs *flag.FlagSet) {
	fmt.Fprintf(safe.Stderr, `dbdr - dump database schema and data to a .sql file

Usage:
  dbdr -db=<database> -un=<username> [options]
  dbdr restore -un=<username> [--schema=schema.sql] [--data=dump.zip]
  dbdr list-databases -un=<username> [options]
  dbdr verify <manifest> [-un=<username> ...]
  dbdr decrypt --decrypt-key=<file> <file.enc>

Long-form flags take two dashes (--database); short aliases take one (-db).
Both -flag and --flag work for any flag -- this is just the documented style.
Frequently-used flags have a short alias; advanced/rare ones only have the
long form, so you type a descriptive name instead of memorizing a code.

Password: never a flag, never visible in `+"`ps`"+` or shell history. Checked in
order -- the file named by --password-file (one line, readable by its owner
only), the DBDR_PASSWORD environment variable, an interactive prompt with
echo off (if stdin is a terminal), or a line read from stdin (if piped, e.g.
"echo "$SECRET" | dbdr ..."). --password-file and DBDR_PASSWORD together are
refused.

"restore" and "list-databases" are separate subcommands. "restore" loads
a schema.sql and/or a --format=native .zip archive (produced by this same
tool) back into a database -- see the last two Examples below, or run
"dbdr restore" with no arguments for its own full flag reference.
"list-databases" connects and prints every database on the server, one
per line, then exits without dumping anything -- run "dbdr
list-databases" with no arguments for its own full flag reference.
"verify" checks a dump's files against the manifest the dump wrote beside
them (<output>.manifest.json), and, given a server, a database restored
from it -- run "dbdr verify" with no arguments for its flags.
"decrypt" writes the plain content of a file made with --encrypt-to.

Connection:
  --database, -db          Name of the database to dump; comma-separated for multiple
                           (e.g. -db=a,b,c), or "all" to dump every database on the server
  --username, -un          Username to connect with (required)
  --hostname, -hn          Host/IP of the database server (default "localhost")
  --port-number, -pn       Port to connect on (default depends on --engine and --tls:
                           ClickHouse 9440 with TLS, 9000 without; Postgres 5432)
  --engine, -e             clickhouse | postgres | mysql (default "clickhouse")
  --http-port              HTTP(S) port for --format=native's raw data streaming
                           (default 8443 with TLS, 8123 with --tls=disable)
  --tls                    verify-full (encrypt and verify the server certificate;
                           default) | require (encrypt, don't verify) | disable (plain
                           text: the password and all data are readable on the network)
  --tls-ca                 PEM file of CAs to trust (default: the system trust store)
  --tls-server-name        Name to verify the certificate against, if not --hostname
  --tls-cert, --tls-key    PEM files of a certificate and its private key, to show a server
                           that asks its clients for one

Dump behavior:
  --only                   "schema" (CREATE statements, no data) or "data" (INSERT
                           statements, no CREATE/DROP; assumes schema already exists at
                           the destination); unset dumps both
  --format, -fmt           sql (portable INSERT statements, default; ClickHouse only for
                           now; for small or hand-edited dumps, up to about a million
                           rows: dbdr restore does not load SQL data, it is replayed
                           with clickhouse client, and it should be batched with
                           --split-insert-size) | native (the source engine's own binary wire format --
                           ClickHouse's Native format or Postgres's binary COPY format --
                           fastest but same-engine only; requires --only=data, pair with
                           a separate --only=schema dump; packs every table into one .zip
                           archive instead of one .sql file) | portable (engine-neutral
                           IR + binary rows; requires --only=schema or --only=data; the
                           only format dbdr restore can load into a different
                           engine than it was dumped from, chosen at restore time via
                           its own -e -- see README)
  --output, -o             Output file path (default "<database>_<timestamp>.sql", with
                           .gz/.zip appended automatically when --compress is set, and
                           _<database> inserted per file when dumping multiple databases)

Advanced (long form only -- these have sensible defaults, most runs never
need to touch them):
  --add-drop-statement     Precede each CREATE with DROP ... IF EXISTS (default false:
                           CREATE fails loudly on a conflict instead of silently replacing it)
  --dry-run                Connect, change nothing, write nothing, and report whether
                           the dump could run: the login, the grants it needs, the
                           server version, and the estimated size against the free
                           disk where the output would go (spool file included).
                           Exit status 4 if any check fails
  --result-json            Write one JSON result of the run to this file ("-" for
                           stdout), whether it succeeds or fails: outcome, exit
                           code, error class and message, every table with its
                           rows, bytes and duration, the files written, what was
                           left out. See "Exit status" below
  --require-table          A table the dump must hold: a name or a shell pattern,
                           repeatable or comma-separated. If the source does not show
                           it -- the login may not read it, or it is gone -- the dump
                           fails before it writes anything
  --manifest-checksums     Also record, in the manifest, a checksum of every dumped
                           table, computed by the server (one more read of each
                           table). dbdr verify compares it with a restored database
  --schema-output          With --only=data and --format=native or portable: also write
                           the schema to this path in the same run (a schema.sql for
                           native, a .dbschema for portable). On Postgres the two files
                           then come from one snapshot of the database
  --include-table          Dump only the tables (and views) whose name matches this
                           shell pattern; repeatable, or comma-separated. On Postgres
                           a pattern is matched against "schema.table" and "table".
                           A pattern that matches nothing is an error
  --exclude-table          Leave out the tables (and views) whose name matches; same
                           patterns. What is left out is listed. A schema dump is
                           refused if something kept depends on something left out
  --large-objects          Postgres, --format=native: all or none of the database's
                           large objects. By default all, also with --exclude-table;
                           with --include-table none, since no database records
                           which table an object belongs to. If the login may not
                           read one of them, the dump stops before it writes
                           anything. What is left out is listed
  --strict-schema          Postgres: fail, before writing anything, if the database has
                           objects a schema dump leaves out (rules, casts, operators,
                           foreign tables, default privileges and others; the README
                           lists them). By default they are listed, by name, on the
                           terminal and in the schema file's header
  --password-file          Read the password from this file (one line; readable by its
                           owner only). Cannot be combined with DBDR_PASSWORD
  --split-insert-size      Rows per multi-row INSERT statement; unset (or 0) means
                           single-row INSERTs, any positive value groups that many rows
                           per statement
  --data-compact           Compact/machine-friendly data (default); false for
                           pretty/human-readable
  --rebuild-mv-data        Leave out the data of materialized views and of the tables
                           they write to. The views rebuild it on restore from their
                           source tables, so rows the sources no longer hold are lost
                           (default false: that data is dumped like any other table's)
  --dump-mv-data           The default since v0.11; accepted so older scripts keep
                           working. --dump-mv-data=false means --rebuild-mv-data
  --fetch-batch-size       Rows fetched per query for tables with a usable sorting key
                           (default 100000); large tables are paginated by key range
                           instead of read in one unbounded query
  --fetch-retries          Retry attempts per chunk on a transient network/connection
                           error before giving up (default 5)
  --max-threads            Threads the server may use for one query; on Postgres, that
                           many processes counting parallel workers
  --max-memory             ClickHouse: memory one query may use, e.g. 500MiB; the
                           server fails a query that needs more
  --max-rate               Bytes per second to exchange with the server, e.g. 20MB,
                           over all connections together (at least 256KiB)
  --compress               Compress the output as it's written: none, gzip, zip (default "none")
  --resume                 Keep the state of the dump in this local file, so that a
                           dump that was interrupted can be finished: run the same
                           command again, and it skips the tables that are done.
                           Until then the files are named <name>.partial (an object
                           does not exist yet). The state is deleted at the end.
                           For --only=data with --format=native or portable, and
                           --output. A PostgreSQL dump that was resumed is not of
                           one moment; the manifest and dbdr verify say so
  --base                   Make an increment: dump only what changed since the dump
                           whose manifest this is (full or itself an increment).
                           ClickHouse: the partitions that changed; PostgreSQL: the
                           tables that changed, for which the server reads every
                           table, and the base must have --manifest-checksums. For
                           --only=data --format=native, without
                           --rebuild-mv-data. Restore with --increment
  --fingerprint-key        PostgreSQL with --encrypt-to: a file with a secret of 32
                           characters or more, the same for every dump of a chain.
                           The manifest then lets an increment see what changed,
                           and nobody else guess at what a table holds
  --s3-endpoint, --s3-region, --s3-path-style, --s3-allow-http, --s3-part-size
                           Object storage. --output and --schema-output may be
                           s3://<bucket>/<key>, or s3://<bucket>/<prefix>/ for the
                           default name. The dump is uploaded as it is read; nothing is
                           under the final name until all of it is there. Credentials
                           come from the AWS_* environment variables, the AWS
                           credentials file or the machine's role, never from a flag.
                           --s3-endpoint names a service other than AWS (https, unless
                           --s3-allow-http); --s3-part-size is the size of an upload
                           part (default 32MiB, more for a large database; two are held
                           in memory). See the README
  --encrypt-to             Encrypt every file, as it is written, to the public key in
                           this PEM file (EC P-256, or RSA of 2048 bits or more);
                           repeatable, and any one of the private keys then decrypts.
                           No plain file exists at any time, the native format's
                           spool file included. Names get .enc. The manifest stays
                           readable: it holds table names and row counts, no rows.
                           Read the files with dbdr restore, verify or decrypt and
                           --decrypt-key

All flags:
`)
	fs.PrintDefaults()
	fmt.Fprintf(safe.Stderr, `
Examples:
  # List databases on a server before deciding what to dump
  dbdr list-databases -un=default -hn=10.0.0.5

  # Dump a single ClickHouse database
  dbdr -db=analytics -un=default -hn=10.0.0.5 -pn=9000

  # Schema only, no data
  dbdr -db=analytics -un=default --only=schema

  # Load structure first, then data separately (a data-only restore relies
  # on the schema-only dump's materialized views already existing there)
  dbdr -db=analytics -un=default --only=schema -o=schema.sql
  dbdr -db=analytics -un=default --only=data -o=data.sql

  # Pretty-printed data in multi-row INSERTs of 200 rows each
  dbdr -db=analytics -un=default --split-insert-size=200 --data-compact=false

  # Multiple databases, one gzip-compressed file per database (always split)
  dbdr -db=analytics,billing,logs -un=default --compress=gzip

  # Every database on the server, one file each
  dbdr -db=all -un=default

  # Leave materialized view data out and let the views rebuild it on restore
  # (loses whatever a view's target holds that its source tables no longer do)
  dbdr -db=analytics -un=default --rebuild-mv-data

  # Full recreate-from-scratch: drop-and-replace every object before its CREATE
  dbdr -db=analytics -un=default --add-drop-statement

  # Fastest dump: structure as SQL, data as one native-format zip (see README)
  dbdr -db=analytics -un=default --only=schema -o=schema.sql
  dbdr -db=analytics -un=default --only=data -fmt=native -o=native_dump.zip

  # ...and restoring that pair into another server (add -e=postgres for Postgres)
  dbdr restore -un=default -hn=10.0.0.6 \
    --schema=schema.sql --data=native_dump.zip

  # Encrypted to a public key; the private key is not on this host
  dbdr -db=analytics -un=default --only=data -fmt=native -o=native_dump.zip \
    --schema-output=schema.sql --encrypt-to=backup.pub
  dbdr restore -un=default -hn=10.0.0.6 --decrypt-key=backup.key \
    --schema=schema.sql.enc --data=native_dump.zip.enc

  # Straight to a bucket (AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are set)
  dbdr -db=analytics -un=default --only=data -fmt=native --s3-region=eu-west-1 \
    -o=s3://backups/analytics/data.zip --schema-output=s3://backups/analytics/schema.sql

Exit status (the same for every command; a class
keeps its number across releases):
  0  success
  1  an error of no more specific class
  2  usage: the command line cannot be run (unknown or contradictory flags,
     an unreadable password or key file, an encrypted file without a key)
  3  connect: the server could not be reached, or refused the login
  4  refused: dbdr declined before changing anything (the destination already
     holds rows, a --require-table table is not visible, --strict-schema found
     objects it does not write, a table pattern matches nothing)
  5  connection_lost: an open connection broke during the run, beyond what
     the retries could repair
  6  archive: a dump file cannot be read (truncated, corrupt, not a dbdr
     file, of a newer format version, or encrypted to another key)
  7  verify_failed: dbdr verify found a difference
--result-json writes the same class, by name, with the message.
`)
}

// stringList collects the values of a flag that may be given several
// times.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// RegisterDecryptKeyFlag adds --decrypt-key to fs and returns a function
// that loads the key once fs is parsed: nil if the flag was not given.
func RegisterDecryptKeyFlag(fs *flag.FlagSet) func() (*envelope.PrivateKey, error) {
	path := fs.String("decrypt-key", "", "Private key (a PEM file, readable by its owner only) for a dump made with --encrypt-to")
	return func() (*envelope.PrivateKey, error) {
		given := false
		fs.Visit(func(f *flag.Flag) { given = given || f.Name == "decrypt-key" })
		if !given {
			return nil, nil
		}
		if *path == "" {
			return nil, fmt.Errorf("--decrypt-key: no file named")
		}
		key, err := envelope.LoadPrivateKey(*path)
		if err != nil {
			return nil, fmt.Errorf("--decrypt-key: %w", err)
		}
		return key, nil
	}
}

// RegisterTableFilterFlags adds --include-table and --exclude-table to
// fs and returns a function that builds the filter once fs is parsed.
func RegisterTableFilterFlags(fs *flag.FlagSet) func() (*tablefilter.Filter, error) {
	var include, exclude stringList
	fs.Var(&include, "include-table", "Keep only the tables whose name matches this shell pattern (repeatable, or comma-separated); a pattern that matches nothing is an error")
	fs.Var(&exclude, "exclude-table", "Leave out the tables whose name matches this shell pattern (repeatable, or comma-separated)")
	return func() (*tablefilter.Filter, error) {
		return tablefilter.New(include, exclude)
	}
}
