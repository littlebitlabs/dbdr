package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/limit"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// verifyArgs holds the parsed flags of `dbdr verify`.
type verifyArgs struct {
	Limits   limit.Limits
	Manifest string
	S3       *store.Options // --s3-*; nil if the manifest is local

	// Connection flags. Username empty means: check the files only.
	Hostname     string
	Port         int
	Username     string
	DatabaseType config.DatabaseType
	TLS          config.TLS
	PasswordFile string

	// Database is --database: the name the dump's one database was
	// restored under, if not its own.
	Database string
	// ResultJSON is --result-json.
	ResultJSON string
	// Strict is --strict: a row count that differs from a count the
	// manifest marks as not exact is a failure, not a note.
	Strict bool
	// Key is --decrypt-key: also check that it opens the dump's
	// encrypted files and that every chunk of them is authentic.
	Key *envelope.PrivateKey
}

// tableProfiler is the part of dumper.TableProfiler verify uses.
type tableProfiler interface {
	ProfileTable(ctx context.Context, cfg *config.Config, database, table string, checksum bool) (int64, string, error)
}

// runVerify checks a dump against its manifest: first the files (each
// one present, of the recorded size, with the recorded SHA-256), then,
// if a server is named, the database restored from it (each table
// present with the recorded row count and, where the manifest has one,
// the recorded checksum). It returns an error if anything differs.
func runVerify(args []string) error {
	outcome.command, outcome.rowsCounted = "verify", true
	va, err := parseVerifyArgs(args)
	if err != nil {
		return usageError(err)
	}
	if _, err := useStorage(context.Background(), va.S3); err != nil {
		return err
	}
	run, err := report.Load(va.Manifest)
	if err != nil {
		return exitcode.Wrap(exitcode.Archive, err)
	}
	outcome.rep, outcome.manifest = run, va.Manifest
	// With the JSON result on stdout, the lines for people go to stderr.
	out := safe.Stdout
	if va.ResultJSON == "-" {
		out = safe.Stderr
	}

	fmt.Fprintf(out, "manifest %s: dbdr %s, %s %s, format %s, taken %s\n", va.Manifest,
		run.DbdrVersion, run.Engine, run.ServerVersion, run.Format, run.Finished.Format("2006-01-02 15:04:05 MST"))

	if run.Base != nil {
		fmt.Fprintf(out, "it is an increment on top of dump %s (%s), and cannot be restored without it\n", run.Base.DumpID, run.Base.Manifest)
	}
	warnNotOneMoment(out, run)

	problems := run.VerifyFiles(va.Manifest)
	for _, p := range problems {
		fmt.Fprintf(out, "FAIL file %s\n", p)
	}
	if len(problems) == 0 {
		fmt.Fprintf(out, "ok   %d file(s): present, size and SHA-256 as recorded\n", len(run.Files))
	}
	failures := len(problems)
	if va.Key != nil {
		if run.Encryption == nil {
			return usageError(fmt.Errorf("verify: %s describes a dump that is not encrypted; leave --decrypt-key out", va.Manifest))
		}
		failures += verifyEncrypted(out, va, run)
	} else if run.Encryption != nil {
		fmt.Fprintf(out, "note encrypted to key %s; --decrypt-key also checks that a key opens the files\n", strings.Join(run.Encryption.KeyIDs, ", "))
	}

	if va.Username != "" {
		n, err := verifyDatabase(out, va, run)
		if err != nil {
			return err
		}
		failures += n
	}

	if failures > 0 {
		return exitcode.Wrap(exitcode.VerifyFailed, fmt.Errorf("verify: %d problem(s) found", failures))
	}
	fmt.Fprintln(out, "verified")
	return nil
}

// verifyEncrypted opens every file of the dump with the key and
// authenticates all of it, and unseals the manifest's checksums. It
// returns the number of failures.
func verifyEncrypted(out io.Writer, va *verifyArgs, run *report.Run) int {
	failures := 0
	files := newDumpFiles(va.Key)
	defer files.close()
	for _, f := range run.Files {
		if _, err := files.get(store.Join(store.Dir(va.Manifest), f.Path)); err != nil {
			failures++
			fmt.Fprintf(out, "FAIL decrypt %v\n", err)
		}
	}
	if err := run.UnsealChecksums(va.Key); err != nil {
		failures++
		fmt.Fprintf(out, "FAIL decrypt %v\n", err)
	}
	if failures == 0 {
		fmt.Fprintf(out, "ok   %d file(s) open with key %s, and every chunk is authentic\n", len(run.Files), va.Key.ID())
	}
	return failures
}

func verifyDatabase(out io.Writer, va *verifyArgs, run *report.Run) (int, error) {
	if run.Only == "schema" {
		return 0, usageError(fmt.Errorf("verify: %s describes a schema-only dump; there are no rows to compare with a database", va.Manifest))
	}
	engine := va.DatabaseType
	if engine == "" {
		engine = config.DatabaseType(run.Engine)
	}
	if va.Database != "" && len(run.Databases) != 1 {
		return 0, usageError(fmt.Errorf("verify: --database renames the dump's one database, but the manifest lists %d", len(run.Databases)))
	}

	d, err := dumper.New(engine)
	if err != nil {
		return 0, err
	}
	tp, ok := d.(dumper.TableProfiler)
	if !ok {
		return 0, fmt.Errorf("verify: comparing with a database is not supported for %s", engine)
	}
	password, err := config.ResolvePassword(va.PasswordFile)
	if err != nil {
		return 0, usageError(err)
	}
	port := va.Port
	if port == 0 {
		port = config.DefaultPort(engine, va.TLS.Enabled())
	}
	if err := config.CheckLimits(engine, va.Limits); err != nil {
		return 0, usageError(err)
	}
	cfg := &config.Config{
		Hostname: va.Hostname, Port: port, Username: va.Username, Password: password,
		DatabaseType: engine, TLS: va.TLS, Limits: va.Limits,
	}
	if len(run.Databases) > 0 {
		cfg.Database = targetDatabase(va, run.Databases[0].Name)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fmt.Fprintf(safe.Stderr, "connecting to %s at %s:%d as %q...\n", engine, cfg.Hostname, cfg.Port, cfg.Username)
	if err := d.Connect(ctx, cfg); err != nil {
		return 0, exitcode.Wrap(exitcode.Connect, err)
	}
	defer d.Close()

	sameEngine := string(engine) == run.Engine
	return compareTables(ctx, out, tp, cfg, run, va, sameEngine), nil
}

func targetDatabase(va *verifyArgs, name string) string {
	if va.Database != "" {
		return va.Database
	}
	return name
}

// compareTables profiles every table the manifest lists and writes one
// line per table to w. It returns the number of failures.
//
// A checksum is compared only when the database is of the engine the
// dump was taken from: the two engines hash rows differently.
func compareTables(ctx context.Context, w io.Writer, tp tableProfiler, cfg *config.Config, run *report.Run, va *verifyArgs, sameEngine bool) int {
	cfg.PlainNames = !run.EscapedNames
	failures := 0
	if run.HasSealedChecksums() && va.Key == nil {
		fmt.Fprintln(w, "note checksums not compared: the manifest of an encrypted dump holds them encrypted; give --decrypt-key")
	}
	for _, db := range run.Databases {
		target := targetDatabase(va, db.Name)
		for _, t := range db.Tables {
			// A Postgres table is "schema.table" in the manifest. A
			// portable dump loaded into ClickHouse has it as "table".
			table := run.Key(t.Name)
			if _, bare := tablekey.SplitPostgres(table); run.Engine == string(config.Postgres) && cfg.DatabaseType == config.ClickHouse {
				table = bare
			}
			name := target + "." + table
			if t.ExtensionRows != nil {
				cfg.MarkExtensionRows(target, table, *t.ExtensionRows)
			}
			wantSum := t.Checksum != "" && sameEngine
			rows, sum, err := tp.ProfileTable(ctx, cfg, target, table, wantSum)
			switch {
			case err != nil:
				failures++
				fmt.Fprintf(w, "FAIL table %s: %v\n", name, err)
			case rows != t.Rows && !t.RowsExact && !va.Strict:
				fmt.Fprintf(w, "note table %s: %d rows, the manifest says %d -- a count taken before the table was read, not of the rows in the dump (--strict makes this a failure)\n", name, rows, t.Rows)
			case rows != t.Rows:
				failures++
				fmt.Fprintf(w, "FAIL table %s: %d rows, the manifest says %d\n", name, rows, t.Rows)
			case wantSum && sum != t.Checksum:
				failures++
				fmt.Fprintf(w, "FAIL table %s: %d rows as recorded, but the content differs (checksum %s, the manifest says %s)\n", name, rows, sum, t.Checksum)
			case wantSum:
				fmt.Fprintf(w, "ok   table %s: %d rows, checksum as recorded\n", name, rows)
			case t.Checksum != "":
				fmt.Fprintf(w, "ok   table %s: %d rows (checksum not compared: it was computed by %s)\n", name, rows, run.Engine)
			default:
				fmt.Fprintf(w, "ok   table %s: %d rows\n", name, rows)
			}
		}
		if db.LargeObjects != nil {
			ok, line := compareLarge(ctx, tp, cfg, target, db.LargeObjects, sameEngine)
			if !ok {
				failures++
			}
			fmt.Fprintln(w, line)
		}
		for _, l := range db.LeftOut {
			fmt.Fprintf(w, "note %s: not in the dump: %s\n", db.Name, l)
		}
	}
	return failures
}

// compareLarge compares the large objects of database with what the manifest
// has of them, and returns the line to print. That they were not compared is
// a failure: the rest would be called verified without them.
func compareLarge(ctx context.Context, tp tableProfiler, cfg *config.Config, database string, want *report.LargeObjects, sameEngine bool) (ok bool, line string) {
	what := "large objects of " + database
	s, has := tp.(dumper.LargeObjectStore)
	if !has || !sameEngine {
		return false, fmt.Sprintf("FAIL %s: not compared: %s has none, and the dump holds %d", what, cfg.DatabaseType, want.Count)
	}
	have, unread, err := s.ProfileLargeObjects(ctx, cfg, database, want.Checksum != "")
	switch {
	case err != nil:
		return false, fmt.Sprintf("FAIL %s: %v", what, err)
	case have.Count != want.Count:
		return false, fmt.Sprintf("FAIL %s: %d, the manifest says %d", what, have.Count, want.Count)
	case unread > 0:
		return false, fmt.Sprintf("FAIL %s: not compared: the login may not read %d of the %d. Verify as a superuser, or as a member of pg_read_all_data or of their owners", what, unread, have.Count)
	case have.Bytes != want.Bytes:
		return false, fmt.Sprintf("FAIL %s: %d with %d bytes, the manifest says %d bytes", what, have.Count, have.Bytes, want.Bytes)
	case have.Checksum != want.Checksum:
		return false, fmt.Sprintf("FAIL %s: %d with %d bytes as recorded, but a number or the content differs (checksum %s, the manifest says %s)", what, have.Count, have.Bytes, have.Checksum, want.Checksum)
	case want.Checksum != "":
		return true, fmt.Sprintf("ok   %s: %d with %d bytes, checksum as recorded", what, have.Count, have.Bytes)
	}
	return true, fmt.Sprintf("ok   %s: %d with %d bytes", what, have.Count, have.Bytes)
}

func parseVerifyArgs(args []string) (*verifyArgs, error) {
	fs := flag.NewFlagSet("dbdr verify", flag.ContinueOnError)
	fs.Usage = func() { printVerifyUsage() }

	var hostname, hostname2, username, username2, engine, engine2, database, database2 string
	var port, port2 int
	var strict bool
	fs.StringVar(&hostname, "hostname", "localhost", "")
	fs.StringVar(&hostname2, "hn", "", "")
	fs.IntVar(&port, "port-number", 0, "")
	fs.IntVar(&port2, "pn", 0, "")
	fs.StringVar(&username, "username", "", "")
	fs.StringVar(&username2, "un", "", "")
	fs.StringVar(&engine, "engine", "", "")
	fs.StringVar(&engine2, "e", "", "")
	fs.StringVar(&database, "database", "", "")
	fs.StringVar(&database2, "db", "", "")
	fs.BoolVar(&strict, "strict", false, "")
	resultJSON := fs.String("result-json", "", "")
	resolveTLS := config.RegisterTLSFlags(fs)
	passwordFile := config.RegisterPasswordFileFlag(fs)
	loadKey := config.RegisterDecryptKeyFlag(fs)
	limits := limit.RegisterFlags(fs)
	storage := store.RegisterFlags(fs, false)

	if len(args) == 0 {
		fs.Usage()
		return nil, flag.ErrHelp
	}
	// The manifest may come before or after the flags.
	va := &verifyArgs{}
	if !strings.HasPrefix(args[0], "-") {
		va.Manifest, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	switch {
	case va.Manifest == "" && fs.NArg() == 1:
		va.Manifest = fs.Arg(0)
	case va.Manifest != "" && fs.NArg() == 0:
	default:
		return nil, fmt.Errorf("verify: name one manifest file (the %s file a dump wrote beside its output)", report.ManifestSuffix)
	}

	va.Hostname = firstNonEmptyString(hostname2, hostname)
	va.Username = firstNonEmptyString(username2, username)
	va.DatabaseType = config.DatabaseType(strings.ToLower(firstNonEmptyString(engine2, engine)))
	va.Database = firstNonEmptyString(database2, database)
	va.Strict = strict
	va.ResultJSON = *resultJSON
	va.PasswordFile = *passwordFile
	va.Port = port
	if port2 != 0 {
		va.Port = port2
	}
	var err error
	if va.TLS, err = resolveTLS(); err != nil {
		return nil, err
	}
	if va.Key, err = loadKey(); err != nil {
		return nil, err
	}
	if va.Limits, err = limits(); err != nil {
		return nil, err
	}
	if va.S3, err = storage(va.Manifest); err != nil {
		return nil, err
	}
	if va.Username == "" && (va.Database != "" || va.Strict || va.DatabaseType != "") {
		return nil, fmt.Errorf("verify: --database, --engine and --strict apply when comparing with a database; name the server's login with --username")
	}
	return va, nil
}

func printVerifyUsage() {
	fmt.Fprintf(safe.Stderr, `dbdr verify - check a dump against its manifest

Usage:
  dbdr verify <manifest>                      check the dump's files
  dbdr verify <manifest> -un=<username> ...   also check a database restored from it

A dump writes a manifest beside its output (<output>%s): the files it
wrote, each with its size and SHA-256, and the tables it holds, each with its
row count. verify reads it back.

Without a server, verify checks that every file is present, is as long as
recorded (a shorter one is reported as truncated) and has the recorded
SHA-256. It needs no database and no password.

With --username, verify also connects to a server the dump was restored to and
checks that every table of the manifest is there with the recorded number of
rows, and, if the dump was taken with --manifest-checksums, with the recorded
checksum of its content. Of large objects (PostgreSQL) the number and the size
are compared, and with a checksum each number and all content, for which verify
reads them all. Owners, privileges and comments are not compared, neither of
tables nor of large objects.

The files of an encrypted dump are checked as they are, so no key is needed.
With --decrypt-key, verify also checks that this key opens each of them and
that every part is authentic; run it now and then with the key you would
restore with. The checksums of such a dump are encrypted in the manifest, and
comparing them needs the key too.

Exit status is 0 only if nothing differs, 7 if something does, 6 if the
manifest cannot be read; the other codes are as for a dump (dbdr --help).

Flags:
  --hostname, -hn          Host/IP of the database server (default "localhost")
  --port-number, -pn       Port to connect on (default depends on the engine)
  --engine, -e             Engine of that server (default: the dump's own)
  --username, -un          Username to connect with; turns the database check on
  --database, -db          Name the dump's database was restored under, if not its
                           own (a dump of one database only)
  --strict                 Fail on a row count that differs from one the manifest
                           marks as not exact (ClickHouse native dumps: counted
                           before the table was read)
  --decrypt-key            Private key (PEM, readable by its owner only) of an
                           encrypted dump: check that it opens every file
  --max-threads, --max-memory, --max-rate
                           Limit the load on the server, as for a dump
  --s3-endpoint, --s3-region, --s3-path-style, --s3-allow-http
                           The manifest may be s3://<bucket>/<key>, and the files
                           beside it are then read from there; see dbdr --help
  --result-json            Write one JSON result to this file ("-" for stdout; the
                           lines above then go to stderr)
  --tls                    verify-full (default) | require | disable
  --tls-ca                 PEM file of CAs to trust (default: the system trust store)
  --tls-server-name        Name to verify the certificate against, if not --hostname
  --tls-cert, --tls-key    PEM files of a certificate and its private key, to show a server
                           that asks its clients for one
  --password-file          Read the password from this file (private to its owner)

The password is read from the DBDR_PASSWORD environment variable or
--password-file, as for a dump.
`, report.ManifestSuffix)
}
