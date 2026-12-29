package schema

import (
	"strconv"
	"strings"
)

// ParsePGType parses a Postgres column type string (as reported by
// format_type(), e.g. "character varying(100)", "integer[]") into the
// neutral IR. Postgres has no type-level nullability wrapper the way
// ClickHouse's Nullable(T) does -- nullability is a column-level
// property (NOT NULL's absence) handled by the caller.
func ParsePGType(pgType string) (t Type, ok bool) {
	s := strings.TrimSpace(pgType)

	if strings.HasSuffix(s, "[]") {
		elem, ok2 := ParsePGType(strings.TrimSuffix(s, "[]"))
		if !ok2 {
			return Type{}, false
		}
		return Type{Kind: KindArray, Elem: &elem}, true
	}
	if strings.HasPrefix(s, "numeric(") {
		p, sc, ok2 := parsePrecScale(strings.TrimSuffix(strings.TrimPrefix(s, "numeric("), ")"))
		if !ok2 {
			return Type{}, false
		}
		return Type{Kind: KindDecimal, Precision: p, Scale: sc}, true
	}
	if strings.HasPrefix(s, "character varying") || strings.HasPrefix(s, "character(") || s == "character" {
		return Type{Kind: KindString}, true
	}
	if strings.HasPrefix(s, "timestamp") { // timestamp, timestamp(3), with/without time zone
		t := Type{Kind: KindDateTime, Width: 64, Precision: 6}
		if rest, ok := strings.CutPrefix(s, "timestamp("); ok {
			digits, _, _ := strings.Cut(rest, ")")
			p, err := strconv.Atoi(digits)
			if err != nil {
				return Type{}, false
			}
			t.Precision = p
		}
		return t, true
	}

	switch s {
	case "smallint":
		return Type{Kind: KindInt, Width: 16}, true
	case "integer":
		return Type{Kind: KindInt, Width: 32}, true
	case "bigint":
		return Type{Kind: KindInt, Width: 64}, true
	case "numeric":
		return Type{Kind: KindDecimal}, true // no limit
	case "real":
		return Type{Kind: KindFloat, Width: 32}, true
	case "double precision":
		return Type{Kind: KindFloat, Width: 64}, true
	case "text":
		return Type{Kind: KindString}, true
	case "bytea":
		return Type{Kind: KindBytes}, true
	case "boolean":
		return Type{Kind: KindBool}, true
	case "date":
		return Type{Kind: KindDate, Width: 32}, true
	case "uuid":
		return Type{Kind: KindUUID}, true
	case "inet", "cidr":
		return Type{Kind: KindINet}, true
	case "jsonb", "json":
		return Type{Kind: KindJSON}, true
	}

	return Type{}, false
}

// RenderPG renders t as a Postgres column type string.
func (t Type) RenderPG() string {
	switch t.Kind {
	case KindInt:
		switch {
		case t.Width <= 16:
			return "smallint"
		case t.Width <= 32:
			return "integer"
		default:
			return "bigint"
		}
	case KindUint:
		switch {
		case t.Width <= 8:
			return "smallint" // UInt8 (0-255) fits smallint's positive range
		case t.Width <= 16:
			return "integer" // UInt16 (0-65535) overflows smallint's signed 16-bit range (max 32767)
		case t.Width <= 32:
			return "bigint" // UInt32's range overflows Postgres's signed 32-bit integer
		default:
			return "numeric(20,0)" // no Postgres integer type holds the full unsigned 64-bit range
		}
	case KindFloat:
		if t.Width <= 32 {
			return "real"
		}
		return "double precision"
	case KindDecimal:
		if t.Precision == 0 {
			return "numeric"
		}
		return "numeric(" + itoa(t.Precision) + "," + itoa(t.Scale) + ")"
	case KindString:
		return "text"
	case KindBytes:
		return "bytea"
	case KindBool:
		return "boolean"
	case KindDate:
		return "date"
	case KindDateTime:
		return "timestamp"
	case KindUUID:
		return "uuid"
	case KindINet:
		return "inet"
	case KindJSON:
		return "jsonb"
	case KindArray:
		if t.Elem == nil {
			return "text[]"
		}
		return t.Elem.RenderPG() + "[]"
	default:
		return "text"
	}
}
