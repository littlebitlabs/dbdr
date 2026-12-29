package clickhouse

import (
	"context"
	"fmt"

	"github.com/littlebitlabs/dbdr/internal/config"
)

// ServerVersion returns the server's version, e.g. "26.10.40.7".
func (d *Dumper) ServerVersion(ctx context.Context) (string, error) {
	if d.conn == nil {
		return "", fmt.Errorf("clickhouse: not connected")
	}
	var v string
	err := d.conn.QueryRow(ctx, "SELECT version()").Scan(&v)
	return v, err
}

// ProfileTable counts a table's rows and, if checksum is set, sums a
// 64-bit hash of each row (cityHash64 over every column; the sum wraps
// and does not depend on the order of the rows). ClickHouse has no
// snapshot: on a table that is being written to, the profile is of the
// moment this query runs, not of the moment the table was dumped.
func (d *Dumper) ProfileTable(ctx context.Context, cfg *config.Config, database, table string, checksum bool) (int64, string, error) {
	if d.conn == nil {
		return 0, "", fmt.Errorf("clickhouse: not connected")
	}
	target := tableName(database, d.hidden.of(database, table))
	var rows uint64
	if !checksum {
		err := d.conn.QueryRow(ctx, "SELECT count() FROM "+target).Scan(&rows)
		return int64(rows), "", err
	}
	var sum uint64
	if err := d.conn.QueryRow(ctx, "SELECT count(), sum(cityHash64(*)) FROM "+target).Scan(&rows, &sum); err != nil {
		return 0, "", err
	}
	return int64(rows), fmt.Sprintf("ch-cityhash64-sum:%d", sum), nil
}
