// Package largeobject is the form in which a native archive holds the large
// objects of a PostgreSQL database (bug 0033): two entries per database.
//
//   - List: a line of JSON for the whole, then one for each object, by number:
//     size, owner, privileges, comment.
//   - Data: rows of (number, offset, bytes) in PostgreSQL's binary COPY format,
//     by number and offset.
//
// The content is in pieces that begin at a multiple of MaxPiece. One that is
// all zeros is left out unless it is an object's last, so that a hole in an
// object takes no space. The same content always gives the same pieces,
// whichever way it was read from the server.
//
// An archive may come from anyone. What is read is checked against bounds
// before memory is set aside for it, and the dump keeps to the same ones.
package largeobject

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// The entries' names inside a database's folder of an archive.
const (
	ListEntry = "largeobjects.list"
	DataEntry = "largeobjects.data"
)

const (
	// MaxPiece is the most content that one row holds.
	MaxPiece = 1 << 20
	// MaxLine is the longest line of a list. A comment is the only part of
	// one that can be long.
	MaxLine = 16 << 20
	// MaxComment is the most bytes of a comment.
	MaxComment = 1 << 20
	// MaxName is the most bytes of a role's name. A server allows 63 unless
	// it was built with a larger NAMEDATALEN.
	MaxName = 1023
	// MaxGrants is the most privileges of one object. A server has room for
	// fewer: they must fit into one page.
	MaxGrants = 10000
	// maxNames is how much memory the different names of a list may take,
	// each with nameCost more than its length: about 200,000 short ones.
	maxNames = 16 << 20
	nameCost = 64
	// MaxSize is the size PostgreSQL limits a large object to.
	MaxSize = 4 << 40
)

// Values of Header.Held.
const (
	HeldAll  = "all"  // the archive has all objects there were
	HeldNone = "none" // an increment: they are as in the dump before
)

const listVersion = 1

// Header is the first line of a list.
type Header struct {
	Version int    `json:"version"`
	Held    string `json:"held"`
	Count   int64  `json:"count"`
	Bytes   int64  `json:"bytes"` // of content
}

// Object is one large object without its content.
type Object struct {
	OID   uint32 `json:"oid"`
	Size  int64  `json:"size"`
	Owner string `json:"owner"`
	// Privileges is nil for the default ones: the owner has them all. An
	// empty list is none, not even the owner's.
	Privileges Grants `json:"privileges"`
	Comment    string `json:"comment,omitempty"`
}

// Grant is one privilege of a role, or of PUBLIC. A role can have the name
// PUBLIC too.
type Grant struct {
	Role      string `json:"role,omitempty"`
	Public    bool   `json:"public,omitempty"`
	Privilege string `json:"privilege"` // SELECT or UPDATE
	Grantable bool   `json:"grantable,omitempty"`
}

// Grants is a list of privileges. A line of a list has room for millions of
// empty ones, so they are read one by one and counted.
type Grants []Grant

// UnmarshalJSON is part of json.Unmarshaler.
func (g *Grants) UnmarshalJSON(b []byte) error {
	*g = nil
	if string(b) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil {
		return err
	} else if t != json.Delim('[') {
		return errors.New("the privileges are not a list")
	}
	out := Grants{}
	for dec.More() {
		if len(out) == MaxGrants {
			return fmt.Errorf("an object has more than %d privileges", MaxGrants)
		}
		var one Grant
		if err := dec.Decode(&one); err != nil {
			return err
		}
		out = append(out, one)
	}
	*g = out
	return nil
}

// names are the different roles of a list.
type names struct {
	owners, granted map[string]bool
	size            int
}

func (n *names) add(o *Object) error {
	put := func(m *map[string]bool, name string) error {
		if (*m)[name] {
			return nil
		}
		if n.size += len(name) + nameCost; n.size > maxNames {
			return fmt.Errorf("%s names too many different roles: %d by object %d", ListEntry, len(n.owners)+len(n.granted), o.OID)
		}
		if *m == nil {
			*m = map[string]bool{}
		}
		(*m)[name] = true
		return nil
	}
	if err := put(&n.owners, o.Owner); err != nil {
		return err
	}
	for _, g := range o.Privileges {
		if !g.Public {
			if err := put(&n.granted, g.Role); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkText(what, s string, most int) error {
	if len(s) > most {
		return fmt.Errorf("%s has %d bytes, and an archive holds up to %d", what, len(s), most)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", what)
	}
	if strings.ContainsRune(s, 0) {
		return fmt.Errorf("%s has a zero byte in it", what)
	}
	return nil
}

func (o *Object) check() error {
	bad := func(err error) error { return fmt.Errorf("large object %d: %w", o.OID, err) }
	switch {
	case o.OID == 0:
		return errors.New("a large object has the number 0")
	case o.Size < 0 || o.Size > MaxSize:
		return bad(fmt.Errorf("a size of %d bytes", o.Size))
	case o.Owner == "":
		return bad(errors.New("it has no owner"))
	}
	if err := checkText("its owner's name", o.Owner, MaxName); err != nil {
		return bad(err)
	}
	if err := checkText("its comment", o.Comment, MaxComment); err != nil {
		return bad(err)
	}
	if len(o.Privileges) > MaxGrants {
		return bad(fmt.Errorf("it has %d privileges, and an archive holds up to %d", len(o.Privileges), MaxGrants))
	}
	for _, g := range o.Privileges {
		switch {
		case g.Privilege != "SELECT" && g.Privilege != "UPDATE":
			return bad(fmt.Errorf("it has a privilege %q", g.Privilege))
		case g.Public == (g.Role != ""):
			return bad(errors.New("a privilege is of a role or of PUBLIC, one of the two"))
		}
		if err := checkText("a role's name", g.Role, MaxName); err != nil {
			return bad(err)
		}
	}
	return nil
}

func (h *Header) check() error {
	switch {
	case h.Version != listVersion:
		return fmt.Errorf("%s has version %d, and this dbdr reads version %d; use a newer dbdr", ListEntry, h.Version, listVersion)
	case h.Held != HeldAll && h.Held != HeldNone:
		return fmt.Errorf("%s: it holds %q", ListEntry, h.Held)
	case h.Count < 0 || h.Bytes < 0:
		return fmt.Errorf("%s: a count of %d and %d bytes", ListEntry, h.Count, h.Bytes)
	}
	return nil
}

// ListWriter writes a list.
type ListWriter struct {
	w    io.Writer
	h    Header
	seen Header
	last uint32
	meta hash.Hash
	names
}

// NewListWriter begins a list. The header is written at once, so the counts
// must be known; Close checks them.
func NewListWriter(w io.Writer, h Header) (*ListWriter, error) {
	h.Version = listVersion
	if err := h.check(); err != nil {
		return nil, err
	}
	l := &ListWriter{w: w, h: h, meta: sha256.New()}
	line, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	_, err = w.Write(append(line, '\n'))
	return l, err
}

// Add writes an object. They must come by number.
func (l *ListWriter) Add(o *Object) error {
	if err := o.check(); err != nil {
		return err
	}
	if o.OID <= l.last {
		return fmt.Errorf("large object %d comes after %d", o.OID, l.last)
	}
	if err := l.names.add(o); err != nil {
		return err
	}
	line, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if len(line) >= MaxLine {
		return fmt.Errorf("large object %d: its comment and privileges take %d bytes, and an archive holds up to %d of one object", o.OID, len(line), MaxLine)
	}
	l.last = o.OID
	l.seen.Count++
	l.seen.Bytes += o.Size
	line = append(line, '\n')
	_, _ = l.meta.Write(line)
	_, err = l.w.Write(line)
	return err
}

// Meta is a SHA-256 of the lines written: all there is to say of the objects
// but their content.
func (l *ListWriter) Meta() string { return hex.EncodeToString(l.meta.Sum(nil)) }

// Close checks that the list has what its header says.
func (l *ListWriter) Close() error {
	if l.h.Held == HeldAll && (l.seen.Count != l.h.Count || l.seen.Bytes != l.h.Bytes) {
		return fmt.Errorf("the server listed %d large objects of %d bytes, and had counted %d of %d", l.seen.Count, l.seen.Bytes, l.h.Count, l.h.Bytes)
	}
	return nil
}

// List reads a list.
type List struct {
	Header
	sc    *bufio.Scanner
	count int64
	bytes int64
	last  uint32
	names
}

// OpenList reads the header of a list.
func OpenList(r io.Reader) (*List, error) {
	l := &List{sc: bufio.NewScanner(r)}
	l.sc.Buffer(make([]byte, 0, 4096), MaxLine)
	if !l.sc.Scan() {
		if err := l.sc.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", ListEntry, err)
		}
		return nil, fmt.Errorf("%s is empty", ListEntry)
	}
	if err := json.Unmarshal(l.sc.Bytes(), &l.Header); err != nil {
		return nil, fmt.Errorf("%s: %w", ListEntry, err)
	}
	return l, l.Header.check()
}

// Next returns the next object, or io.EOF after the last if the list has
// what its header says.
func (l *List) Next() (*Object, error) {
	if !l.sc.Scan() {
		if err := l.sc.Err(); err != nil {
			return nil, fmt.Errorf("%s: after %d objects: %w", ListEntry, l.count, err)
		}
		if l.Held == HeldAll && (l.count != l.Count || l.bytes != l.Bytes) {
			return nil, fmt.Errorf("%s has %d objects of %d bytes, and says %d of %d: it is cut short or was changed", ListEntry, l.count, l.bytes, l.Count, l.Bytes)
		}
		return nil, io.EOF
	}
	o := &Object{}
	if err := json.Unmarshal(l.sc.Bytes(), o); err != nil {
		return nil, fmt.Errorf("%s: object %d: %w", ListEntry, l.count+1, err)
	}
	if err := o.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", ListEntry, err)
	}
	if l.Held != HeldAll {
		return nil, fmt.Errorf("%s says that nothing changed, and lists object %d", ListEntry, o.OID)
	}
	if o.OID <= l.last {
		return nil, fmt.Errorf("%s: object %d comes after %d", ListEntry, o.OID, l.last)
	}
	if err := l.names.add(o); err != nil {
		return nil, err
	}
	l.last = o.OID
	l.count++
	l.bytes += o.Size
	return o, nil
}

// Roles returns the owners and the other roles that a list names, each once.
func Roles(r io.Reader) (owners, granted []string, err error) {
	l, err := OpenList(r)
	if err != nil {
		return nil, nil, err
	}
	for {
		if _, err := l.Next(); err == io.EOF {
			return sorted(l.owners), sorted(l.granted), nil
		} else if err != nil {
			return nil, nil, err
		}
	}
}

func sorted(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// copyHeader begins a binary COPY stream; -1 as the number of fields ends it.
var (
	copyHeader  = []byte("PGCOPY\n\xff\r\n\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	copyTrailer = []byte{0xff, 0xff}
)

// rowHead is what comes before a row's bytes: the number of fields, and
// three lengths with the number and the offset between them.
const rowHead = 2 + 4 + 4 + 4 + 8 + 4

// RowWriter writes the data entry.
type RowWriter struct {
	w    io.Writer
	head [rowHead]byte
}

// NewRowWriter begins the data entry.
func NewRowWriter(w io.Writer) (*RowWriter, error) {
	_, err := w.Write(copyHeader)
	return &RowWriter{w: w}, err
}

// Row writes one piece.
func (r *RowWriter) Row(oid uint32, off int64, data []byte) error {
	be := binary.BigEndian
	be.PutUint16(r.head[0:], 3)
	be.PutUint32(r.head[2:], 4)
	be.PutUint32(r.head[6:], oid)
	be.PutUint32(r.head[10:], 8)
	be.PutUint64(r.head[14:], uint64(off))
	be.PutUint32(r.head[22:], uint32(len(data)))
	if _, err := r.w.Write(r.head[:]); err != nil {
		return err
	}
	_, err := r.w.Write(data)
	return err
}

// Close ends the entry.
func (r *RowWriter) Close() error {
	_, err := r.w.Write(copyTrailer)
	return err
}

// Decoder takes a binary COPY stream of (number, offset, bytes) as it comes,
// cut anywhere, and gives each row to a function. The bytes are only valid
// during the call.
type Decoder struct {
	row  func(oid uint32, off int64, data []byte) error
	buf  []byte
	need int // length of the row in buf, once its head is there
	any  bool
	done bool
	err  error
}

// NewDecoder returns a Decoder that calls row.
func NewDecoder(row func(oid uint32, off int64, data []byte) error) *Decoder {
	return &Decoder{row: row}
}

func (d *Decoder) Write(p []byte) (int, error) {
	n := len(p)
	for d.err == nil && len(p) > 0 {
		p, d.err = d.step(p)
	}
	return n - len(p), d.err
}

// fill moves bytes of p to buf until it has n.
func (d *Decoder) fill(p []byte, n int) (rest []byte, full bool) {
	take := min(n-len(d.buf), len(p))
	d.buf = append(d.buf, p[:take]...)
	return p[take:], len(d.buf) == n
}

func (d *Decoder) step(p []byte) ([]byte, error) {
	if d.done {
		return p, fmt.Errorf("%s: something follows its end", DataEntry)
	}
	var full bool
	if !d.any {
		if p, full = d.fill(p, len(copyHeader)); full {
			if !bytes.Equal(d.buf, copyHeader) {
				return p, fmt.Errorf("%s does not begin like a binary COPY", DataEntry)
			}
			d.any, d.buf = true, d.buf[:0]
		}
		return p, nil
	}
	if d.need == 0 {
		if len(d.buf) < 2 {
			if p, full = d.fill(p, 2); !full {
				return p, nil
			}
			switch binary.BigEndian.Uint16(d.buf) {
			case 3:
			case 0xffff:
				d.done, d.buf = true, d.buf[:0]
				return p, nil
			default:
				return p, fmt.Errorf("%s: a row has not three fields", DataEntry)
			}
		}
		if p, full = d.fill(p, rowHead); !full {
			return p, nil
		}
		be := binary.BigEndian
		size, off := int32(be.Uint32(d.buf[22:])), int64(be.Uint64(d.buf[14:]))
		switch {
		case be.Uint32(d.buf[2:]) != 4 || be.Uint32(d.buf[10:]) != 8:
			return p, fmt.Errorf("%s: a row is not of (number, offset, bytes)", DataEntry)
		case size < 0 || size > MaxPiece:
			return p, fmt.Errorf("%s: object %d has a piece of %d bytes, and the most is %d", DataEntry, be.Uint32(d.buf[6:]), size, MaxPiece)
		case off < 0 || off > MaxSize-int64(size):
			return p, fmt.Errorf("%s: object %d has a piece at %d", DataEntry, be.Uint32(d.buf[6:]), off)
		}
		d.need = rowHead + int(size)
	}
	if p, full = d.fill(p, d.need); !full {
		return p, nil
	}
	be := binary.BigEndian
	err := d.row(be.Uint32(d.buf[6:]), int64(be.Uint64(d.buf[14:])), d.buf[rowHead:])
	d.need, d.buf = 0, d.buf[:0]
	return p, err
}

// Close reports a stream that has not come to its end.
func (d *Decoder) Close() error {
	if d.err != nil {
		return d.err
	}
	if !d.done {
		return fmt.Errorf("%s is cut short", DataEntry)
	}
	return nil
}

// Pieces makes the pieces of an archive from content that comes in parts of
// any length, by number and offset. What lies between two parts is zeros, as
// it is for the server.
type Pieces struct {
	Out func(oid uint32, off int64, data []byte) error
	// Ended, if set, is called after each object's last piece.
	Ended func(oid uint32, size int64)

	oid uint32
	end int64  // of what has come of the object
	buf []byte // the last bytes of that, from a multiple of MaxPiece
}

// Add takes a part. An empty one says that the object reaches to off.
func (p *Pieces) Add(oid uint32, off int64, data []byte) error {
	if oid != p.oid {
		if oid < p.oid {
			return fmt.Errorf("the content of large object %d came after that of %d", oid, p.oid)
		}
		if err := p.Close(); err != nil {
			return err
		}
		p.oid = oid
	}
	if off < p.end {
		return fmt.Errorf("the content of large object %d came out of order", oid)
	}
	if err := p.zeros(off); err != nil {
		return err
	}
	for len(data) > 0 {
		if len(p.buf) == MaxPiece {
			if err := p.flush(false); err != nil {
				return err
			}
		}
		n := min(MaxPiece-len(p.buf), len(data))
		p.buf = append(p.buf, data[:n]...)
		p.end += int64(n)
		data = data[n:]
	}
	return nil
}

// zeros fills up to off. Whole pieces of zeros are passed over.
func (p *Pieces) zeros(off int64) error {
	if off == p.end {
		return nil
	}
	if start := p.end - int64(len(p.buf)); off > start+MaxPiece {
		if len(p.buf) > 0 {
			p.pad(MaxPiece)
			p.end = start + MaxPiece
			if err := p.flush(false); err != nil {
				return err
			}
		}
		start = (off - 1) / MaxPiece * MaxPiece
		p.end = start
	}
	p.pad(len(p.buf) + int(off-p.end))
	p.end = off
	return nil
}

func (p *Pieces) pad(n int) {
	old := len(p.buf)
	p.buf = slices.Grow(p.buf, n-old)[:n]
	clear(p.buf[old:])
}

func (p *Pieces) flush(last bool) error {
	b := p.buf
	p.buf = p.buf[:0]
	if len(b) == 0 || !last && allZero(b) {
		return nil
	}
	return p.Out(p.oid, p.end-int64(len(b)), b)
}

var zeroPage [4096]byte

func allZero(b []byte) bool {
	for len(b) > len(zeroPage) {
		if !bytes.Equal(b[:len(zeroPage)], zeroPage[:]) {
			return false
		}
		b = b[len(zeroPage):]
	}
	return bytes.Equal(b, zeroPage[:len(b)])
}

// Close writes the last piece.
func (p *Pieces) Close() error {
	if p.oid == 0 {
		return nil
	}
	if err := p.flush(true); err != nil {
		return err
	}
	if p.Ended != nil {
		p.Ended(p.oid, p.end)
	}
	p.oid, p.end = 0, 0
	return nil
}

// Sum is the checksum of all large objects of a database: one SHA-256 over
// the number and size of each, by number, and then over the pieces of all.
type Sum struct{ h hash.Hash }

// NewSum returns an empty Sum.
func NewSum() *Sum { return &Sum{h: sha256.New()} }

// Object adds an object's number and size.
func (s *Sum) Object(oid uint32, size int64) { s.add('o', oid, size, 0) }

// Piece adds a piece. It must be one that Pieces made.
func (s *Sum) Piece(oid uint32, off int64, data []byte) error {
	s.add('p', oid, off, len(data))
	_, _ = s.h.Write(data)
	return nil
}

// Meta adds what the list says of an object. A Sum that is compared with that
// of a manifest or of a server has it not.
func (s *Sum) Meta(o *Object) error {
	line, err := json.Marshal(o)
	if err != nil {
		return err
	}
	s.add('m', o.OID, o.Size, len(line))
	_, _ = s.h.Write(line)
	return nil
}

func (s *Sum) add(kind byte, oid uint32, n int64, size int) {
	var b [17]byte
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:], oid)
	binary.BigEndian.PutUint64(b[5:], uint64(n))
	binary.BigEndian.PutUint32(b[13:], uint32(size))
	_, _ = s.h.Write(b[:])
}

func (s *Sum) String() string { return "dbdr-lo-sha256:" + hex.EncodeToString(s.h.Sum(nil)) }

// Handler is given the objects of an archive, one after the other.
type Handler interface {
	Begin(o *Object) error
	// Piece is a part of the object that was begun. What no piece covers is
	// zeros. data is only valid during the call.
	Piece(off int64, data []byte) error
	End() error
}

// Read reads the two entries side by side and checks one against the other.
// It reads both to their end: only there does a zip file say whether an entry
// is what was written.
func Read(list, data io.Reader, h Handler) error {
	l, err := OpenList(list)
	if err != nil {
		return err
	}
	var cur *Object
	var end int64
	finish := func() error {
		if cur == nil {
			return nil
		}
		if end != cur.Size {
			return fmt.Errorf("%s: object %d ends at %d, and the list says that it has %d bytes", DataEntry, cur.OID, end, cur.Size)
		}
		cur = nil
		return h.End()
	}
	next := func() error {
		if err := finish(); err != nil {
			return err
		}
		o, err := l.Next()
		if err != nil {
			return err
		}
		cur, end = o, 0
		return h.Begin(o)
	}
	d := NewDecoder(func(oid uint32, off int64, b []byte) error {
		for cur == nil || cur.OID < oid {
			if err := next(); err == io.EOF {
				return fmt.Errorf("%s has content of object %d, which is not in the list", DataEntry, oid)
			} else if err != nil {
				return err
			}
		}
		switch {
		case cur.OID != oid:
			return fmt.Errorf("%s has content of object %d, which is not in the list or comes too late", DataEntry, oid)
		case off < end:
			return fmt.Errorf("%s: object %d has a piece at %d after one that ends at %d", DataEntry, oid, off, end)
		case len(b) == 0 || off%MaxPiece != 0 || len(b) < MaxPiece && off+int64(len(b)) < cur.Size:
			// Small pieces would take far more memory than the archive.
			return fmt.Errorf("%s: object %d has a piece of %d bytes at %d, which no dump writes", DataEntry, oid, len(b), off)
		case off+int64(len(b)) > cur.Size:
			return fmt.Errorf("%s: object %d has a piece that ends at %d, and the list says that it has %d bytes", DataEntry, oid, off+int64(len(b)), cur.Size)
		}
		end = off + int64(len(b))
		return h.Piece(off, b)
	})
	if _, err := io.Copy(d, data); err != nil {
		return err
	}
	if err := d.Close(); err != nil {
		return err
	}
	for {
		if err := next(); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}
