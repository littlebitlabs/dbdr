package portable

import (
	"fmt"
	"math/big"
	"net"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"
)

// indirect unwraps a driver-returned pointer (e.g. ClickHouse's Nullable(T)
// columns scan as *T, not T) into its pointee, or nil if the pointer itself
// is nil -- the one case a plain `v == nil` interface check misses, since a
// typed nil pointer boxed in an any is itself a non-nil interface value.
func indirect(v any) any {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Ptr {
		return v
	}
	if rv.IsNil() {
		return nil
	}
	return rv.Elem().Interface()
}

// toInt64 normalizes any driver's scanned integer value (both ClickHouse
// and Postgres drivers return a variety of concrete int/uint widths) into
// the one canonical wire representation.
func toInt64(v any) (int64, error) {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int64(rv.Uint()), nil
	}
	if n, ok := v.(pgtype.Numeric); ok {
		i, err := n.Int64Value()
		if err == nil {
			return i.Int64, nil
		}
		// Int64Value rejects anything above math.MaxInt64 -- but a
		// numeric(20,0) column commonly holds a full unsigned 64-bit
		// value (e.g. one that started life as a ClickHouse UInt64 hash
		// column, recovered via an origin-type marker on dump-out; see
		// schema.EncodeComment), which fits in a uint64 even though it
		// doesn't fit in an int64. Extract the raw magnitude and bit-cast
		// it the same way a genuine Go uint64 value already is above;
		// decodeValue on the way back out reinterprets these bits as
		// unsigned for a KindUint column, so no precision is lost.
		//
		// n's actual value is n.Int * 10^n.Exp, not just n.Int: Postgres's
		// binary wire format represents a round number (e.g. one ending in
		// "00") by omitting the trailing zero digit groups and recording a
		// positive Exp instead, for compactness -- a numeric(20,0) column's
		// Exp is only ever 0 when its magnitude happens to need every
		// digit, not the common case (confirmed live: a UInt64 value came
		// back as {124234835852570687 2 ...}, i.e. ...570687 * 100).
		if n.Valid && !n.NaN && n.Int != nil && n.Exp >= 0 {
			mag := new(big.Int).Set(n.Int)
			if n.Exp > 0 {
				mag.Mul(mag, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n.Exp)), nil))
			}
			if mag.IsUint64() {
				return int64(mag.Uint64()), nil
			}
		}
		return 0, err
	}
	return 0, fmt.Errorf("expected an integer, got %T", v)
}

func toFloat64(v any) (float64, error) {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Float32, reflect.Float64:
		return rv.Float(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(rv.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(rv.Uint()), nil
	}
	return 0, fmt.Errorf("expected a float, got %T", v)
}

func toUnixNano(v any) (int64, error) {
	if t, ok := v.(time.Time); ok {
		return t.UnixNano(), nil
	}
	return 0, fmt.Errorf("expected time.Time, got %T", v)
}

// toDateUnixNano encodes a date-only value as midnight UTC of its
// calendar date, read in the value's own location. Drivers disagree about
// which location a date comes back in: clickhouse-go uses the server's
// timezone (2026-01-01 00:00 +05:30 for a server in Asia/Kolkata), pgx
// uses UTC. Storing the instant, as toUnixNano does for datetimes, turned
// the first into 2025-12-31 18:30 UTC, and so the wrong day on read
// (bug 0005). Taking the date in its own location first makes the stored
// value independent of the driver's choice.
func toDateUnixNano(v any) (int64, error) {
	t, ok := v.(time.Time)
	if !ok {
		return 0, fmt.Errorf("expected time.Time, got %T", v)
	}
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).UnixNano(), nil
}

func unixNanoToTime(nanos int64) time.Time {
	return time.Unix(0, nanos).UTC()
}

// toStringValue normalizes any driver's scanned "stringy" value --
// including types with no plain-string Go representation, like a
// Postgres numeric column's pgtype.Numeric or a decimal.Decimal -- into
// a canonical string, for KindString/Bytes/UUID/INet/JSON/Decimal.
func toStringValue(v any) (string, error) {
	switch val := v.(type) {
	case string:
		return val, nil
	case []byte:
		return string(val), nil
	case decimal.Decimal:
		return val.String(), nil
	case pgtype.Numeric:
		return formatNumeric(val), nil
	case uuid.UUID:
		return val.String(), nil
	case [16]byte: // pgx's raw uuid representation
		u, err := uuid.FromBytes(val[:])
		if err != nil {
			return "", err
		}
		return u.String(), nil
	case net.IP:
		return val.String(), nil
	case fmt.Stringer:
		// Covers netip.Prefix/netip.Addr (pgx's inet/cidr Go
		// representation) without importing net/netip just for this.
		return val.String(), nil
	}
	return "", fmt.Errorf("expected a string-like value, got %T", v)
}

// toAnySlice normalizes any driver's scanned array/slice value into a
// plain []any of its elements, ready for recursive encodeValue calls.
func toAnySlice(v any) ([]any, error) {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, fmt.Errorf("expected a slice/array, got %T", v)
	}
	out := make([]any, rv.Len())
	for i := range out {
		out[i] = rv.Index(i).Interface()
	}
	return out, nil
}

// formatNumeric renders a pgx pgtype.Numeric (used for Postgres numeric
// columns, notably the numeric(20,0) this tool maps ClickHouse UInt64
// to) as a plain integer/decimal string, exactly.
func formatNumeric(n pgtype.Numeric) string {
	if !n.Valid {
		return ""
	}
	if n.NaN {
		return "NaN"
	}
	if n.InfinityModifier != pgtype.Finite {
		return n.InfinityModifier.String()
	}
	if n.Int == nil {
		return "0"
	}
	// By digits: a binary fraction changes values of 20 digits and more
	// (bug 0031).
	return decimal.NewFromBigInt(n.Int, n.Exp).String()
}
