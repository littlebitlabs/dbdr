// Package jsonentry reads and writes the JSON entries of a native archive
// that are held in memory as a whole. An entry is compressed, so its size
// says nothing about what it takes: both sides keep to a limit (bug 0037).
package jsonentry

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

// Max is the longest entry, in bytes. A million partitions take about half.
const Max = 64 << 20

// Decode reads v from r, the content of the entry name.
func Decode(r io.Reader, name string, v any) error {
	lr := &io.LimitedReader{R: r, N: Max + 1}
	err := json.NewDecoder(lr).Decode(v)
	switch {
	case lr.N == 0:
		err = fmt.Errorf("%s is longer than %d MiB, the most that an archive may hold of it", name, Max>>20)
	case err != nil:
		err = fmt.Errorf("%s: %w", name, err)
	}
	return exitcode.Wrap(exitcode.Archive, err)
}

// Encode writes v as the content of the entry name. If it would be too long
// to be read back nothing is written, and the error ends with hint.
func Encode(w io.Writer, name string, v any, hint string) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > Max {
		err := fmt.Errorf("%s would be longer than %d MiB, the most that an archive may hold of it", name, Max>>20)
		if hint != "" {
			err = fmt.Errorf("%w. %s", err, hint)
		}
		return err
	}
	_, err = w.Write(data)
	return err
}
