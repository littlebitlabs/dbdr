package schema

import (
	"strconv"
	"strings"
)

// ParseCHType parses a ClickHouse column type string into the neutral
// IR. ok is false for a type this doesn't recognize (the caller should
// fall back to a safe default, e.g. KindString, and warn).
func ParseCHType(chType string) (t Type, nullable bool, ok bool) {
	s := strings.TrimSpace(chType)

	if inner, ok2 := unwrap(s, "Nullable("); ok2 {
		innerType, _, ok3 := ParseCHType(inner)
		return innerType, true, ok3
	}
	if inner, ok2 := unwrap(s, "LowCardinality("); ok2 {
		return ParseCHType(inner)
	}
	if inner, ok2 := unwrap(s, "Array("); ok2 {
		elem, nullable, ok3 := ParseCHType(inner)
		if !ok3 {
			return Type{}, false, false
		}
		elem.Nullable = nullable
		return Type{Kind: KindArray, Elem: &elem}, false, true
	}
	if strings.HasPrefix(s, "Enum8(") || strings.HasPrefix(s, "Enum16(") {
		// Labels/ordinals folded into plain string -- see the README for
		// why this is a deliberate simplification, not an oversight.
		return Type{Kind: KindString}, false, true
	}
	if strings.HasPrefix(s, "FixedString(") {
		return Type{Kind: KindBytes}, false, true
	}
	if inner, ok2 := unwrap(s, "DateTime64("); ok2 {
		// The time zone after the precision is for display only.
		digits, _, _ := strings.Cut(inner, ",")
		p, err := strconv.Atoi(strings.TrimSpace(digits))
		return Type{Kind: KindDateTime, Width: 64, Precision: p}, false, err == nil
	}
	if strings.HasPrefix(s, "DateTime(") {
		return Type{Kind: KindDateTime, Width: 32}, false, true
	}
	if strings.HasPrefix(s, "Decimal(") {
		p, sc, ok2 := parsePrecScale(strings.TrimSuffix(strings.TrimPrefix(s, "Decimal("), ")"))
		if !ok2 {
			return Type{}, false, false
		}
		return Type{Kind: KindDecimal, Precision: p, Scale: sc}, false, true
	}

	switch s {
	case "UInt8":
		return Type{Kind: KindUint, Width: 8}, false, true
	case "UInt16":
		return Type{Kind: KindUint, Width: 16}, false, true
	case "UInt32":
		return Type{Kind: KindUint, Width: 32}, false, true
	case "UInt64":
		return Type{Kind: KindUint, Width: 64}, false, true
	case "Int8":
		return Type{Kind: KindInt, Width: 8}, false, true
	case "Int16":
		return Type{Kind: KindInt, Width: 16}, false, true
	case "Int32":
		return Type{Kind: KindInt, Width: 32}, false, true
	case "Int64":
		return Type{Kind: KindInt, Width: 64}, false, true
	case "Float32":
		return Type{Kind: KindFloat, Width: 32}, false, true
	case "Float64":
		return Type{Kind: KindFloat, Width: 64}, false, true
	case "String":
		return Type{Kind: KindString}, false, true
	case "Date":
		return Type{Kind: KindDate, Width: 16}, false, true
	case "Date32":
		return Type{Kind: KindDate, Width: 32}, false, true
	case "DateTime":
		return Type{Kind: KindDateTime, Width: 32}, false, true
	case "Bool":
		return Type{Kind: KindBool}, false, true
	case "UUID":
		return Type{Kind: KindUUID}, false, true
	case "IPv4":
		return Type{Kind: KindINet, Width: 32}, false, true
	case "IPv6":
		return Type{Kind: KindINet, Width: 128}, false, true
	}

	return Type{}, false, false
}

// RenderCH renders t as a ClickHouse column type string.
func (t Type) RenderCH() string {
	switch t.Kind {
	case KindInt:
		return "Int" + widthStr(t.Width, 32)
	case KindUint:
		return "UInt" + widthStr(t.Width, 32)
	case KindFloat:
		return "Float" + widthStr(t.Width, 64)
	case KindDecimal:
		switch {
		case t.Precision == 0:
			return "String" // no Decimal holds every numeric
		case t.Scale < 0:
			// numeric(5,-2) is rounded to hundreds, and has 7 digits.
			return "Decimal(" + itoa(t.Precision-t.Scale) + ",0)"
		}
		return "Decimal(" + itoa(t.Precision) + "," + itoa(t.Scale) + ")"
	case KindString, KindBytes, KindJSON, KindINet:
		return "String"
	case KindBool:
		return "Bool"
	case KindDate:
		if t.Width == 32 {
			return "Date32"
		}
		return "Date"
	case KindDateTime:
		if t.Width == 64 {
			return "DateTime64(" + itoa(t.Precision) + ")"
		}
		return "DateTime"
	case KindUUID:
		return "UUID"
	case KindArray:
		if t.Elem == nil {
			return "Array(String)"
		}
		if t.Elem.Nullable {
			return "Array(Nullable(" + t.Elem.RenderCH() + "))"
		}
		return "Array(" + t.Elem.RenderCH() + ")"
	default:
		return "String"
	}
}

func unwrap(s, prefix string) (inner string, ok bool) {
	if !strings.HasPrefix(s, prefix) || !strings.HasSuffix(s, ")") {
		return "", false
	}
	body := s[len(prefix) : len(s)-1]
	depth := 0
	for _, r := range body {
		switch r {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return "", false // unbalanced -- the outer ")" wasn't actually this wrapper's
			}
			depth--
		}
	}
	if depth != 0 {
		return "", false
	}
	return body, true
}
