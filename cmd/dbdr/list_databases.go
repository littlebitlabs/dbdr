package main

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// listDatabasesArgs holds the parsed flags for the `dbdr list-databases`
// subcommand.
type listDatabasesArgs struct {
	Hostname     string
	Port         int
	Username     string
	DatabaseType config.DatabaseType
	TLS          config.TLS

	// PasswordFile is --password-file: where to read the password from.
	PasswordFile string
}

func runListDatabases(args []string) error {
	outcome.command = "list-databases"
	la, err := parseListDatabasesArgs(args)
	if err != nil {
		return usageError(err)
	}

	d, err := dumper.New(la.DatabaseType)
	if err != nil {
		return err
	}

	password, err := config.ResolvePassword(la.PasswordFile)
	if err != nil {
		return usageError(err)
	}

	connCfg := &config.Config{
		Hostname:     la.Hostname,
		Port:         la.Port,
		Username:     la.Username,
		Password:     password,
		DatabaseType: la.DatabaseType,
		TLS:          la.TLS,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fmt.Fprintf(safe.Stderr, "connecting to %s at %s:%d as %q...\n", la.DatabaseType, la.Hostname, la.Port, la.Username)
	if err := d.Connect(ctx, connCfg); err != nil {
		return exitcode.Wrap(exitcode.Connect, err)
	}
	defer d.Close()

	return listDatabases(ctx, d)
}

func parseListDatabasesArgs(args []string) (*listDatabasesArgs, error) {
	fs := flag.NewFlagSet("dbdr list-databases", flag.ContinueOnError)
	fs.Usage = func() { printListDatabasesUsage(fs) }

	var hostname, hostname2 string
	fs.StringVar(&hostname, "hostname", "localhost", "IP address or hostname of the database server")
	fs.StringVar(&hostname2, "hn", "", "Alias for --hostname")

	var port, port2 int
	fs.IntVar(&port, "port-number", 0, "Port the database server listens on (defaults per --engine)")
	fs.IntVar(&port2, "pn", 0, "Alias for --port-number")

	var username, username2 string
	fs.StringVar(&username, "username", "", "Username to connect with (required)")
	fs.StringVar(&username2, "un", "", "Alias for --username")

	var engine, engine2 string
	fs.StringVar(&engine, "engine", string(config.ClickHouse), "clickhouse | postgres | mysql")
	fs.StringVar(&engine2, "e", "", "Alias for --engine")

	resolveTLS := config.RegisterTLSFlags(fs)
	passwordFile := config.RegisterPasswordFileFlag(fs)
	_ = fs.String("result-json", "", "Write one JSON result of the run to this file (\"-\" for stdout)")

	if len(args) == 0 {
		fs.Usage()
		return nil, flag.ErrHelp
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	la := &listDatabasesArgs{
		Hostname:     firstNonEmptyString(hostname2, hostname),
		Username:     firstNonEmptyString(username2, username),
		DatabaseType: config.DatabaseType(strings.ToLower(firstNonEmptyString(engine2, engine))),
	}

	if la.Username == "" {
		return nil, fmt.Errorf("--username (or -un) is required")
	}
	var err error
	if la.TLS, err = resolveTLS(); err != nil {
		return nil, err
	}

	la.PasswordFile = *passwordFile

	la.Port = port
	if port2 != 0 {
		la.Port = port2
	}
	if la.Port == 0 {
		la.Port = config.DefaultPort(la.DatabaseType, la.TLS.Enabled())
	}

	return la, nil
}

func printListDatabasesUsage(fs *flag.FlagSet) {
	fmt.Fprintf(safe.Stderr, `dbdr list-databases - list databases available on a server and exit
(no dump is taken)

Usage:
  dbdr list-databases -un=<username> [options]

Flags:
  --hostname, -hn          Host/IP of the database server (default "localhost")
  --port-number, -pn       Port to connect on (default depends on --engine)
  --engine, -e             clickhouse | postgres | mysql (default "clickhouse")
  --username, -un          Username to connect with (required)
  --tls                    verify-full (encrypt and verify the server certificate;
                           default) | require (encrypt, don't verify) | disable (plain
                           text: the password and all data are readable on the network)
  --tls-ca                 PEM file of CAs to trust (default: the system trust store)
  --tls-server-name        Name to verify the certificate against, if not --hostname
  --tls-cert, --tls-key    PEM files of a certificate and its private key, to show a server
                           that asks its clients for one
  --password-file          Read the password from this file (private to its owner)

Password: never a flag. Checked in order -- the file named by
--password-file, the DBDR_PASSWORD environment variable, an interactive
prompt (if stdin is a terminal), or a line read from stdin (if piped), so
it's never visible in `+"`ps`"+` or shell history. --password-file and
DBDR_PASSWORD together are refused.

Prints one database name per line to stdout. ClickHouse-managed databases
that are never a meaningful dump target are omitted ("system",
"information_schema"/"INFORMATION_SCHEMA", "default"); Postgres omits
only "template0"/"template1".

Examples:
  dbdr list-databases -un=default -hn=10.0.0.5
  dbdr list-databases -un=postgres -hn=10.0.0.5 -e=postgres
`)
}
