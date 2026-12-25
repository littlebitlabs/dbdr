package dumper

import (
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
)

func TestVersionPairCheck(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		srcEngine, srcVer    string
		destEngine           config.DatabaseType
		destVer, status, has string
	}{
		{"same major", "postgres", "17.10", config.Postgres, "17.2", CheckOK, ""},
		{"newer destination", "postgres", "17.10", config.Postgres, "18.1", CheckOK, ""},
		{"older destination", "postgres", "18.1", config.Postgres, "17.10", CheckFail, "older 17.10"},
		{"distro suffix", "postgres", "17.10 (Debian 17.10-1)", config.Postgres, "16.4", CheckFail, "older"},
		{"clickhouse same month", "clickhouse", "26.10.40.7", config.ClickHouse, "26.10.1.1", CheckOK, ""},
		{"clickhouse older month", "clickhouse", "26.10.40.7", config.ClickHouse, "26.3.9.1", CheckFail, "older"},
		{"clickhouse newer year", "clickhouse", "25.12.1.1", config.ClickHouse, "26.1.1.1", CheckOK, ""},
		{"across engines", "postgres", "18.1", config.ClickHouse, "24.8.1.1", CheckOK, "portable"},
		{"unknown source", "", "", config.Postgres, "17.10", CheckNote, "not known"},
		{"unreadable", "postgres", "devel", config.Postgres, "17.10", CheckNote, "not understood"},
	} {
		c := VersionPairCheck(tc.srcEngine, tc.srcVer, tc.destEngine, tc.destVer)
		if c.Status != tc.status || !strings.Contains(c.Detail, tc.has) || c.Name != "version" {
			t.Errorf("%s: %+v, want status %s containing %q", tc.name, c, tc.status, tc.has)
		}
	}
}
