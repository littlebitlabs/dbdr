package portable

import (
	"math/big"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

// Every digit of a decimal is kept, however many there are (bug 0031).
func TestFormatNumericIsExact(t *testing.T) {
	for i := range 20_000 {
		digits := []byte{byte('1' + rand.IntN(9))}
		for range rand.IntN(75) {
			digits = append(digits, byte('0'+rand.IntN(10)))
		}
		n, _ := new(big.Int).SetString(string(digits), 10)
		scale := rand.IntN(40)
		if i%2 == 0 {
			n.Neg(n)
		}
		got := formatNumeric(pgtype.Numeric{Int: n, Exp: int32(-scale), Valid: true})
		back, ok := new(big.Rat).SetString(got)
		want := new(big.Rat).SetFrac(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil))
		if !ok || back.Cmp(want) != 0 || strings.ContainsAny(got, "eE") {
			t.Fatalf("%s with scale %d became %s", n, scale, got)
		}
	}
	for want, n := range map[string]pgtype.Numeric{
		"124234835852570687100": {Int: big.NewInt(1242348358525706871), Exp: 2, Valid: true},
		"0.5":                   {Int: big.NewInt(5), Exp: -1, Valid: true},
		"0":                     {Int: big.NewInt(0), Exp: -4, Valid: true},
		"NaN":                   {NaN: true, Valid: true},
		"infinity":              {InfinityModifier: pgtype.Infinity, Valid: true},
		"-infinity":             {InfinityModifier: pgtype.NegativeInfinity, Valid: true},
	} {
		if got := formatNumeric(n); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
