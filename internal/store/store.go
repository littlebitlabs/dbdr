// Package store is where the files of a dump are kept: a local
// directory, or a bucket of an S3-compatible service (issue #37;
// docs/design/0037-s3-storage.md). A path that starts with "s3://" names
// an object; any other path is a local file.
package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Scheme is how the path of an object starts.
const Scheme = "s3://"

// IsRemote reports whether p names an object, not a local file.
func IsRemote(p string) bool { return strings.HasPrefix(p, Scheme) }

// remote is the S3 client of this process, set once by Use.
var remote *S3

// Use sets the client every s3:// path goes through. nil removes it.
func Use(s *S3) { remote = s }

func client(p string) (*S3, string, error) {
	bucket, key, err := Split(p)
	if err != nil {
		return nil, "", err
	}
	if remote == nil {
		return nil, "", fmt.Errorf("%s: object storage was not set up", p)
	}
	if bucket != remote.bucketOf(p) {
		return nil, "", fmt.Errorf("%s: not a bucket of this run", p)
	}
	return remote, key, nil
}

// Split cuts an s3:// path into its bucket and its key, and refuses one
// that would not mean the same to everything that reads it.
func Split(p string) (bucket, key string, err error) {
	bucket, key, _ = strings.Cut(strings.TrimPrefix(p, Scheme), "/")
	if !IsRemote(p) || bucket == "" || strings.ContainsAny(bucket, "@:?#\\ ") {
		return "", "", fmt.Errorf("%q is not an object's path: write s3://<bucket>/<key>", p)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", fmt.Errorf("%q does not name an object: write s3://<bucket>/<key>, with no empty part, \".\" or \"..\" in the key", p)
		}
	}
	return bucket, key, nil
}

// File is a file open for reading.
type File interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

type localFile struct {
	*os.File
	size int64
}

func (f localFile) Size() int64 { return f.size }

// Open opens p for reading. The error for a file that does not exist is
// fs.ErrNotExist in both kinds of place.
func Open(p string) (File, error) {
	if IsRemote(p) {
		s, key, err := client(p)
		if err != nil {
			return nil, err
		}
		return s.open(p, key)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return localFile{f, info.Size()}, nil
}

// ReadFile returns the content of p.
func ReadFile(p string) ([]byte, error) {
	if !IsRemote(p) {
		return os.ReadFile(p)
	}
	f, err := Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.NewSectionReader(f, 0, f.Size()))
}

// Size returns the size of p.
func Size(p string) (int64, error) {
	if IsRemote(p) {
		s, key, err := client(p)
		if err != nil {
			return 0, err
		}
		h, err := s.head(p, key)
		if err != nil {
			return 0, err
		}
		return h.size, nil
	}
	info, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Exists reports whether p is there. For a local file any failure to
// look means no; for an object a failure that is not "no such object" is
// an error, since the object may well be there.
func Exists(p string) (bool, error) {
	_, err := Size(p)
	if err == nil {
		return true, nil
	}
	if !IsRemote(p) || errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// List returns the paths that start with prefix and end with suffix,
// within prefix's own directory.
func List(prefix, suffix string) ([]string, error) {
	if !IsRemote(prefix) {
		return listDir(prefix, suffix)
	}
	s, key, err := client(prefix)
	if err != nil {
		return nil, err
	}
	return s.list(prefix, key, suffix)
}

// listDir returns the files whose path starts with prefix, with the
// directory spelled as it is there. filepath.Glob would shorten it, and
// read it as a pattern (bug 0024).
func listDir(prefix, suffix string) ([]string, error) {
	dir, start := filepath.Split(prefix)
	in := dir
	if in == "" {
		in = "."
	}
	entries, err := os.ReadDir(in)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && len(n) >= len(start)+len(suffix) && strings.HasPrefix(n, start) && strings.HasSuffix(n, suffix) {
			paths = append(paths, dir+n)
		}
	}
	return paths, nil
}

// Create starts the object p. It exists only after Commit; until then,
// and if the run fails, there is nothing under its name.
func Create(p string) (io.WriteCloser, error) {
	s, key, err := client(p)
	if err != nil {
		return nil, err
	}
	return s.create(p, key)
}

// Remove deletes a local file, or gives up an object that Create started.
// A file that does not exist is no error.
func Remove(p string) error {
	if IsRemote(p) {
		s, _, err := client(p)
		if err != nil {
			return err
		}
		return s.abandon(p)
	}
	for i, l := range staged {
		if l.path == p {
			staged = slices.Delete(staged, i, i+1)
			return l.discard()
		}
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Uploaded returns the size and SHA-256 of what was written to the object
// p in this run. ok is false for a local file.
func Uploaded(p string) (size int64, sum string, ok bool) {
	if !IsRemote(p) || remote == nil {
		return 0, "", false
	}
	return remote.uploaded(p)
}

// WriteFile writes a whole small file at once, readable by its owner
// only: a reader sees all of it or nothing.
func WriteFile(p string, data []byte) error {
	if IsRemote(p) {
		s, key, err := client(p)
		if err != nil {
			return err
		}
		return s.put(p, key, data)
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Commit makes every object of the run, and every local file made with
// CreateKept, appear under its name.
func Commit() error {
	for _, l := range staged {
		if err := l.commit(); err != nil {
			return err
		}
	}
	if remote == nil {
		return nil
	}
	return remote.commit()
}

// Rollback gives up every object of the run, also those Commit has made
// appear, and returns one line for each it could not take back.
func Rollback() []string {
	var left []string
	for _, l := range staged {
		if err := l.discard(); err != nil {
			left = append(left, err.Error())
		}
	}
	staged = nil
	if remote != nil {
		left = append(left, remote.rollback()...)
	}
	return left
}

// Dir is the directory of p.
func Dir(p string) string {
	if IsRemote(p) {
		return p[:strings.LastIndexByte(p, '/')]
	}
	return filepath.Dir(p)
}

// Join is the path rel, which is written with slashes, has from dir.
func Join(dir, rel string) string {
	if IsRemote(dir) {
		return Scheme + path.Join(strings.TrimPrefix(dir, Scheme), rel)
	}
	return filepath.Join(dir, filepath.FromSlash(rel))
}

// Rel is the path of p as seen from dir, written with slashes. Both are
// local, or both are in one bucket.
func Rel(dir, p string) string {
	if IsRemote(dir) != IsRemote(p) {
		return p
	}
	a, b := strings.TrimPrefix(dir, Scheme), strings.TrimPrefix(p, Scheme)
	rel, err := filepath.Rel(filepath.FromSlash(a), filepath.FromSlash(b))
	if err != nil {
		return filepath.ToSlash(p)
	}
	return filepath.ToSlash(rel)
}
