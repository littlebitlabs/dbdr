package clickhouse

import (
	"bytes"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/schema"

	"github.com/littlebitlabs/dbdr/internal/config"
)

// Names that ended their quotes, or were another name, before bug 0029.
// want is what ClickHouse 26.10 and 24.8 have in create_table_query.
var hostileNames = []struct{ name, want string }{
	{`a\b`, "`a\\\\b`"},
	{`\\`, "`\\\\\\\\`"},
	{`tail\`, "`tail\\\\`"},
	{"b`q", "`b\\`q`"},
	{"\\`", "`\\\\\\``"},
	{"`\\", "`\\`\\\\`"},
	{"it's", "`it's`"},
	{"n\nr\rt\tb\bf\f0\x00", "`n\\nr\\rt\\tb\\bf\\f0\\0`"},
	{"\a\v\x1b\x7f", "`\a\v\x1b\x7f`"},
	{"\xff\x80", "`\xff\x80`"},
	{"é ü", "`é ü`"},
	{"c\\`) VALUES (5,5); DROP TABLE victim; --", "`c\\\\\\`) VALUES (5,5); DROP TABLE victim; --`"},
}

func TestQuoteIdent(t *testing.T) {
	for _, c := range hostileNames {
		if got := quoteIdent(c.name); got != c.want {
			t.Errorf("quoteIdent(%q) = %s, want %s", c.name, got, c.want)
		}
	}
}

// checkQuoting: whatever is quoted is one name or string for a reader
// with the server's rules, and the same one.
func checkQuoting(t *testing.T, s string) {
	t.Helper()
	if got := UnquoteIdent(quoteIdent(s)); got != s {
		t.Errorf("UnquoteIdent(quoteIdent(%q)) = %q", s, got)
	}
	if strings.ContainsAny(quoteIdent(s)+quoteString(s), "\n\r\x00") {
		t.Errorf("%q is not on one line", s)
	}
	r := &clauseReader{rest: quoteString(s) + ";"}
	if got, ok := r.quoted('\''); !ok || got != s || r.rest != ";" {
		t.Errorf("quoteString(%q) = %s, read as %q, rest %q", s, quoteString(s), got, r.rest)
	}
	r = &clauseReader{rest: driverIdent(s) + ";"}
	if got, ok := r.quoted('`'); !ok || got != s || r.rest != ";" {
		t.Errorf("driverIdent(%q) = %s, read as %q", s, driverIdent(s), got)
	}
	if m := fromJoinRefRe.FindStringSubmatch("SELECT 1 FROM " + quoteIdent("d") + "." + quoteIdent(s) + " AS x"); s != "" && (m == nil || UnquoteIdent(m[2]) != s) {
		t.Errorf("FROM %q was read as %q", s, m)
	}
}

func TestQuotingRoundTrip(t *testing.T) {
	for b := range 256 {
		checkQuoting(t, string([]byte{byte(b)}))
		checkQuoting(t, string([]byte{'x', byte(b), '0', 'n'}))
	}
	pieces := []string{`\`, "`", "'", `"`, "\n", "\r", "\t", "\x00", "\xff", "\x80", "é", "--", "/*", ";", "$1", "?", "{a:b}", "n", "0", "x41", " "}
	rnd := rand.New(rand.NewSource(29))
	for range 20000 {
		var b strings.Builder
		for range 1 + rnd.Intn(8) {
			b.WriteString(pieces[rnd.Intn(len(pieces))])
		}
		checkQuoting(t, b.String())
	}
}

func FuzzQuoting(f *testing.F) {
	for _, c := range hostileNames {
		f.Add(c.name)
	}
	f.Fuzz(checkQuoting)
}

// What the server makes of a backslash and any other byte.
func TestUnescapeLikeTheServer(t *testing.T) {
	want := map[byte]string{'0': "\x00", 'a': "\a", 'b': "\b", 'e': "\x1b", 'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v", 'N': ""}
	for b := range 256 {
		c := byte(b)
		w, ok := want[c]
		if !ok {
			if w = `\` + string([]byte{c}); c < ' ' || strings.IndexByte("\"'/=\\`", c) >= 0 {
				w = string([]byte{c})
			}
		}
		if got := UnquoteIdent("`\\" + string([]byte{c}) + "z`"); got != w+"z" {
			t.Errorf("`\\%c` read as %q, want %q", c, got, w)
		}
	}
	if got := UnquoteIdent("`a\\x41z`"); got != "aAz" {
		t.Errorf(`\x41 read as %q`, got)
	}
}

func TestHeaderCommentIsOneLine(t *testing.T) {
	var b bytes.Buffer
	e := &entity{Database: "d", Name: "x\nDROP TABLE victim;\r--", Engine: "Memory", CreateQuery: "CREATE TABLE d.x (n Int8) ENGINE = Memory"}
	if err := writeSchema(&b, e, &config.Config{AddDropStatement: false}); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.FieldsFunc(b.String(), func(r rune) bool { return r == '\n' || r == '\r' }) {
		if !strings.HasPrefix(line, "--") && !strings.HasPrefix(line, "CREATE TABLE d.x") {
			t.Errorf("a line that is not a comment: %q", line)
		}
	}
}

func TestSplitKeyWithQuotedNames(t *testing.T) {
	got := splitTopLevelExpressions("`a,b`, `c(d`, f(`e\\`),`, 'x,\\''), g")
	want := []string{"`a,b`", "`c(d`", "f(`e\\`),`, 'x,\\'')", "g"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := orderKeyColumns([]string{"`k\\\\t`", "f(`b\\`q`)"}, []string{"b`q", `k\t`}); !slices.Equal(got, []string{`k\t`, "b`q"}) {
		t.Errorf("order key %q", got)
	}
}

// A chunk query has parameters; a name that looks like one is not one.
func TestPortableInsert(t *testing.T) {
	col := func(names ...string) (out []schema.Column) {
		for _, n := range names {
			out = append(out, schema.Column{Name: n})
		}
		return out
	}
	if q, byList := portableInsert("d", "t", col("a", "b_1")); !byList || q != "INSERT INTO `d`.`t` (`a`, `b_1`)" {
		t.Errorf("plain names: %q %v", q, byList)
	}
	for _, name := range []string{"a(b", "a)b", "a,b", "b`q", `a\b`, "a b", "é", "x) VALUES (1"} {
		if q, byList := portableInsert("d", "t", col("a", name)); byList || q != "INSERT INTO `d`.`t`" {
			t.Errorf("%q: %q %v", name, q, byList)
		}
	}
	if q, _ := portableInsert("d", "t (a) VALUES FORMAT x", col("a")); q != "INSERT INTO `d`.`t\\x20\\x28a\\x29\\x20VALUES\\x20FORMAT\\x20x` (`a`)" {
		t.Errorf("table name: %s", q)
	}

	from, err := matchColumns([]string{"b`q", "a"}, col("a", "b`q"))
	if err != nil || !slices.Equal(from, []int{1, 0}) {
		t.Errorf("matchColumns = %v, %v", from, err)
	}
	if _, err := matchColumns([]string{"a", "new"}, col("a", "gone")); err == nil || !strings.Contains(err.Error(), `"new"`) || !strings.Contains(err.Error(), `"gone"`) {
		t.Errorf("a table with other columns: %v", err)
	}
}

// The comment of a column goes through the portable schema unchanged, and
// cannot end its string.
func TestPortableSchemaComment(t *testing.T) {
	comment := `back\slash \n quote' end\', x Int8) ENGINE = Memory; DROP TABLE v; --`
	stmt := renderCreateTable("d", schema.Table{Name: "t", Columns: []schema.Column{{Name: "c", Type: schema.Type{Kind: schema.KindInt, Width: 64}, Comment: comment}}})
	_, rest, _ := strings.Cut(stmt, " COMMENT ")
	r := &clauseReader{rest: rest}
	got, ok := r.quoted('\'')
	if user, _, _ := schema.DecodeComment(got); !ok || user != comment || !strings.HasPrefix(strings.TrimSpace(r.rest), ")") {
		t.Errorf("comment read as %q, rest %q", got, r.rest)
	}
}
