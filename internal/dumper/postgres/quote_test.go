package postgres

import (
	"bytes"
	"strings"
	"testing"
)

// readString reads a string constant as the server does. std is
// standard_conforming_strings.
func readString(s string, std bool) (value, rest string, ok bool) {
	backslash := !std
	if strings.HasPrefix(s, "E") {
		backslash, s = true, s[1:]
	}
	if !strings.HasPrefix(s, "'") {
		return "", s, false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch {
		case backslash && s[i] == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case s[i] != '\'':
			b.WriteByte(s[i])
		case i+1 < len(s) && s[i+1] == '\'':
			i++
			b.WriteByte('\'')
		default:
			return b.String(), s[i+1:], true
		}
	}
	return "", s, false
}

func FuzzQuoteLiteral(f *testing.F) {
	for _, s := range []string{"", "plain", `\`, `a\'; DROP TABLE v; --`, `''\\'`, "n\n\r", `é\`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, std := range []bool{true, false} {
			if got, rest, ok := readString(quoteLiteral(s)+";", std); !ok || got != s || rest != ";" {
				t.Errorf("quoteLiteral(%q) = %s, read as %q, rest %q (standard_conforming_strings %v)", s, quoteLiteral(s), got, rest, std)
			}
		}
	})
}

func TestBannerIsOneLine(t *testing.T) {
	var b bytes.Buffer
	banner(&b, "Table: x\n\\! touch /tmp/x\r\nDROP TABLE v;")
	for _, line := range strings.FieldsFunc(b.String(), func(r rune) bool { return r == '\n' || r == '\r' }) {
		if !strings.HasPrefix(line, "-- ") {
			t.Errorf("a line that is not a comment: %q", line)
		}
	}
}

func TestParseCreateDatabase(t *testing.T) {
	for _, name := range []string{"shop", `a"b`, `"`, `"a"`, "a;b", "a/b", `a\b`} {
		if got, ok := parseCreateDatabase("CREATE DATABASE " + quoteIdent(name)); !ok || got != name {
			t.Errorf("%q read back as %q", name, got)
		}
	}
}
