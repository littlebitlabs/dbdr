package config

import (
	"strings"
	"testing"
)

func TestParse_Base(t *testing.T) {
	t.Setenv("DBDR_PASSWORD", "x")
	ch := []string{"-db=d", "-un=u", "-o=x.zip", "--base=b.json"}
	pg := append([]string{"-e=postgres"}, ch...)
	data := []string{"--only=data", "--format=native"}
	for name, tc := range map[string]struct {
		args []string
		want string // of the error; "" for none
	}{
		"clickhouse":           {append(ch, data...), ""},
		"postgres":             {append(pg, data...), ""},
		"sql":                  {ch, "--base goes with"},
		"portable":             {append(ch, "--only=data", "--format=portable"), "--base goes with"},
		"rebuilt views":        {append(append(ch, data...), "--rebuild-mv-data"), "do not go together"},
		"key, not encrypted":   {append(append(pg, data...), "--fingerprint-key=k"), "--fingerprint-key is for"},
		"key, clickhouse":      {append(append(ch, data...), "--fingerprint-key=k"), "--fingerprint-key is for"},
		"base only in storage": {append([]string{"-db=d", "-un=u", "-o=x.zip", "--base=s3://b/m.json"}, data...), "object storage"},
	} {
		cfg, err := Parse(tc.args)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			} else if cfg.DatabaseType == Postgres && !cfg.ManifestChecksums {
				t.Errorf("%s: no checksums", name)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
