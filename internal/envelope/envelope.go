// Package envelope encrypts a dump file to one or more public keys as it
// is written, and reads it back at any position with a matching private
// key (issue #28; docs/design/0028-encrypt-to-public-key.md has the
// format and the reasons for it).
//
// A container is a header and a sequence of chunks. The header carries a
// random AES-256 key, wrapped to each recipient. The chunks carry the
// content, each sealed with that key together with its number, whether
// it is the last one, and a hash of the header, so that a file that was
// cut short, reordered or altered does not open.
package envelope

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
)

const (
	// Ext is what an encrypted file's name ends in.
	Ext = ".enc"
	// Version is the container version this dbdr writes, and the newest
	// it reads. It is the last byte of Magic.
	Version = 1
	// Magic is how a container starts.
	Magic = "DBDRENC\x01"
	// Cipher names how the content is sealed.
	Cipher = "AES-256-GCM"
	// ChunkSize is how much content one chunk holds; the last may hold
	// less.
	ChunkSize = 64 << 10

	// overhead is what sealing adds to a chunk: the nonce and the tag.
	overhead    = 12 + 16
	sealedChunk = ChunkSize + overhead

	keySize       = 32
	maxHeaderSize = 1 << 20
	// maxSeals is how often one key may be used with random nonces
	// (SP 800-38D, section 8.3).
	maxSeals = 1 << 32

	algRSA = "RSA-OAEP-SHA256"
	algEC  = "ECDH-P256-HKDF-SHA256-A256GCM"

	wrapLabel = "dbdr envelope v1 data key"
)

type header struct {
	Cipher      string      `json:"cipher"`
	DbdrVersion string      `json:"dbdr_version"`
	Recipients  []recipient `json:"recipients"`
}

// recipient is the data key wrapped to one public key.
type recipient struct {
	KeyID     string `json:"key_id"`
	Alg       string `json:"alg"`
	Ephemeral []byte `json:"ephemeral,omitempty"`
	Wrapped   []byte `json:"wrapped"`
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	// The nonce is made inside Go's cryptographic module and travels in
	// front of the ciphertext.
	return cipher.NewGCMWithRandomNonce(block)
}

// box seals and opens numbered chunks under one key.
type box struct {
	aead  cipher.AEAD
	aad   [sha256.Size + 8 + 1]byte
	seals uint64
}

func newBox(key []byte, context [sha256.Size]byte) (*box, error) {
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	b := &box{aead: aead}
	copy(b.aad[:], context[:])
	return b, nil
}

func (b *box) bind(index int64, last bool) []byte {
	binary.BigEndian.PutUint64(b.aad[sha256.Size:], uint64(index))
	b.aad[len(b.aad)-1] = 0
	if last {
		b.aad[len(b.aad)-1] = 1
	}
	return b.aad[:]
}

// seal appends the sealed chunk to dst.
func (b *box) seal(dst, plain []byte, index int64, last bool) ([]byte, error) {
	if b.seals >= maxSeals {
		return nil, errors.New("the file is too large to be encrypted under one key")
	}
	b.seals++
	return b.aead.Seal(dst, nil, plain, b.bind(index, last)), nil
}

func (b *box) open(dst, sealed []byte, index int64, last bool) ([]byte, error) {
	return b.aead.Open(dst, nil, sealed, b.bind(index, last))
}

func newKey() []byte {
	key := make([]byte, keySize)
	_, _ = rand.Read(key) // never fails: Go ends the program instead
	return key
}

// kek derives the key that wraps the data key for an EC recipient.
func kek(shared []byte, ephemeral, static *ecdh.PublicKey) (cipher.AEAD, error) {
	info := algEC + "\x00" + wrapLabel + "\x00" + string(ephemeral.Bytes()) + string(static.Bytes())
	key, err := hkdf.Key(sha256.New, shared, nil, info, keySize)
	if err != nil {
		return nil, err
	}
	return newGCM(key)
}

func wrap(dataKey []byte, to *PublicKey) (recipient, error) {
	r := recipient{KeyID: to.id}
	if to.rsa != nil {
		r.Alg = algRSA
		var err error
		r.Wrapped, err = rsa.EncryptOAEP(sha256.New(), rand.Reader, to.rsa, dataKey, []byte(wrapLabel))
		return r, err
	}
	r.Alg = algEC
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return r, err
	}
	shared, err := eph.ECDH(to.ec)
	if err != nil {
		return r, err
	}
	aead, err := kek(shared, eph.PublicKey(), to.ec)
	if err != nil {
		return r, err
	}
	r.Ephemeral = eph.PublicKey().Bytes()
	r.Wrapped = aead.Seal(nil, nil, dataKey, []byte(wrapLabel))
	return r, nil
}

var errUnwrap = errors.New("its data key does not unwrap: the header was altered")

func unwrap(r recipient, key *PrivateKey) ([]byte, error) {
	var dataKey []byte
	var err error
	switch {
	case r.Alg == algRSA && key.rsa != nil:
		dataKey, err = rsa.DecryptOAEP(sha256.New(), nil, key.rsa, r.Wrapped, []byte(wrapLabel))
	case r.Alg == algEC && key.ec != nil:
		var eph *ecdh.PublicKey
		if eph, err = ecdh.P256().NewPublicKey(r.Ephemeral); err != nil {
			return nil, errUnwrap
		}
		var shared []byte
		if shared, err = key.ec.ECDH(eph); err != nil {
			return nil, errUnwrap
		}
		var aead cipher.AEAD
		if aead, err = kek(shared, eph, key.ec.PublicKey()); err != nil {
			return nil, err
		}
		dataKey, err = aead.Open(nil, nil, r.Wrapped, []byte(wrapLabel))
	default:
		return nil, errUnwrap
	}
	if err != nil || len(dataKey) != keySize {
		return nil, errUnwrap
	}
	return dataKey, nil
}

// Writer encrypts what is written to it. Nothing plain reaches the
// writer below it, and at most one chunk is held in memory.
type Writer struct {
	w     io.Writer
	box   *box
	buf   []byte // content of the chunk being filled
	out   []byte
	index int64
	err   error
}

// NewWriter writes a container's header to w and returns the Writer for
// its content. Close must be called to finish the container; it does not
// close w.
func NewWriter(w io.Writer, to []*PublicKey) (*Writer, error) {
	if len(to) == 0 {
		return nil, errors.New("encrypt: no public key given")
	}
	dataKey := newKey()
	h := header{Cipher: Cipher, DbdrVersion: formatver.Writer}
	seen := map[string]bool{}
	for _, k := range to {
		if seen[k.id] {
			continue
		}
		seen[k.id] = true
		r, err := wrap(dataKey, k)
		if err != nil {
			return nil, fmt.Errorf("encrypt to key %s: %w", k.id, err)
		}
		h.Recipients = append(h.Recipients, r)
	}
	hj, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	if len(hj) > maxHeaderSize {
		return nil, fmt.Errorf("encrypt: too many public keys (%d)", len(h.Recipients))
	}
	head := append([]byte(Magic), binary.BigEndian.AppendUint32(nil, uint32(len(hj)))...)
	head = append(head, hj...)
	b, err := newBox(dataKey, sha256.Sum256(head))
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(head); err != nil {
		return nil, err
	}
	return &Writer{w: w, box: b, buf: make([]byte, 0, ChunkSize), out: make([]byte, 0, sealedChunk)}, nil
}

func (w *Writer) flush(last bool) error {
	out, err := w.box.seal(w.out[:0], w.buf, w.index, last)
	if err != nil {
		return err
	}
	if _, err := w.w.Write(out); err != nil {
		return err
	}
	w.index++
	w.buf = w.buf[:0]
	return nil
}

func (w *Writer) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		if w.err != nil {
			return n, w.err
		}
		// A full chunk is written only when more follows: until then it
		// may be the last.
		if len(w.buf) == ChunkSize {
			if w.err = w.flush(false); w.err != nil {
				return n, w.err
			}
		}
		m := min(ChunkSize-len(w.buf), len(p))
		w.buf = append(w.buf, p[:m]...)
		p = p[m:]
		n += m
	}
	return n, nil
}

// Close writes the last chunk. Without it the container does not open.
func (w *Writer) Close() error {
	if w.err != nil {
		return w.err
	}
	err := w.flush(true)
	w.err = errors.New("encrypt: write after Close")
	return err
}

// IsContainer reports whether a file that starts with start is a
// container, of whatever version.
func IsContainer(start []byte) bool {
	name := Magic[:len(Magic)-1]
	return len(start) >= len(Magic) && string(start[:len(name)]) == name
}

// Reader reads the content of a container, at any position. Every chunk
// is authenticated each time it is read. It may be used by several
// goroutines.
type Reader struct {
	name   string
	r      io.ReaderAt
	start  int64 // where chunk 0 is
	chunks int64
	body   int64 // bytes from start to the end of the file

	mu     sync.Mutex
	box    *box
	sealed []byte
	plain  []byte
	have   int64 // the chunk in plain, or -1
}

func altered(name, format string, args ...any) error {
	return exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s: %s", name, fmt.Sprintf(format, args...)))
}

// NewReader reads the header of the container in r, which is size bytes
// long, and unwraps its data key with key. name is the file's name, for
// messages. The content has not been checked yet; see Verify.
func NewReader(name string, r io.ReaderAt, size int64, key *PrivateKey) (*Reader, error) {
	fixed := make([]byte, len(Magic)+4)
	if _, err := r.ReadAt(fixed, 0); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, altered(name, "the encrypted file is cut short: it ends inside its header")
		}
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if !IsContainer(fixed) {
		return nil, altered(name, "not a file encrypted by dbdr")
	}
	if v := fixed[len(Magic)-1]; v != Version {
		return nil, altered(name, "encrypted container version %d, and this dbdr reads version %d; use a newer dbdr", v, Version)
	}
	n := int64(binary.BigEndian.Uint32(fixed[len(Magic):]))
	if n > maxHeaderSize {
		return nil, altered(name, "the header of the encrypted file was altered")
	}
	head := make([]byte, int64(len(fixed))+n)
	if int64(len(head)) > size {
		return nil, altered(name, "the encrypted file is cut short: it ends inside its header")
	}
	if _, err := r.ReadAt(head, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	var h header
	if err := json.Unmarshal(head[len(fixed):], &h); err != nil {
		return nil, altered(name, "the header of the encrypted file was altered (%v)", err)
	}
	if h.Cipher != Cipher {
		return nil, altered(name, "encrypted with %q, which this dbdr does not know", h.Cipher)
	}
	ids := make([]string, len(h.Recipients))
	for i, rc := range h.Recipients {
		ids[i] = rc.KeyID
	}
	if key == nil {
		return nil, exitcode.Wrap(exitcode.Usage, fmt.Errorf("%s is encrypted, to key %s; give the private key's file with --decrypt-key", name, strings.Join(ids, ", ")))
	}
	var dataKey []byte
	for _, rc := range h.Recipients {
		if rc.KeyID != key.id {
			continue
		}
		var err error
		if dataKey, err = unwrap(rc, key); err != nil {
			return nil, altered(name, "%v", err)
		}
		break
	}
	if dataKey == nil {
		return nil, altered(name, "wrong key: the file is encrypted to key %s, and --decrypt-key is key %s", strings.Join(ids, ", "), key.id)
	}

	b, err := newBox(dataKey, sha256.Sum256(head))
	if err != nil {
		return nil, err
	}
	er := &Reader{name: name, r: r, start: int64(len(head)), body: size - int64(len(head)), box: b, have: -1}
	er.chunks = (er.body + sealedChunk - 1) / sealedChunk
	tail := er.body - (er.chunks-1)*sealedChunk
	if er.chunks == 0 || tail < overhead || (tail == overhead && er.chunks > 1) {
		return nil, altered(name, "the encrypted file is cut short or was altered: its length is not one that dbdr writes")
	}
	return er, nil
}

// Size is the length of the content.
func (r *Reader) Size() int64 { return r.body - r.chunks*overhead }

// load puts chunk i into r.plain. r.mu is held.
func (r *Reader) load(i int64) error {
	if r.have == i {
		return nil
	}
	r.have = -1
	if r.sealed == nil {
		r.sealed = make([]byte, sealedChunk)
		r.plain = make([]byte, 0, ChunkSize)
	}
	sealed := r.sealed[:min(sealedChunk, r.body-i*sealedChunk)]
	if n, err := r.r.ReadAt(sealed, r.start+i*sealedChunk); n < len(sealed) {
		if errors.Is(err, io.EOF) {
			return altered(r.name, "the encrypted file became shorter while it was read")
		}
		return fmt.Errorf("read %s: %w", r.name, err)
	}
	last := i == r.chunks-1
	plain, err := r.box.open(r.plain[:0], sealed, i, last)
	if err != nil {
		if last {
			return altered(r.name, "the encrypted file was altered or cut short: its last chunk (%d of %d) is not authentic", i+1, r.chunks)
		}
		return altered(r.name, "the encrypted file was altered: chunk %d of %d is not authentic", i+1, r.chunks)
	}
	r.plain, r.have = plain, i
	return nil
}

// ReadAt implements io.ReaderAt on the content.
func (r *Reader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("envelope: negative offset")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for n < len(p) {
		pos := off + int64(n)
		if pos >= r.Size() {
			return n, io.EOF
		}
		if err := r.load(pos / ChunkSize); err != nil {
			return n, err
		}
		n += copy(p[n:], r.plain[pos%ChunkSize:])
	}
	return n, nil
}

// Verify authenticates every chunk, first to last. After it, the content
// is known to be whole and as it was written.
func (r *Reader) Verify() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.have = -1
	for i := range r.chunks {
		if err := r.load(i); err != nil {
			return err
		}
	}
	return nil
}

// Seal encrypts a small piece of content held in memory.
func Seal(content []byte, to []*PublicKey) ([]byte, error) {
	var buf bytes.Buffer
	w, err := NewWriter(&buf, to)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(content); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Unseal is the reverse of Seal.
func Unseal(name string, sealed []byte, key *PrivateKey) ([]byte, error) {
	r, err := NewReader(name, bytes.NewReader(sealed), int64(len(sealed)), key)
	if err != nil {
		return nil, err
	}
	content := make([]byte, r.Size())
	if _, err := r.ReadAt(content, 0); err != nil {
		return nil, err
	}
	// An empty container has a chunk too, and it must be authentic.
	return content, r.Verify()
}
