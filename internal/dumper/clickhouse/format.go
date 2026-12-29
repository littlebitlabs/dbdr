package clickhouse

import (
	"fmt"
	"math"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// formatValue renders a scanned Go value as a ClickHouse SQL literal
// for the boundary of a range. The rows of a dump are written by the
// server (see sqlRows).
func formatValue(v any) string {
	if v == nil {
		return "NULL"
	}

	switch val := v.(type) {
	case string:
		return quoteString(val)
	case []byte:
		return quoteString(string(val))
	case time.Time:
		return formatTime(val)
	case decimal.Decimal:
		return val.String()
	case uuid.UUID:
		return quoteString(val.String())
	case net.IP:
		return quoteString(val.String())
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr:
		if rv.IsNil() {
			return "NULL"
		}
		return formatValue(rv.Elem().Interface())

	case reflect.Bool:
		if rv.Bool() {
			return "true"
		}
		return "false"

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10)

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(rv.Uint(), 10)

	case reflect.Float32, reflect.Float64:
		return formatFloat(rv.Float())

	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return quoteString(string(rv.Bytes()))
		}
		open, close := "[", "]"
		if rv.Type().Elem().Kind() == reflect.Interface {
			// Unnamed Tuple columns scan as []any; render as a tuple literal.
			open, close = "(", ")"
		}
		parts := make([]string, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			parts[i] = formatValue(rv.Index(i).Interface())
		}
		return open + strings.Join(parts, ",") + close

	case reflect.Map:
		keys := rv.MapKeys()
		strKeys := make([]string, len(keys))
		for i, k := range keys {
			strKeys[i] = fmt.Sprint(k.Interface())
		}
		sort.Strings(strKeys)
		byStr := make(map[string]reflect.Value, len(keys))
		for _, k := range keys {
			byStr[fmt.Sprint(k.Interface())] = k
		}
		parts := make([]string, len(strKeys))
		for i, sk := range strKeys {
			k := byStr[sk]
			parts[i] = formatValue(k.Interface()) + ":" + formatValue(rv.MapIndex(k).Interface())
		}
		return "{" + strings.Join(parts, ",") + "}"

	case reflect.Struct:
		// Best-effort fallback for driver types not special-cased above.
		return quoteString(fmt.Sprintf("%v", v))

	default:
		return quoteString(fmt.Sprintf("%v", v))
	}
}

func quoteString(s string) string { return quote(s, '\'') }

func formatFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	default:
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
}

func formatTime(t time.Time) string {
	if t.Nanosecond() == 0 {
		return quoteString(t.Format("2006-01-02 15:04:05"))
	}
	return quoteString(t.Format("2006-01-02 15:04:05.000000000"))
}
