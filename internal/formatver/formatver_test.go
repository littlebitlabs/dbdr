package formatver

import (
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	for _, v := range []int{0, 1, Current, Increment, QualifiedNames, OwnTableViews, EscapedNames, WideValues, LargeObjects} {
		if err := Check("f", v, "v1"); err != nil {
			t.Errorf("version %d must be accepted: %v", v, err)
		}
	}
	err := Check("dump.zip", newest+1, "v9.9.9")
	if err == nil {
		t.Fatal("a newer version must be refused")
	}
	for _, want := range []string{"dump.zip", "v9.9.9", "Nothing was changed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q does not mention %q", err, want)
		}
	}
	if Check("f", -1, "") == nil {
		t.Error("a negative version must be refused")
	}
}

func TestNativeComment(t *testing.T) {
	v, w := ParseNativeComment(NativeComment(Current, "d", "", false))
	if v != Current || w != Writer {
		t.Errorf("round trip: got %d %q", v, w)
	}
	// An increment has a version that a dbdr from before refuses.
	c := NativeComment(Current, "d", "b", false)
	if v, _ := ParseNativeComment(c); v <= Current {
		t.Errorf("an increment has version %d", v)
	}
	if d, b := NativeIDs(c); d != "d" || b != "b" {
		t.Errorf("IDs %q %q", d, b)
	}
	// The highest version that the archive needs.
	for _, base := range []string{"", "b"} {
		if v, _ := ParseNativeComment(NativeComment(OwnTableViews, "d", base, false)); v != OwnTableViews {
			t.Errorf("base %q: version %d, want %d", base, v, OwnTableViews)
		}
	}
	if NativeRebuildsMVData(c) || NativeRebuildsMVData("") || !NativeRebuildsMVData(NativeComment(Current, "d", "", true)) {
		t.Error("whether the dump was made with --rebuild-mv-data is lost")
	}
	for _, c := range []string{"", "made by hand", `{"format":"other","format_version":7}`} {
		if v, _ := ParseNativeComment(c); v != 0 {
			t.Errorf("comment %q: got version %d, want 0 (unversioned)", c, v)
		}
	}
	if v, w := ParseNativeComment(`{"format":"dbdr-native","format_version":7,"dbdr_version":"v9"}`); v != 7 || w != "v9" {
		t.Errorf("got %d %q", v, w)
	}
}
