package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

// TestResolvePassword_EnvVarTakesPrecedence checks the first (and most
// common, e.g. CI) resolution path: DBDR_PASSWORD is read before stdin
// is ever touched, so this doesn't need to fake a terminal or a pipe.
func TestResolvePassword_EnvVarTakesPrecedence(t *testing.T) {
	t.Setenv(passwordEnvVar, "secret-from-env")

	got, err := ResolvePassword("")
	if err != nil {
		t.Fatalf("ResolvePassword: %v", err)
	}
	if got != "secret-from-env" {
		t.Errorf("ResolvePassword() = %q, want %q", got, "secret-from-env")
	}
}

// TestResolvePassword_StdinPipeFallback checks the non-terminal stdin
// path: with no env var set, a piped (non-tty) stdin is read as a single
// line, trimmed of its trailing newline -- the shape `echo "$SECRET" |
// dbdr ...` relies on.
func TestResolvePassword_StdinPipeFallback(t *testing.T) {
	t.Setenv(passwordEnvVar, "")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	origStdin := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = origStdin }()

	if _, err := w.WriteString("secret-from-stdin\n"); err != nil {
		t.Fatalf("write to pipe: %v", err)
	}
	w.Close()

	done := make(chan struct{})
	var got string
	var resolveErr error
	go func() {
		got, resolveErr = ResolvePassword("")
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ResolvePassword did not return -- likely blocked on a terminal prompt instead of reading the piped stdin")
	}

	if resolveErr != nil {
		t.Fatalf("ResolvePassword: %v", resolveErr)
	}
	if got != "secret-from-stdin" {
		t.Errorf("ResolvePassword() = %q, want %q", got, "secret-from-stdin")
	}
}

func writeSecret(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := t.TempDir() + "/secret"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestResolvePassword_File(t *testing.T) {
	t.Setenv(passwordEnvVar, "")
	for _, content := range []string{"s3cret", "s3cret\n", "s3cret\r\n"} {
		got, err := ResolvePassword(writeSecret(t, content, 0o600))
		if err != nil || got != "s3cret" {
			t.Errorf("content %q: got %q, %v; want s3cret", content, got, err)
		}
	}
	if got, err := ResolvePassword(writeSecret(t, " pass word \n", 0o400)); err != nil || got != " pass word " {
		t.Errorf("only the trailing newline may be removed: got %q, %v", got, err)
	}
}

func TestResolvePassword_FileRefusals(t *testing.T) {
	t.Setenv(passwordEnvVar, "")
	for name, tc := range map[string]struct {
		path string
		want string
	}{
		"missing":        {t.TempDir() + "/nope", "no such file"},
		"empty":          {writeSecret(t, "\n", 0o600), "is empty"},
		"group readable": {writeSecret(t, "x\n", 0o640), "readable by group or others"},
		"world readable": {writeSecret(t, "x\n", 0o604), "readable by group or others"},
		"two lines":      {writeSecret(t, "a\nb\n", 0o600), "more than one line"},
		"directory":      {t.TempDir(), "not a regular file"},
	} {
		_, err := ResolvePassword(tc.path)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "a\nb") {
			t.Errorf("%s: the error must not carry the file's content: %v", name, err)
		}
	}
}

func TestResolvePassword_FileAndEnvConflict(t *testing.T) {
	t.Setenv(passwordEnvVar, "from-env")
	_, err := ResolvePassword(writeSecret(t, "from-file\n", 0o600))
	if err == nil || !strings.Contains(err.Error(), "both set") {
		t.Errorf("got %v, want a refusal naming both sources", err)
	}
}
