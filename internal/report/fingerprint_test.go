package report

import (
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/envelope"
)

func fingerprint(t *testing.T, r *Run, shape, sum string) string {
	t.Helper()
	r.SetShape("db", "t", shape)
	if err := r.SetChecksum("db", "t", sum); err != nil {
		t.Fatal(err)
	}
	return r.Table("db", "t").Fingerprint
}

func TestFingerprint(t *testing.T) {
	plain := fingerprint(t, &Run{}, "s", "1")
	if plain == "" || plain != fingerprint(t, &Run{}, "s", "1") {
		t.Error("not the same for the same table")
	}
	if plain == fingerprint(t, &Run{}, "s", "2") || plain == fingerprint(t, &Run{}, "r", "1") || plain == fingerprint(t, &Run{}, "s1", "") {
		t.Error("the same for another table")
	}

	// An encrypted dump: none without a key, since the manifest is
	// readable and the fingerprint is of the content.
	enc := func() *Run { return &Run{to: []*envelope.PublicKey{{}}} }
	if fp := fingerprint(t, enc(), "s", "1"); fp != "" {
		t.Errorf("an encrypted dump without a key shows %s", fp)
	}
	keyed := func(key string) (*Run, string) {
		r := enc()
		r.UseFingerprintKey([]byte(key))
		return r, fingerprint(t, r, "s", "1")
	}
	k1, a := keyed(strings.Repeat("a", 32))
	k2, b := keyed(strings.Repeat("b", 32))
	if a == "" || a == b || a == plain || k1.FingerprintKeyID == "" || k1.FingerprintKeyID == k2.FingerprintKeyID {
		t.Errorf("under two keys: %s %s", a, b)
	}
}
