# Appendix B — Package Reference

This appendix lists the functions and types each internal package
exports, and the unexported helpers a contributor is most likely to
reach for. It's a map for finding things. The source has the details.

## B.1 internal/config

```go
type DatabaseType string // ClickHouse, Postgres, MySQL
type Compression string  // CompressionNone, CompressionGzip, CompressionZip
type Format string       // FormatSQL, FormatNative, FormatPortable

type Config struct {
    Database     string   // the database being dumped right now
    Databases    []string // everything asked for
    AllDatabases bool     // -db=all, resolved after Connect

    Username, Password, Hostname string
    Port, HTTPPort               int
    TLS                          TLS
    DatabaseType                 DatabaseType

    SchemaOnly, DataOnly          bool
    SplitInsert                   bool
    SplitInsertSize               int
    DataCompact, DumpMVData       bool
    AddDropStatement              bool
    FetchBatchSize, FetchRetries  int
    Limits                        limit.Limits // threads, memory, *limit.Rate

    Output      string
    Compression Compression
    Format      Format
}

func Parse(args []string) (*Config, error)  // flag.ErrHelp for -h or no args
func ResolvePassword() (string, error)       // env, then TTY, then stdin
func DefaultPort(t DatabaseType, tlsEnabled bool) int // ClickHouse 9440 or 9000; 5432; 3306; 0 if unknown
func DefaultHTTPPort(tlsEnabled bool) int    // 8443 or 8123

type TLSMode string // TLSVerifyFull (default), TLSRequire, TLSDisable
type TLS struct { Mode TLSMode; CAFile, ServerName string }
func ParseTLSMode(s string) (TLSMode, error)
func (t TLS) Enabled() bool
func (t TLS) ClientConfig(host string) (*tls.Config, error) // nil when disabled
func RegisterTLSFlags(fs *flag.FlagSet) func() (TLS, error)
```

## B.2 internal/dumper

```go
type Dumper interface { ... }         // see Chapter 3
type Factory func() Dumper

func Register(dbType config.DatabaseType, factory Factory)
func New(dbType config.DatabaseType) (Dumper, error)
```

## B.3 internal/schema

```go
type Kind string  // KindInt ... KindArray (13 values)
type Type struct { Kind; Width, Precision, Scale int; Elem *Type }
type Expr struct { SourceDialect, Text string }
type Column struct { Name string; Type Type; Nullable bool; Default *Expr; Comment string }
type Table struct { Schema, Name string; Columns []Column; OrderKey []string }
type Database struct { Name string; Tables []Table }

func ParseCHType(chType string) (t Type, nullable bool, ok bool)
func ParsePGType(pgType string) (t Type, ok bool)
func (t Type) RenderCH() string
func (t Type) RenderPG() string

func RenderDefault(e *Expr) (text string, ok bool)

func EncodeComment(t Type, userComment string) string
func DecodeComment(raw string) (userComment string, origin *Type, ok bool)
```

## B.4 internal/portable

```go
type Writer struct { ... }
func NewWriter(w io.Writer) *Writer             // buffer w yourself
func (w *Writer) WriteTable(name string, columns []schema.Column) error
func (w *Writer) WriteRow(columns []schema.Column, values []any) error
func (w *Writer) EndTable() error
func (w *Writer) Close() error

type Reader struct { ... }
func NewReader(r io.Reader) *Reader             // buffers internally (1 MiB)
func (r *Reader) NextTable() (name string, columns []schema.Column, ok bool, err error)
func (r *Reader) NextRow(columns []schema.Column) (values []any, ok bool, err error)
```

A complete write:

```go
pw := portable.NewWriter(bufio.NewWriterSize(f, 1<<20))
pw.WriteTable("products", cols)
pw.WriteRow(cols, []any{int64(1), "Sourdough loaf", "6.50"})
pw.EndTable()
pw.Close()
```

and a complete read:

```go
pr := portable.NewReader(f)
for {
    name, cols, ok, err := pr.NextTable()
    if err != nil || !ok {
        break
    }
    for {
        row, ok, err := pr.NextRow(cols)
        if err != nil || !ok {
            break
        }
        fmt.Println(name, row)
    }
}
```

## B.5 internal/compress

```go
func Open(path string, c config.Compression, to ...*envelope.PublicKey) (io.WriteCloser, string, error)
    // gzip appends .gz, zip appends .zip and writes a single streamed
    // entry; the returned string is the path actually created
func Create(path string, to ...*envelope.PublicKey) (io.WriteCloser, string, error)
    // one output file; with keys it appends .enc and encrypts. Every
    // file of a dump must be created through Open or Create
func OpenSpool(archivePath string, to []*envelope.PublicKey) (*Spool, error)
    // the native dump's spool file, sealed if there are keys
func CreatePrivate(path string) (*os.File, error) // mode 0600 whatever the umask
func EnsureExt(path, ext string) string
func InsertSuffix(base, suffix string) string   // "a.sql","x" -> "a_x.sql"

type Created struct { ... }   // files a dump created; removed if it fails
func (c *Created) Add(path string)
func (c *Created) Paths() []string
func (c *Created) RemoveAll() error   // missing files are not an error
```

## B.5a internal/envelope

```go
func LoadPublicKey(path string) (*PublicKey, error)
func LoadPrivateKey(path string) (*PrivateKey, error) // the file must be private
func (k *PublicKey) ID() string // SHA-256 of the SPKI DER form, in hex

func NewWriter(w io.Writer, to []*PublicKey) (*Writer, error)
    // encrypts to every key in to; Close seals the last chunk, and a
    // container without it does not open
func NewReader(name string, r io.ReaderAt, size int64, key *PrivateKey) (*Reader, error)
func (r *Reader) Verify() error // authenticates every chunk
func (r *Reader) ReadAt(p []byte, off int64) (int, error) // plain content, any position
func IsContainer(start []byte) bool
type Scratch struct { ... } // a temporary file sealed under a key only in memory
```

`restore`, `verify` and `decrypt` do not call `NewReader` themselves:
`dumpFiles` (`cmd/dbdr/dumpfile.go`) opens every file of a dump, plain or
encrypted, and calls `Verify` before it hands one out.

## B.5b internal/safe

```go
func Line(s string) string        // on one line, for a comment that starts with --
func FilePart(name string) string // a database's name as part of a file's name
var Stderr, Stdout io.Writer      // for messages: control characters come out as \x1b
```

## B.5b internal/store

Where the files of a dump are kept: a local directory, or a bucket
(`docs/design/0037-s3-storage.md`). Everything that opens, creates or
removes a dump file goes through it, and the path decides.

```go
func IsRemote(p string) bool                    // starts with "s3://"
func Open(p string) (File, error)               // io.ReaderAt, Close, Size
func Create(p string) (io.WriteCloser, error)   // objects only
func Remove(p string) error                     // a file, or an upload
func Commit() error                             // every object appears
func Rollback() []string                        // none does; what is left
```

An object written with `Create` is a multipart upload. `Close` sends its
last part; `Commit`, called once when every file of the run is whole,
completes the uploads. `NewS3` sets up the client from the `--s3-*` flags
and the environment, and `Use` makes it the one of the process.

`compress.OpenSpool` gives a dump to a bucket a spool with a limit. Before
each range the fetcher calls `PassTo`; what does not fit goes on to the
archive, and `Passed` then says that the range cannot be fetched again.

`CreateKept`, `Reopen` and `Suspend` are for a dump made with `--resume`:
an output whose `State` can be written down, and which a later process
takes up. A local one is `<name>.partial` until `Commit`.

## B.5c internal/resume

The state file of `--resume` (`docs/design/0036-resume.md`). A nil `*Dump`
or `*Restore` is a run without it, and every method then does nothing.

```go
func OpenDump(path, dbdrVersion string, now time.Time, s Settings) (*Dump, error)
func (d *Dump) Finished(database, table string) *Finished // skip it
func (d *Dump) Create(path string, to []*envelope.PublicKey) (*Output, error)
func (d *Dump) TableDone(ctx context.Context, o *Output, database, table string, t Finished) error
func (d *Dump) Fail() bool // is there something to go on with?

func OpenRestore(path, dbdrVersion string, now time.Time, s Settings) (*Restore, error)
func (r *Restore) Step(phase string, session bool, do func() error, exists func(error) bool) error
func (r *Restore) Begin(database, table string) error // before the first row
func (r *Restore) Done(database, table string, rows int64)
```

A backend writes its files through `compress.Archive` or
`compress.RowFiles`, which do the rest on the dump's side. For restores it
implements `dumper.Resumer`: empty a table, know "already exists", know a
statement that sets the session, and name the server.

## B.5d internal/increment

What `--base` and `--increment` compare and plan
(`docs/design/0035-incremental.md`). It knows no server. A nil `*Base` is
a full dump's.

```go
func NewBase(path string, run *report.Run, engine string) (*Base, error)
func (b *Base) Has(database string) bool       // if not, dump it in full
func Compare(name string, base *report.Table, definition string, now []report.Partition) Table
func Settled(before, after []report.Partition) []report.Partition
func CheckChain(chain []Archive) error         // full, then each on the one before
func Plan(chain []Archive) ([]Load, error)     // per table: drop, load, drop, load...
```

The ClickHouse backend finds what changed in `incremental.go`
(`tableState`, `layerOf`), the Postgres one in `native.go` (`layerOf`).
A backend whose increments hold partitions implements
`dumper.PartitionDropper`.

## B.6 cmd/dbdr

| Function | File | Purpose |
|---|---|---|
| `run` | `main.go` | dispatch subcommands; choose a dump path |
| `dumpCombined`, `dumpSplit` | `main.go` | SQL dumps, one file or one file per database |
| `dumpNative`, `dumpPortable` | `main.go` | native and portable dumps |
| `runRestore`, `parseRestoreArgs` | `restore.go` | restore entry point and flags |
| `splitSQL` | `sqlsplit.go` | split a `.sql` file into statements and sections |
| `nativeEntriesFromZip` | `restore.go` | `<db>/<table>.native` entries |
| `discoverPortableDataFiles` | `restore.go` | find base and per-table `.dbdata` files |
| `resumeDump`, `resumeRestore`, `beginTable`, `endTable` | `resume.go` | `--resume` |
| `startRecord`, `nativeData` | `increment.go` | `--base`; the loads of an archive or a chain |
| `runListDatabases` | `list_databases.go` | `list-databases` |
| `discardOnFailure` | `main.go` | remove an output file if writing it failed |
| `versionString` | `version.go` | the `--version` line |

## B.7 Backend internals worth knowing

| Function | Package | Purpose |
|---|---|---|
| `introspect` | both | build `[]*entity` from the catalog |
| `extraDependencies` | clickhouse | edges found in DDL text |
| `topoSort` | both | Kahn's sort, alphabetical ties, cycles reported |
| `hasData`, `shouldDumpData` | clickhouse | which entities' rows are written |
| `splitTopLevelExpressions` | clickhouse | split a sorting key on top-level commas |
| `tableRanges`, `writeRange`, `checkAllRead` | clickhouse | SQL path: read a table range by range, and check that every row came |
| `isRetryableErr` | clickhouse | network error or not |
| `computeRangeBoundaries`, `buildRangePredicates` | both | the ranges of every path |
| `quantileElemType`, `formatRangeBoundary` | clickhouse | write a boundary as a literal of the key's type |
| `orderKeyColumns` | clickhouse | sort-key columns in key order, for `OrderKey` |
| `isUnsupportedQuantileType` | clickhouse | fall back when `quantiles()` refuses a type |
| `ensureDB`, `parseCreateDatabase` | postgres | per-database connections; `Exec` routing |
| `pgCopyHeader`, `pgCopyTrailer` | postgres | splicing binary `COPY` streams |
| `toSchemaTables`, `renderCreateTable` | both | IR out and DDL in |
| `chGoValue`, `pgGoValue` | each | canonical value to a driver value |
| `portableSchemaDatabaseName` | both | honour the restore `-db` override |
| `clientOptions`, `newHTTPClient`, `httpBaseURL` | clickhouse | native TCP and HTTP(S) connections with the `--tls` settings |
| `connConfig` | postgres | connection settings with TLS set directly, and no plain-text fallback |
