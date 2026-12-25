package exitcode

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
)

// The numbers are an interface. This test is the list; changing a
// number here is changing what every wrapper script relies on.
func TestCodesAreStable(t *testing.T) {
	want := map[Class]int{
		OK: 0, Other: 1, Usage: 2, Connect: 3, Refused: 4, ConnectionLost: 5, Archive: 6, VerifyFailed: 7,
	}
	if len(Classes()) != len(want) {
		t.Fatalf("Classes() lists %d classes, want %d", len(Classes()), len(want))
	}
	for i, c := range Classes() {
		if Code(c) != want[c] || Code(c) != i {
			t.Errorf("%s: code %d, want %d", c, Code(c), want[c])
		}
	}
	if Code("no such class") != 1 {
		t.Error("an unknown class must exit 1")
	}
}

func TestWrapAndOf(t *testing.T) {
	base := errors.New("boom")
	if Wrap(Usage, nil) != nil {
		t.Error("Wrap(nil) must be nil")
	}
	err := Wrap(Refused, base)
	if err.Error() != "boom" || !errors.Is(err, base) {
		t.Errorf("Wrap must keep the message and the chain: %v", err)
	}
	if Of(fmt.Errorf("outer: %w", err)) != Refused {
		t.Error("the class must survive further wrapping")
	}
	if Of(Wrap(Connect, err)) != Refused {
		t.Error("the class nearest the cause must win")
	}
	if Of(nil) != OK || Of(base) != Other {
		t.Error("nil is OK, an unmarked error is Other")
	}
}

func TestOf_Recognised(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want Class
	}{
		"not a zip":     {fmt.Errorf("open x: %w", zip.ErrFormat), Archive},
		"zip checksum":  {fmt.Errorf("read: %w", zip.ErrChecksum), Archive},
		"reset":         {fmt.Errorf("read: %w", syscall.ECONNRESET), ConnectionLost},
		"broken pipe":   {&net.OpError{Op: "write", Err: syscall.EPIPE}, ConnectionLost},
		"closed":        {fmt.Errorf("x: %w", net.ErrClosed), ConnectionLost},
		"short read":    {fmt.Errorf("x: %w", io.ErrUnexpectedEOF), ConnectionLost},
		"marked short":  {Wrap(Archive, io.ErrUnexpectedEOF), Archive},
		"anything else": {errors.New("syntax error"), Other},
	} {
		if got := Of(tc.err); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}
