package postgres

import (
	"strings"
	"testing"
)

// Bug 0034: the server cuts a name after 63 bytes, and no session's name is
// the beginning of another's, or one would be ended with it.
func TestSessionName(t *testing.T) {
	const run = "dbdr-0123456789abcdef"
	a, b := sessionName(run, 1), sessionName(run, 12)
	if strings.HasPrefix(b, a) {
		t.Errorf("%q begins with %q", b, a)
	}
	if !strings.HasPrefix(a, run+"-") {
		t.Errorf("%q does not begin with the run's name", a)
	}
	if n := len(sessionName(run, 1<<40)); n > 63 {
		t.Errorf("a name of %d bytes", n)
	}
}
