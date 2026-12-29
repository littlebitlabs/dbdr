package postgres

import (
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/limit"
)

func TestLimitWorkersSQL(t *testing.T) {
	if got := limitWorkersSQL(1); !strings.Contains(got, "least(setting::int, 0)") {
		t.Errorf("one thread is the query's own process and no worker: %s", got)
	}
	if got := limitWorkersSQL(4); !strings.Contains(got, "least(setting::int, 3)") {
		t.Errorf("four threads are three workers: %s", got)
	}
}

func TestCheckLimits(t *testing.T) {
	if err := config.CheckLimits(config.Postgres, limit.Limits{Memory: 1}); err == nil {
		t.Error("--max-memory must be refused for postgres, not ignored")
	}
	for _, e := range []config.DatabaseType{config.ClickHouse, config.Postgres} {
		if err := config.CheckLimits(e, limit.Limits{Threads: 1, Rate: limit.NewRate(limit.MinRate)}); err != nil {
			t.Errorf("%s: %v", e, err)
		}
	}
}
