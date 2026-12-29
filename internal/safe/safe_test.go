package safe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLine(t *testing.T) {
	for in, want := range map[string]string{
		"plain (MergeTree) é": "plain (MergeTree) é",
		"a\nDROP TABLE x;--":  `a\nDROP TABLE x;--`,
		"a\r\\! touch x":      `a\r\! touch x`,
		"a\x00\x1b[2J\u0085b": `a\x00\x1b[2J\x85b`,
		"a\u2028b":            `a\u2028b`,
		"\xff\x80":            "\xff\x80", // not UTF-8, and not a line break
	} {
		if got := Line(in); got != want {
			t.Errorf("Line(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFilePart(t *testing.T) {
	seen := map[string]string{}
	for _, name := range []string{"shop", "a%b", "../../x", "..", "/etc/x", `a\b`, "a/b", "a%2Fb", "a%252Fb", "a%25b", "%", "a%5Cb", "a\x00b", "a%00b"} {
		got := FilePart(name)
		if strings.ContainsAny(got, "/\\\x00") {
			t.Errorf("FilePart(%q) = %q", name, got)
		}
		if other, ok := seen[got]; ok {
			t.Errorf("FilePart: %q and %q are both %q", name, other, got)
		}
		seen[got] = name
	}
	if FilePart("a%b") != "a%b" {
		t.Error("the name of an ordinary file changed")
	}
}

func TestTerminal(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "err"))
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = f
	n, err := Stderr.Write([]byte("a\tb\x1b]0;title\x07\u009b2J\r\né\xff\n"))
	os.Stderr = old
	if err != nil || n != 23 {
		t.Errorf("Write = %d, %v", n, err)
	}
	got, _ := os.ReadFile(f.Name())
	if want := "a\tb" + `\x1b]0;title\x07\x9b2J\r` + "\né" + `\xff` + "\n"; string(got) != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
