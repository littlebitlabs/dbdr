package clickhouse

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
)

// Bug 0028: MATERIALIZED columns.

func TestInsertStatement(t *testing.T) {
	dump := []config.Column{{Name: "id"}, {Name: "m"}}
	for _, c := range []struct {
		name  string
		dump  []config.Column
		dest  []destKind
		want  string
		notes []string
	}{
		{"no such column", nil, []destKind{{"id", ""}}, "INSERT INTO T FORMAT Native", nil},
		{"by an older dbdr", nil, []destKind{{"id", ""}, {"m", "MATERIALIZED"}}, "INSERT INTO T FORMAT Native", []string{`"m"; the server computed them`}},
		{"as at the source", dump, []destKind{{"id", ""}, {"m", "MATERIALIZED"}},
			"INSERT INTO T (`id`, `m`) SETTINGS insert_allow_materialized_columns = 1 FORMAT Native", nil},
		{"an ordinary column there", dump, []destKind{{"id", ""}, {"m", ""}},
			"INSERT INTO T (`id`, `m`) SETTINGS insert_allow_materialized_columns = 1 FORMAT Native", nil},
		{"an ALIAS there", dump, []destKind{{"id", ""}, {"m", "ALIAS"}},
			"INSERT INTO T (`id`) SETTINGS insert_allow_materialized_columns = 1, input_format_skip_unknown_fields = 1 FORMAT Native", []string{`does not store column(s) "m"`}},
		{"not there", dump, []destKind{{"id", ""}},
			"INSERT INTO T (`id`) SETTINGS insert_allow_materialized_columns = 1, input_format_skip_unknown_fields = 1 FORMAT Native", []string{`does not store column(s) "m"`}},
		{"the server shows no columns", dump, nil, "INSERT INTO T (`id`, `m`) SETTINGS insert_allow_materialized_columns = 1 FORMAT Native", nil},
	} {
		got, notes := insertStatement("T", c.dump, c.dest)
		if got != c.want || len(notes) != len(c.notes) {
			t.Errorf("%s: %s, %q", c.name, got, notes)
			continue
		}
		for i, n := range c.notes {
			if !strings.Contains(notes[i], n) {
				t.Errorf("%s: %q", c.name, notes[i])
			}
		}
	}
}

func TestLoad_NamesMaterializedColumns(t *testing.T) {
	var query url.Values
	srv := &fakeServer{rows: "0", columns: `{"name":"id","default_kind":""}` + "\n" + `{"name":"m","default_kind":"MATERIALIZED"}`,
		insert: func(n int, w http.ResponseWriter, r *http.Request) {
			query = r.URL.Query()
			_, _ = io.Copy(io.Discard, r.Body)
		}}
	cfg := srv.cfg(t)
	cfg.DumpColumns = map[string][]config.Column{"shop/orders": {{Name: "id"}, {Name: "m"}}}
	l, err := newNativeLoader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.load(context.Background(), "shop", "orders", func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("x")), nil }); err != nil {
		t.Fatal(err)
	}
	if got, want := query.Get("query"), "INSERT INTO `shop`.`orders` (`id`, `m`) SETTINGS insert_allow_materialized_columns = 1 FORMAT Native"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestSelectListOnlyForMaterialized(t *testing.T) {
	plain, e := &entity{}, &entity{Stored: []config.Column{{Name: "id"}, {Name: "m"}}}
	if plain.selectList() != "*" || plain.insertSettings() != "" {
		t.Errorf("%s%s", plain.selectList(), plain.insertSettings())
	}
	if e.selectList() != "`id`, `m`" || e.insertSettings() != " SETTINGS insert_allow_materialized_columns = 1" {
		t.Errorf("%s%s", e.selectList(), e.insertSettings())
	}
}
