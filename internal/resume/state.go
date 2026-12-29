// Package resume keeps the state of a run that a later run can go on
// with (issue #36; docs/design/0036-resume.md): how far a dump or a
// restore got, in one small local file, replaced whole after each step.
//
// The state holds names, counts and positions. It holds no row, no key
// and no password.
package resume

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// version is the version of the state file's layout.
const version = 2

// Settings is what a run was asked for, by name. A run that goes on with
// a state must have been asked for the same.
type Settings map[string]string

// head is what the state of a dump and of a restore have in common.
type head struct {
	Version     int         `json:"state_version"`
	Command     string      `json:"command"`
	DbdrVersion string      `json:"dbdr_version"`
	Settings    Settings    `json:"settings"`
	Runs        []time.Time `json:"runs"` // when each run began
}

// file is a state file in use by this process.
type file struct {
	path string
	lock *os.File
}

func refuse(format string, args ...any) error {
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf(format, args...))
}

// open locks the state file at path and reads it into state, whose head
// is h. found is false if there is none yet.
func open(path string, state any, h *head, want head) (f *file, found bool, err error) {
	lock, err := takeLock(path)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if err != nil {
			_ = lock.Close()
		}
	}()
	f = &file{path: path, lock: lock}

	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		*h = want
		return f, false, nil
	}
	if err != nil {
		return nil, false, exitcode.Wrap(exitcode.Usage, fmt.Errorf("--resume: %w", err))
	}
	bad := func(why string) error {
		return refuse("--resume=%s cannot be continued: %s. Repeat the command that began it, or delete the file to start from the beginning", path, why)
	}
	// The head first: a file of another layout must not be read as this.
	var have head
	if json.Unmarshal(data, &have) != nil || have.Version == 0 {
		return nil, false, bad("it is not a state file of dbdr")
	}
	switch {
	case have.Version != version || have.DbdrVersion != want.DbdrVersion:
		return nil, false, bad(fmt.Sprintf("dbdr %s wrote it, and this is %s", have.DbdrVersion, want.DbdrVersion))
	case have.Command != want.Command:
		return nil, false, bad(fmt.Sprintf("it belongs to a %s, and this is a %s", have.Command, want.Command))
	}
	if diff := differences(have.Settings, want.Settings); len(diff) > 0 {
		return nil, false, bad("that run was started differently: " + strings.Join(diff, "; "))
	}
	if err := json.Unmarshal(data, state); err != nil {
		return nil, false, bad(err.Error())
	}
	h.Runs = append(h.Runs, want.Runs...)
	return f, true, nil
}

func takeLock(path string) (*os.File, error) {
	name := path + ".lock"
	for {
		l, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, exitcode.Wrap(exitcode.Usage, fmt.Errorf("--resume: %w", err))
		}
		if err := lockFile(l); err != nil {
			_ = l.Close()
			return nil, refuse("--resume=%s is in use by another run of dbdr (%v)", path, err)
		}
		// The run that had the lock may have removed the file between
		// the two calls; this lock would then keep nobody out.
		mine, err1 := l.Stat()
		named, err2 := os.Stat(name)
		if err1 == nil && err2 == nil && os.SameFile(mine, named) {
			return l, nil
		}
		_ = l.Close()
	}
}

func differences(have, want Settings) []string {
	names := map[string]bool{}
	for n := range have {
		names[n] = true
	}
	for n := range want {
		names[n] = true
	}
	var diff []string
	for n := range names {
		if have[n] != want[n] {
			diff = append(diff, fmt.Sprintf("%s was %q and is now %q", n, have[n], want[n]))
		}
	}
	sort.Strings(diff)
	return diff
}

// save replaces the state file. A reader, and a run after a crash, sees
// the old state or the new one.
func (f *file) save(state any) error {
	data, err := json.MarshalIndent(state, "", " ")
	if err != nil {
		return err
	}
	if err := f.replace(append(data, '\n')); err != nil {
		return fmt.Errorf("write the state file: %w", err)
	}
	return nil
}

func (f *file) replace(data []byte) error {
	tmp := f.path + ".tmp"
	w, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	if err == nil {
		err = w.Sync()
	}
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, f.path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(f.path)); err == nil {
		_ = d.Sync() // not every system can
		_ = d.Close()
	}
	return nil
}

// close gives the state file up. With remove, the run needs it no more.
func (f *file) close(remove bool) {
	if f == nil || f.lock == nil {
		return
	}
	if remove {
		_ = os.Remove(f.path)
	}
	// While the lock is held; see takeLock.
	_ = os.Remove(f.path + ".lock")
	_ = f.lock.Close()
	f.lock = nil
}
