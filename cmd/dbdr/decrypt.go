package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// runDecrypt writes the plain content of one encrypted dump file to
// stdout or to a private file. dbdr restore needs no such step; this is
// for what restore does not load, a dump of rows as SQL text, and for
// looking into a file. The whole file is checked before the first byte
// is written.
func runDecrypt(args []string) error {
	outcome.command = "decrypt"
	path, output, key, err := parseDecryptArgs(args)
	if err != nil {
		return usageError(err)
	}
	files := newDumpFiles(key)
	defer files.close()
	in, err := files.get(path)
	if err != nil {
		return err
	}
	if output == "" {
		_, err := io.Copy(os.Stdout, in.reader())
		return err
	}

	if have, err := os.Stat(output); err == nil {
		if src, err := in.f.Stat(); err == nil && os.SameFile(have, src) {
			return usageError(fmt.Errorf("decrypt: --output is the encrypted file itself"))
		}
	}
	out, err := compress.CreatePrivate(output)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in.reader())
	closeErr := out.Close()
	discardOnFailure(output, err, closeErr)
	if err != nil {
		return err
	}
	return exitcode.Wrap(exitcode.Other, closeErr)
}

func parseDecryptArgs(args []string) (path, output string, key *envelope.PrivateKey, err error) {
	fs := flag.NewFlagSet("dbdr decrypt", flag.ContinueOnError)
	fs.Usage = printDecryptUsage
	fs.StringVar(&output, "output", "", "")
	fs.StringVar(&output, "o", "", "")
	loadKey := config.RegisterDecryptKeyFlag(fs)
	if len(args) == 0 {
		fs.Usage()
		return "", "", nil, flag.ErrHelp
	}
	if !strings.HasPrefix(args[0], "-") {
		path, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return "", "", nil, err
	}
	switch {
	case path == "" && fs.NArg() == 1:
		path = fs.Arg(0)
	case path != "" && fs.NArg() == 0:
	default:
		return "", "", nil, fmt.Errorf("decrypt: name one encrypted file")
	}
	if key, err = loadKey(); err != nil {
		return "", "", nil, err
	}
	if key == nil {
		return "", "", nil, fmt.Errorf("decrypt: --decrypt-key is required")
	}
	return path, output, key, nil
}

func printDecryptUsage() {
	fmt.Fprint(os.Stderr, `dbdr decrypt - write the plain content of an encrypted dump file

Usage:
  dbdr decrypt --decrypt-key=<file> <file.enc>             to stdout
  dbdr decrypt --decrypt-key=<file> -o=<path> <file.enc>   to a file

"dbdr restore --decrypt-key" reads encrypted files itself and leaves no plain
copy; use it wherever it applies. This command is for what restore does not
load -- rows dumped as SQL text, which the engine's own client replays -- and
for looking into a file.

The whole file is checked first. If the key is not one the file was encrypted
to, or the file was altered or cut short, nothing is written and the exit
status is 6.

Flags:
  --decrypt-key            PEM file with the private key (EC P-256 or RSA; readable
                           by its owner only)
  --output, -o             Write to this file, readable by its owner only, instead of
                           stdout. The file holds the rows in the clear

Example:
  dbdr decrypt --decrypt-key=backup.key shop.sql.gz.enc | gunzip | clickhouse client
`)
}
