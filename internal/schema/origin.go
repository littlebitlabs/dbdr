package schema

import (
	"encoding/json"
	"strings"
)

// originCommentPrefix marks a column comment (or the tail of one) as
// carrying dbdr's own record of a column's original engine-neutral type,
// for the case where the destination engine has no type that round-trips
// it losslessly on its own -- e.g. ClickHouse's UInt64 has no matching
// Postgres integer type (its range exceeds bigint's signed max) and maps
// to numeric(20,0); with no marker, a later dump of that numeric(20,0)
// column has no way to know it was ever anything but a plain decimal, so
// it comes back as ClickHouse Decimal(20,0) instead of UInt64 -- still
// numerically correct, but a different (and, for a 64-bit hash/ID
// column, meaningfully heavier) type. A later dump checks for this
// prefix before falling back to inferring the type from the
// destination's own native type string.
const originCommentPrefix = "dbdr:origin="

// EncodeComment builds the comment to write for a column on the
// destination, embedding t as a recovery marker after userComment (if
// any) so a later dump can reconstruct the exact original type instead
// of inferring a possibly lossy one from the destination's native type.
// userComment is preserved unmodified -- the marker is always appended,
// never overwrites it. Returns "" (write no comment at all) if there's
// nothing to say.
func EncodeComment(t Type, userComment string) string {
	blob, err := json.Marshal(t)
	if err != nil {
		return userComment // Type is plain data and this never actually fails; fail open rather than lose a real comment
	}
	marker := originCommentPrefix + string(blob)
	if userComment == "" {
		return marker
	}
	return userComment + "\n" + marker
}

// DecodeComment splits raw (as read back from a destination's own
// catalog) into the original user comment and, if present, the
// recovered origin Type. ok is false for a comment dbdr never wrote
// (no marker present, or one that doesn't parse -- e.g. hand-edited) --
// callers should fall back to inferring the type from the destination's
// native type string in that case, and treat all of raw as the comment.
func DecodeComment(raw string) (userComment string, origin *Type, ok bool) {
	idx := strings.LastIndex(raw, originCommentPrefix)
	if idx == -1 {
		return raw, nil, false
	}
	blob := raw[idx+len(originCommentPrefix):]
	var t Type
	if err := json.Unmarshal([]byte(blob), &t); err != nil {
		return raw, nil, false
	}
	return strings.TrimSuffix(raw[:idx], "\n"), &t, true
}

// Recover is the type of a column whose comment says origin, and which the
// engine has as native. The origin is the better one, but for dates and
// times: a marker by an older dbdr does not say what the source held, and
// the column may have been made wider since, or into text, to hold what
// did not fit (bug 0027). exact says that the engine has a type for each
// Width, so that native tells more than any marker. standIn is the type
// that dbdr gives a column for an origin there: a number whose column has
// another one was changed since, and its values may not fit the origin.
func Recover(native, origin Type, exact bool, standIn func(Type) (Type, bool)) Type {
	switch {
	case origin.Kind == KindArray && native.Kind == KindArray && origin.Elem != nil && native.Elem != nil:
		elem := Recover(*native.Elem, *origin.Elem, exact, standIn)
		elem.Nullable = native.Elem.Nullable
		origin.Elem = &elem
	case native.Unlimited():
		return native // it is read as text, which only a decimal takes
	case origin.Kind == KindInt, origin.Kind == KindUint, origin.Kind == KindFloat, origin.Kind == KindDecimal:
		if is, ok := standIn(origin); ok && !is.sameNumber(native) {
			return native
		}
	case origin.Kind != KindDate && origin.Kind != KindDateTime:
	case native.Kind == origin.Kind && (exact || origin.Width == 0), native.Kind == KindString:
		return native
	}
	return origin
}

func (t Type) sameNumber(u Type) bool {
	return t.Kind == u.Kind && t.Width == u.Width && t.Precision == u.Precision && t.Scale == u.Scale
}

// StandInCH is the type that a column for t has in ClickHouse, as it is
// read back from there, and StandInPG that in PostgreSQL.
func StandInCH(t Type) (Type, bool) {
	is, _, ok := ParseCHType(t.RenderCH())
	return is, ok
}

func StandInPG(t Type) (Type, bool) { return ParsePGType(t.RenderPG()) }
