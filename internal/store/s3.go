package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

const (
	// MaxParts is how many parts S3 allows an upload to have.
	MaxParts = 10000
	// MinPartSize and MaxPartSize are S3's bounds for a part, the last
	// one of an upload excepted.
	MinPartSize = 5 << 20
	MaxPartSize = 5 << 30
	// DefaultPartSize is the part size of a run that needs no larger one.
	DefaultPartSize = 32 << 20

	// blockSize is how much of an object one request reads, and
	// maxBlocks how many blocks of one object are kept in memory.
	blockSize = 8 << 20
	maxBlocks = 3
	// readAttempts bounds the requests for one block whose answer breaks
	// off. The SDK repeats a request that fails before its answer starts.
	readAttempts = 6

	rollbackTimeout = time.Minute
)

// Options is what the --s3-* flags say.
type Options struct {
	Endpoint  string
	Region    string
	PathStyle *bool // nil: in the path if there is an endpoint
	AllowHTTP bool
	PartSize  int64 // 0 is DefaultPartSize

	// Buckets are the ones the run's paths name.
	Buckets []string
}

// S3 is the client of one run.
type S3 struct {
	ctx      context.Context
	api      *s3.Client
	buckets  []string
	partSize int64
	// checksums is false if AWS_REQUEST_CHECKSUM_CALCULATION says so.
	checksums bool

	mu      sync.Mutex
	uploads []*upload
}

func usage(format string, args ...any) error {
	return exitcode.Wrap(exitcode.Usage, fmt.Errorf(format, args...))
}

func checkEndpoint(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return usage("the S3 endpoint must be a URL such as https://s3.example.com, without a user name or a query")
	}
	if u.Scheme == "http" && !allowHTTP {
		return usage("the S3 endpoint %s is not encrypted: the dump would be readable on the network. Use https://, or pass --s3-allow-http to accept that", raw)
	}
	return nil
}

// checkCredentialsFile refuses a shared credentials file others can read,
// the rule --password-file has.
func checkCredentialsFile() error {
	p := os.Getenv("AWS_SHARED_CREDENTIALS_FILE")
	if p == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		p = filepath.Join(home, ".aws", "credentials")
	}
	info, err := os.Stat(p)
	if err != nil || runtime.GOOS == "windows" {
		return nil
	}
	if info.Mode().Perm()&0o077 != 0 {
		return usage("the credentials file %s can be read by other users (mode %04o); run: chmod 600 %s", p, info.Mode().Perm(), p)
	}
	return nil
}

// NewS3 sets up the client. ctx ends every request of the run except
// those of a rollback. It finds the credentials, and so fails here if
// there are none.
func NewS3(ctx context.Context, o Options) (*S3, error) {
	if o.Endpoint != "" {
		if err := checkEndpoint(o.Endpoint, o.AllowHTTP); err != nil {
			return nil, err
		}
	}
	load := []func(*config.LoadOptions) error{
		config.WithRetryer(func() aws.Retryer {
			return retry.NewStandard(func(so *retry.StandardOptions) { so.MaxAttempts = 8 })
		}),
	}
	if o.Region != "" {
		load = append(load, config.WithRegion(o.Region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, load...)
	if err != nil {
		return nil, usage("S3 settings: %w", err)
	}

	endpoint := ""
	set := func(so *s3.Options) {
		if o.Endpoint != "" {
			so.BaseEndpoint = aws.String(o.Endpoint)
		}
		// Of a range, which is all dbdr reads, there is no checksum.
		so.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		endpoint = aws.ToString(so.BaseEndpoint)
		so.UsePathStyle = endpoint != ""
		if o.PathStyle != nil {
			so.UsePathStyle = *o.PathStyle
		}
		if so.Region == "" && endpoint != "" {
			so.Region = "us-east-1" // what services without regions expect
		}
	}
	api := s3.NewFromConfig(cfg, set)
	if endpoint != "" && o.Endpoint == "" { // from the environment
		if err := checkEndpoint(endpoint, o.AllowHTTP); err != nil {
			return nil, err
		}
	}
	if api.Options().Region == "" {
		return nil, usage("no region for S3: pass --s3-region or set AWS_REGION")
	}

	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return nil, usage("no credentials for S3. Set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or name a credentials file with AWS_SHARED_CREDENTIALS_FILE: %w", err)
	}
	if creds.Source != config.CredentialsSourceName {
		if err := checkCredentialsFile(); err != nil {
			return nil, err
		}
	}

	s := &S3{ctx: ctx, api: api, buckets: o.Buckets, partSize: o.PartSize,
		checksums: api.Options().RequestChecksumCalculation != aws.RequestChecksumCalculationWhenRequired}
	if s.partSize == 0 {
		s.partSize = DefaultPartSize
	}
	return s, nil
}

// SetPartSize sets the part size of the uploads started from now on.
func (s *S3) SetPartSize(n int64) { s.partSize = min(max(n, MinPartSize), MaxPartSize) }

// PartSizeFor is the part size for a run whose largest object may have
// estimate bytes.
func PartSizeFor(estimate int64) int64 {
	const mib = 1 << 20
	n := (estimate/MaxParts + mib) / mib * mib
	return min(max(n, DefaultPartSize), MaxPartSize)
}

func (s *S3) bucketOf(p string) string {
	b, _, _ := strings.Cut(strings.TrimPrefix(p, Scheme), "/")
	if slices.Contains(s.buckets, b) {
		return b
	}
	return ""
}

var errUploadGone = errors.New("the service no longer has the unfinished upload (a lifecycle rule of the bucket may have removed it)")

func isStatus(err error, status int) bool {
	var re *smithyhttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == status
}

func isCode(err error, code string) bool {
	var ae smithy.APIError
	return errors.As(err, &ae) && ae.ErrorCode() == code
}

// first explains the failure of the first request for an object, which is
// where a wrong endpoint, bucket or credential shows.
func first(p, doing string, err error) error {
	return exitcode.Wrap(exitcode.Connect, fmt.Errorf("%s: %s: %w", p, doing, err))
}

// ---------------------------------------------------------------- write

// upload is one object being written: a multipart upload, or a small
// object put at once (put). The service shows no object until a multipart
// upload is completed.
type upload struct {
	s    *S3
	path string
	key  string
	id   string // of the multipart upload; "" for put

	partSize int64
	hold     int64  // bytes to keep back beyond a full part; see CreateKept
	buf      []byte // the part being filled
	spare    []byte // the buffer of the part that was sent before
	next     int32
	sent     chan error // the part on its way, or nil
	parts    []types.CompletedPart
	err      error

	size   int64
	hash   hash.Hash
	closed bool

	tried   bool // a request that makes the object appear was sent
	done    bool // and succeeded
	version string
}

func (s *S3) create(p, key string) (io.WriteCloser, error) {
	in := &s3.CreateMultipartUploadInput{Bucket: aws.String(s.bucketOf(p)), Key: &key}
	if s.checksums {
		in.ChecksumAlgorithm = types.ChecksumAlgorithmSha256
	}
	out, err := s.api.CreateMultipartUpload(s.ctx, in)
	if err != nil {
		return nil, first(p, "start the upload", err)
	}
	u := &upload{s: s, path: p, key: key, id: aws.ToString(out.UploadId), partSize: s.partSize, next: 1, hash: sha256.New()}
	s.mu.Lock()
	s.uploads = append(s.uploads, u)
	s.mu.Unlock()
	return u, nil
}

func (u *upload) bucket() *string { return aws.String(u.s.bucketOf(u.path)) }

func (u *upload) Write(p []byte) (int, error) {
	if u.closed {
		return 0, fs.ErrClosed
	}
	n := 0
	for len(p) > 0 {
		if u.err != nil {
			return n, u.err
		}
		m := int(min(u.partSize+u.hold-int64(len(u.buf)), int64(len(p))))
		u.buf = append(u.buf, p[:m]...)
		_, _ = u.hash.Write(p[:m])
		p, n, u.size = p[m:], n+m, u.size+int64(m)
		if int64(len(u.buf)) == u.partSize+u.hold {
			u.send(int(u.partSize))
		}
	}
	return n, u.err
}

// wait waits for the part on its way.
func (u *upload) wait() {
	if u.sent != nil {
		if err := <-u.sent; err != nil && u.err == nil {
			u.err = err
		}
		u.sent = nil
	}
}

// send sends the filled part while the next one fills: two parts are in
// memory, and one request at a time is under way. The part is the first n
// bytes of what is held.
func (u *upload) send(n int) {
	u.wait()
	if u.err != nil {
		return
	}
	if u.next > MaxParts {
		u.err = fmt.Errorf("%s: the upload has used all %d parts S3 allows, of %d MiB each; run the dump again with a larger --s3-part-size", u.path, MaxParts, u.partSize>>20)
		return
	}
	data, num := u.buf[:n], u.next
	u.buf, u.spare = append(u.spare[:0], u.buf[n:]...), data
	u.next++
	u.parts = append(u.parts, types.CompletedPart{PartNumber: aws.Int32(num)})
	part := &u.parts[len(u.parts)-1]
	sent := make(chan error, 1)
	u.sent = sent
	go func() { sent <- u.sendPart(data, num, part) }()
}

func (u *upload) sendPart(data []byte, num int32, part *types.CompletedPart) error {
	in := &s3.UploadPartInput{Bucket: u.bucket(), Key: &u.key, UploadId: &u.id, PartNumber: &num,
		Body: bytes.NewReader(data), ContentLength: aws.Int64(int64(len(data)))}
	if u.s.checksums {
		sum := sha256.Sum256(data)
		in.ChecksumSHA256 = aws.String(base64.StdEncoding.EncodeToString(sum[:]))
		part.ChecksumSHA256 = in.ChecksumSHA256
	}
	out, err := u.s.api.UploadPart(u.s.ctx, in)
	if err != nil {
		if isCode(err, "NoSuchUpload") {
			return fmt.Errorf("%s: %w", u.path, errUploadGone)
		}
		return fmt.Errorf("%s: upload part %d: %w", u.path, num, err)
	}
	part.ETag = out.ETag
	return nil
}

// Close sends the last part. The object still does not exist; see commit.
func (u *upload) Close() error {
	if u.closed {
		return u.err
	}
	if len(u.buf) > 0 || u.next == 1 { // an empty object has one empty part
		u.send(len(u.buf))
	}
	u.wait()
	u.closed, u.buf, u.spare = true, nil, nil
	return u.err
}

// settle sends what is held in memory, so that a program that has u's
// state can go on from here. It cannot if that is less than S3 takes as
// a part that is not the last.
func (u *upload) settle() (bool, error) {
	if n := int64(len(u.buf)); n > 0 && !u.closed {
		// Parts sent early use up the parts an upload may have.
		if n < MinPartSize || u.next > MaxParts/2 {
			return false, u.err
		}
		u.send(len(u.buf))
	}
	u.wait()
	return u.err == nil, u.err
}

func (u *upload) state() (State, error) {
	h, err := u.hash.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return State{}, err
	}
	st := State{Path: u.path, Size: u.size, Closed: u.closed, Upload: u.id, Hash: h}
	for _, p := range u.parts {
		st.Parts = append(st.Parts, Part{ETag: aws.ToString(p.ETag), SHA256: aws.ToString(p.ChecksumSHA256)})
	}
	return st, nil
}

// reopen goes on with an upload an earlier run left.
func (s *S3) reopen(key string, st State) (*upload, error) {
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(st.Hash); err != nil || st.Upload == "" {
		return nil, fmt.Errorf("%s: the state of the upload cannot be read", st.Path)
	}
	u := &upload{s: s, path: st.Path, key: key, id: st.Upload, partSize: s.partSize, hold: MinPartSize, hash: h,
		size: st.Size, closed: st.Closed, next: int32(len(st.Parts)) + 1}
	for i, p := range st.Parts {
		cp := types.CompletedPart{PartNumber: aws.Int32(int32(i) + 1), ETag: aws.String(p.ETag)}
		if p.SHA256 != "" {
			cp.ChecksumSHA256 = aws.String(p.SHA256)
		}
		u.parts = append(u.parts, cp)
	}
	s.mu.Lock()
	s.uploads = append(s.uploads, u)
	s.mu.Unlock()
	return u, nil
}

// suspend leaves the uploads as they are, for a later run.
func (s *S3) suspend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.uploads {
		u.wait()
	}
	s.uploads = nil
}

func (s *S3) uploaded(p string) (int64, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.uploads {
		if u.path == p && u.closed && u.err == nil {
			return u.size, hex.EncodeToString(u.hash.Sum(nil)), true
		}
	}
	return 0, "", false
}

func (s *S3) commit() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.uploads {
		if !u.closed || u.err != nil {
			return fmt.Errorf("%s: the upload is not whole", u.path)
		}
	}
	for _, u := range s.uploads {
		if u.done {
			continue
		}
		u.tried = true
		out, err := s.api.CompleteMultipartUpload(s.ctx, &s3.CompleteMultipartUploadInput{
			Bucket: u.bucket(), Key: &u.key, UploadId: &u.id,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: u.parts},
		})
		if err != nil {
			// The answer to a first request that succeeded may have been
			// lost, and its repetition finds no upload any more.
			if isCode(err, "NoSuchUpload") {
				if version, ours := u.find(s.ctx); ours {
					u.done, u.version = true, version
					continue
				}
				return fmt.Errorf("%s: %w", u.path, errUploadGone)
			}
			return fmt.Errorf("%s: complete the upload: %w", u.path, err)
		}
		u.done, u.version = true, aws.ToString(out.VersionId)
	}
	return nil
}

// put writes a small object at once.
func (s *S3) put(p, key string, data []byte) error {
	u := &upload{s: s, path: p, key: key, size: int64(len(data)), hash: sha256.New(), closed: true, tried: true}
	_, _ = u.hash.Write(data)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploads = append(s.uploads, u)
	in := &s3.PutObjectInput{Bucket: u.bucket(), Key: &key, Body: bytes.NewReader(data), ContentLength: aws.Int64(u.size)}
	if s.checksums {
		in.ChecksumSHA256 = aws.String(base64.StdEncoding.EncodeToString(u.hash.Sum(nil)))
	}
	out, err := s.api.PutObject(s.ctx, in)
	if err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	u.done, u.version = true, aws.ToString(out.VersionId)
	return nil
}

// find looks at what is under u's name and reports whether it is what u
// wrote, as far as size and number of parts tell.
func (u *upload) find(ctx context.Context) (version string, ours bool) {
	h, err := u.s.api.HeadObject(ctx, &s3.HeadObjectInput{Bucket: u.bucket(), Key: &u.key})
	if err != nil {
		return "", false
	}
	_, count, multipart := strings.Cut(strings.Trim(aws.ToString(h.ETag), `"`), "-")
	ours = aws.ToInt64(h.ContentLength) == u.size && multipart == (u.id != "")
	if multipart {
		ours = ours && count == fmt.Sprint(len(u.parts))
	}
	return aws.ToString(h.VersionId), ours
}

// undo makes sure that nothing of u is left. The run's own context may be
// cancelled, so ctx is another.
func (u *upload) undo(ctx context.Context) error {
	u.wait()
	u.closed, u.buf, u.spare = true, nil, nil
	if u.err == nil {
		u.err = errors.New("given up")
	}
	if !u.done && u.id != "" {
		_, err := u.s.api.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: u.bucket(), Key: &u.key, UploadId: &u.id})
		if err != nil && !isCode(err, "NoSuchUpload") {
			return fmt.Errorf("the upload could not be aborted (%w); it is no object, but its parts are kept until the bucket's lifecycle rule removes them", err)
		}
		if err == nil {
			return nil // it was still an upload, so never an object
		}
	}
	if !u.tried {
		return nil
	}
	if !u.done {
		version, ours := u.find(ctx)
		if !ours {
			return nil
		}
		u.version = version
	}
	in := &s3.DeleteObjectInput{Bucket: u.bucket(), Key: &u.key}
	if u.version != "" && u.version != "null" {
		in.VersionId = &u.version
	}
	if _, err := u.s.api.DeleteObject(ctx, in); err != nil {
		return fmt.Errorf("the object could not be deleted (%w); it is part of a dump that failed", err)
	}
	return nil
}

func (s *S3) cleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(s.ctx), rollbackTimeout)
}

// abandon gives up the object p.
func (s *S3) abandon(p string) error {
	ctx, cancel := s.cleanupContext()
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, u := range s.uploads {
		if u.path == p {
			s.uploads = slices.Delete(s.uploads, i, i+1)
			if err := u.undo(ctx); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			return nil
		}
	}
	return nil
}

func (s *S3) rollback() []string {
	ctx, cancel := s.cleanupContext()
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	var left []string
	for _, u := range s.uploads {
		if err := u.undo(ctx); err != nil {
			left = append(left, fmt.Sprintf("%s: %v", u.path, err))
		}
	}
	s.uploads = nil
	return left
}

// CheckWrite proves that p could be written, and leaves nothing: it
// starts an upload and aborts it.
func (s *S3) CheckWrite(p string) error {
	_, key, err := Split(p)
	if err != nil {
		return err
	}
	if _, err := s.create(p, key); err != nil {
		return err
	}
	return s.abandon(p)
}

// ----------------------------------------------------------------- read

type headInfo struct {
	size int64
	etag string
}

func (s *S3) head(p, key string) (headInfo, error) {
	h, err := s.api.HeadObject(s.ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucketOf(p)), Key: &key})
	switch {
	case err == nil:
		return headInfo{aws.ToInt64(h.ContentLength), aws.ToString(h.ETag)}, nil
	case isStatus(err, http.StatusNotFound):
		return headInfo{}, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	case isStatus(err, http.StatusForbidden):
		return headInfo{}, first(p, "refused; if the credential may not list the bucket, S3 says the same of an object that does not exist", err)
	}
	return headInfo{}, first(p, "open", err)
}

func (s *S3) list(prefix, key, suffix string) ([]string, error) {
	bucket := s.bucketOf(prefix)
	pages := s3.NewListObjectsV2Paginator(s.api, &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: &key})
	var found []string
	for pages.HasMorePages() {
		page, err := pages.NextPage(s.ctx)
		if err != nil {
			return nil, first(prefix+"*", "list the bucket", err)
		}
		for _, o := range page.Contents {
			rest := strings.TrimPrefix(aws.ToString(o.Key), key)
			if strings.HasSuffix(rest, suffix) && !strings.Contains(rest, "/") {
				found = append(found, prefix+rest)
			}
		}
	}
	return found, nil
}

// object is an object open for reading. It may be used by several
// goroutines.
type object struct {
	s    *S3
	path string
	key  string
	headInfo

	mu     sync.Mutex
	blocks []block // the one used last is last
}

type block struct {
	index int64
	data  []byte
}

func (s *S3) open(p, key string) (File, error) {
	h, err := s.head(p, key)
	if err != nil {
		return nil, err
	}
	return &object{s: s, path: p, key: key, headInfo: h}, nil
}

func (o *object) Size() int64  { return o.size }
func (o *object) Close() error { o.mu.Lock(); o.blocks = nil; o.mu.Unlock(); return nil }

func (o *object) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for n < len(p) {
		pos := off + int64(n)
		if pos >= o.size {
			return n, io.EOF
		}
		data, err := o.block(pos / blockSize)
		if err != nil {
			return n, err
		}
		n += copy(p[n:], data[pos%blockSize:])
	}
	return n, nil
}

func (o *object) block(i int64) ([]byte, error) {
	for j, b := range o.blocks {
		if b.index == i {
			o.blocks = append(slices.Delete(o.blocks, j, j+1), b)
			return b.data, nil
		}
	}
	var buf []byte
	if len(o.blocks) >= maxBlocks {
		buf = o.blocks[0].data[:0]
		o.blocks = slices.Delete(o.blocks, 0, 1)
	}
	start := i * blockSize
	size := min(blockSize, o.size-start)
	if int64(cap(buf)) < size {
		buf = make([]byte, size)
	}
	buf = buf[:size]
	if err := o.fetch(buf, start); err != nil {
		return nil, err
	}
	o.blocks = append(o.blocks, block{i, buf})
	return buf, nil
}

// fetch reads len(buf) bytes at start. The request is for the object as
// it was when it was opened: one that was replaced since is an error.
func (o *object) fetch(buf []byte, start int64) error {
	var err error
	for attempt := range readAttempts {
		if attempt > 0 {
			select {
			case <-o.s.ctx.Done():
				return o.s.ctx.Err()
			case <-time.After(time.Duration(1<<(attempt-1)) * 200 * time.Millisecond):
			}
		}
		var out *s3.GetObjectOutput
		out, err = o.s.api.GetObject(o.s.ctx, &s3.GetObjectInput{
			Bucket: aws.String(o.s.bucketOf(o.path)), Key: &o.key, IfMatch: &o.etag,
			Range: aws.String(fmt.Sprintf("bytes=%d-%d", start, start+int64(len(buf))-1)),
		})
		if isStatus(err, http.StatusPreconditionFailed) || isStatus(err, http.StatusNotFound) {
			return exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s was replaced or deleted while it was read: %w", o.path, err))
		}
		if err != nil {
			break // the SDK has repeated it
		}
		if have := aws.ToInt64(out.ContentLength); have != int64(len(buf)) {
			_ = out.Body.Close()
			return fmt.Errorf("%s: asked for %d bytes at %d, the service sent %d", o.path, len(buf), start, have)
		}
		_, err = io.ReadFull(out.Body, buf)
		_ = out.Body.Close()
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("read %s: %w", o.path, err)
}
