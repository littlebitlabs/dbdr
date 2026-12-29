package clickhouse

import (
	"reflect"
	"testing"
)

// Bug 0034: a running INSERT is looked for as a native load writes it, and as
// a portable one does, which spells a name that is not plain in another way.
func TestInsertsInto(t *testing.T) {
	if got, want := insertsInto("d", "t"), []string{"INSERT INTO `d`.`t`"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	got := insertsInto("d", "a-b")
	if want := []string{"INSERT INTO `d`.`a-b`", `INSERT INTO ` + "`d`.`a" + `\x2d` + "b`"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if q, _ := portableInsert("d", "a-b", nil); len(q) < len(got[1]) || q[:len(got[1])] != got[1] {
		t.Errorf("a portable load sends %q", q)
	}
}
