package config

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"golang.org/x/term"

	"github.com/littlebitlabs/dbdr/internal/safe"
)

// passwordEnvVar is checked before ever prompting -- lets automation
// inject a secret without it ever appearing as a command-line argument
// (visible to any user on the box via `ps`) or in shell history.
const passwordEnvVar = "DBDR_PASSWORD"

// ResolvePassword resolves the connection password without a --password
// flag: the file named by --password-file if one was given, else the
// DBDR_PASSWORD environment variable, then an interactive prompt with
// echo disabled (if stdin is a terminal), then a single line read from
// stdin (if piped, e.g. `echo "$SECRET" | dbdr ...`) -- in that order.
// There is no way to pass the password as a plain argument.
//
// --password-file together with DBDR_PASSWORD is refused: two sources
// that may disagree are a mistake to report, not to settle silently.
func ResolvePassword(passwordFile string) (string, error) {
	if passwordFile != "" {
		if os.Getenv(passwordEnvVar) != "" {
			return "", fmt.Errorf("--password-file and %s are both set; use one", passwordEnvVar)
		}
		return readPasswordFile(passwordFile)
	}

	if pw := os.Getenv(passwordEnvVar); pw != "" {
		return pw, nil
	}

	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(safe.Stderr, "Password: ")
		pw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(safe.Stderr)
		if err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		return string(pw), nil
	}

	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("read password from stdin: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// RegisterPasswordFileFlag adds --password-file to fs and returns a
// pointer to its value, for the three commands that connect.
func RegisterPasswordFileFlag(fs interface {
	StringVar(p *string, name, value, usage string)
}) *string {
	var path string
	fs.StringVar(&path, "password-file", "", "Read the password from this file (one line; the trailing newline is removed). The file must not be readable by group or others. Cannot be combined with DBDR_PASSWORD")
	return &path
}

// readPrivateFile reads the secret that flag names a file for. A file that
// group or others can read is refused, not warned about: a secret other
// accounts can read is no longer one. (Windows has no such permission bits,
// so the check is not made there.)
func readPrivateFile(flag, path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %s is not a regular file", flag, path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s: %s is readable by group or others (mode %04o); make it private, e.g. chmod 600", flag, path, info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	return data, nil
}

// readPasswordFile reads the password from path: the file's content
// without its trailing newline.
func readPasswordFile(path string) (string, error) {
	data, err := readPrivateFile("--password-file", path)
	if err != nil {
		return "", err
	}
	pw := strings.TrimRight(string(data), "\r\n")
	if pw == "" {
		return "", fmt.Errorf("--password-file: %s is empty", path)
	}
	if strings.ContainsAny(pw, "\r\n") {
		return "", fmt.Errorf("--password-file: %s holds more than one line", path)
	}
	return pw, nil
}
