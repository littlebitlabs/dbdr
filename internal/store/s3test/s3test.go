// Package s3test is a small S3 server for tests: multipart uploads,
// checksums, versions, ranges and conditions, in memory, with failures on
// request. It does not check signatures; the integration harness does
// that with a real server.
package s3test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var timeZero time.Time

type object struct {
	data    []byte
	etag    string
	version string
}

// Server holds the state; lock Mu to look at it while requests run.
type Server struct {
	URL string

	Mu        sync.Mutex
	Versioned bool
	objects   map[string][]object // by "bucket/key", newest last
	uploads   map[string]map[int]object
	n         int

	// Fail is asked before each request is served and may answer it.
	Fail func(op string, w http.ResponseWriter, r *http.Request) bool
	// After is called when a request has been served, before the answer
	// is sent; true drops the answer.
	After func(op string, r *http.Request) bool
	// Ops lists the operations served.
	Ops []string
}

// New starts a server for the test, and sets credentials for it.
func New(t *testing.T) *Server {
	t.Helper()
	for k, v := range map[string]string{"AWS_ACCESS_KEY_ID": "test", "AWS_SECRET_ACCESS_KEY": "test", "AWS_SESSION_TOKEN": "",
		"AWS_CONFIG_FILE": t.TempDir() + "/none", "AWS_SHARED_CREDENTIALS_FILE": t.TempDir() + "/none", "AWS_REGION": "us-east-1",
		"AWS_ENDPOINT_URL": "", "AWS_ENDPOINT_URL_S3": "", "AWS_PROFILE": ""} {
		t.Setenv(k, v)
	}
	s := &Server{objects: map[string][]object{}, uploads: map[string]map[int]object{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Get returns the current content of bucket/key.
func (s *Server) Get(name string) ([]byte, bool) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	o := s.objects[name]
	if len(o) == 0 {
		return nil, false
	}
	return o[len(o)-1].data, true
}

// Set stores an object as if someone else had.
func (s *Server) Set(name string, data []byte) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.store(name, data, "")
}

// Names lists the objects.
func (s *Server) Names() []string {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	names := []string{}
	for k, o := range s.objects {
		if len(o) > 0 {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return names
}

// Uploads is how many uploads are neither completed nor aborted.
func (s *Server) Uploads() int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return len(s.uploads)
}

func (s *Server) store(name string, data []byte, suffix string) object {
	s.n++
	o := object{data: data, etag: fmt.Sprintf(`"%032x%s"`, s.n, suffix), version: fmt.Sprintf("v%d", s.n)}
	if s.Versioned {
		s.objects[name] = append(s.objects[name], o)
	} else {
		s.objects[name] = []object{o}
	}
	return o
}

// Error answers with an S3 error.
func Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}

func operation(r *http.Request, key string) string {
	q := r.URL.Query()
	switch r.Method {
	case http.MethodPost:
		if q.Has("uploads") {
			return "create"
		}
		return "complete"
	case http.MethodPut:
		if q.Has("partNumber") {
			return "part"
		}
		return "put"
	case http.MethodDelete:
		if q.Has("uploadId") {
			return "abort"
		}
		return "delete"
	case http.MethodHead:
		return "head"
	}
	if key == "" {
		return "list"
	}
	return "get"
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	_, key, _ := strings.Cut(name, "/")
	op := operation(r, key)
	body, _ := io.ReadAll(r.Body)
	if s.Fail != nil && s.Fail(op, w, r) {
		return
	}
	rec := httptest.NewRecorder()
	s.Mu.Lock()
	s.Ops = append(s.Ops, op)
	s.serve(op, name, body, rec, r)
	s.Mu.Unlock()
	if s.After != nil && s.After(op, r) {
		panic(http.ErrAbortHandler)
	}
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

func (s *Server) serve(op, name string, body []byte, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("uploadId")
	if op == "put" || op == "part" {
		sum := sha256.Sum256(body)
		if want := r.Header.Get("X-Amz-Checksum-Sha256"); want != "" && want != base64.StdEncoding.EncodeToString(sum[:]) {
			Error(w, 400, "BadDigest")
			return
		}
	}
	if (op == "part" || op == "complete" || op == "abort") && s.uploads[id] == nil {
		Error(w, 404, "NoSuchUpload")
		return
	}
	current := s.objects[name]
	switch op {
	case "create":
		s.n++
		id := fmt.Sprintf("u%d", s.n)
		s.uploads[id] = map[int]object{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case "part":
		n, _ := strconv.Atoi(q.Get("partNumber"))
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256(body))
		s.uploads[id][n] = object{data: body, etag: etag}
		w.Header().Set("ETag", etag)
	case "complete":
		var in struct {
			Part []struct {
				PartNumber     int
				ETag           string
				ChecksumSHA256 string
			}
		}
		_ = xml.Unmarshal(body, &in)
		var all bytes.Buffer
		for i, p := range in.Part {
			have, ok := s.uploads[id][p.PartNumber]
			if !ok || strings.Trim(have.etag, `"`) != strings.Trim(p.ETag, `"`) || p.PartNumber != i+1 {
				Error(w, 400, "InvalidPart")
				return
			}
			all.Write(have.data)
		}
		delete(s.uploads, id)
		o := s.store(name, all.Bytes(), fmt.Sprintf("-%d", len(in.Part)))
		if s.Versioned {
			w.Header().Set("X-Amz-Version-Id", o.version)
		}
		fmt.Fprintf(w, "<CompleteMultipartUploadResult><ETag>%s</ETag></CompleteMultipartUploadResult>", o.etag)
	case "abort":
		delete(s.uploads, id)
		w.WriteHeader(204)
	case "put":
		o := s.store(name, body, "")
		if s.Versioned {
			w.Header().Set("X-Amz-Version-Id", o.version)
		}
		w.Header().Set("ETag", o.etag)
	case "delete":
		kept := []object{}
		for _, o := range current {
			if v := q.Get("versionId"); v != "" && o.version != v {
				kept = append(kept, o)
			}
		}
		s.objects[name] = kept
		w.WriteHeader(204)
	case "head", "get":
		if len(current) == 0 {
			Error(w, 404, "NoSuchKey")
			return
		}
		o := current[len(current)-1]
		if m := r.Header.Get("If-Match"); m != "" && m != o.etag {
			Error(w, 412, "PreconditionFailed")
			return
		}
		w.Header().Set("ETag", o.etag)
		if s.Versioned {
			w.Header().Set("X-Amz-Version-Id", o.version)
		}
		http.ServeContent(w, r, "", timeZero, bytes.NewReader(o.data))
	case "list":
		bucket := strings.TrimSuffix(name, "/")
		fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated>")
		for k, o := range s.objects {
			if rest, ok := strings.CutPrefix(k, bucket+"/"); ok && len(o) > 0 && strings.HasPrefix(rest, q.Get("prefix")) {
				fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", rest)
			}
		}
		fmt.Fprint(w, "</ListBucketResult>")
	}
}
