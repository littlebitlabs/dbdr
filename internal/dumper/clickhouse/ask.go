package clickhouse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"
)

// askNative is nativeLoader.query over the native protocol, for a load that
// must not need the HTTP port. The server formats nothing there, so the
// two formats that the queries ask for are made here.
func (d *Dumper) askNative(ctx context.Context, statement string) (out string, err error) {
	defer func() {
		var ex *ch.Exception
		if errors.As(err, &ex) {
			err = &serverError{Code: int(ex.Code), Message: ex.Message}
		}
	}()
	if d.conn == nil {
		return "", errors.New("clickhouse: not connected")
	}
	query, asJSON := strings.CutSuffix(statement, " FORMAT JSONEachRow")
	query, asText := strings.CutSuffix(query, " FORMAT TabSeparated")
	if !asJSON && !asText && !strings.HasPrefix(query, "CHECK GRANT ") {
		return "", d.conn.Exec(ctx, query)
	}
	rows, err := d.conn.Query(ctx, query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		values := make([]any, len(rows.Columns()))
		for i, t := range rows.ColumnTypes() {
			values[i] = reflect.New(t.ScanType()).Interface()
		}
		if err := rows.Scan(values...); err != nil {
			return "", err
		}
		if !asJSON {
			lines = append(lines, fmt.Sprint(reflect.ValueOf(values[0]).Elem()))
			continue
		}
		row := map[string]any{}
		for i, name := range rows.Columns() {
			row[name] = values[i]
		}
		line, err := json.Marshal(row)
		if err != nil {
			return "", err
		}
		lines = append(lines, string(line))
	}
	return strings.Join(lines, "\n"), rows.Err()
}
