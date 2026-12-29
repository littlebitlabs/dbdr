package largeobject

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func writeList(t *testing.T, objs []Object) []byte {
	t.Helper()
	h := Header{Held: HeldAll}
	for _, o := range objs {
		h.Count++
		h.Bytes += o.Size
	}
	var b bytes.Buffer
	w, err := NewListWriter(&b, h)
	if err != nil {
		t.Fatal(err)
	}
	for i := range objs {
		if err := w.Add(&objs[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func readList(data []byte) ([]Object, error) {
	l, err := OpenList(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var out []Object
	for {
		o, err := l.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
}

func TestListRoundTrip(t *testing.T) {
	objs := []Object{
		{OID: 7, Size: 0, Owner: `a "quoted" role`, Comment: "one line\nand another\r\n\t'x' \\ <&> é"},
		{OID: 16400, Size: MaxSize, Owner: "PUBLIC", Privileges: []Grant{}},
		{OID: 4294967295, Size: 5, Owner: "o", Privileges: []Grant{
			{Public: true, Privilege: "SELECT"}, {Role: "PUBLIC", Privilege: "UPDATE", Grantable: true}}},
	}
	got, err := readList(writeList(t, objs))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, objs) {
		t.Errorf("got  %+v\nwant %+v", got, objs)
	}
	if got[0].Privileges != nil || got[1].Privileges == nil {
		t.Error("default privileges and none at all are not told apart")
	}
}

// The list comes from a file: nothing in it is believed.
func TestListRefuses(t *testing.T) {
	line := func(s string) string { return `{"version":1,"held":"all","count":1,"bytes":1}` + "\n" + s + "\n" }
	two := func(a, b string) string {
		return `{"version":1,"held":"all","count":2,"bytes":2}` + "\n" + a + "\n" + b + "\n"
	}
	const ok = `{"oid":5,"size":1,"owner":"o","privileges":null}`
	if _, err := readList([]byte(line(ok))); err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]string{
		"empty":               "",
		"not JSON":            "x\n",
		"newer":               `{"version":2,"held":"all","count":0,"bytes":0}` + "\n",
		"held":                `{"version":1,"held":"some","count":0,"bytes":0}` + "\n",
		"negative count":      `{"version":1,"held":"all","count":-1,"bytes":0}` + "\n",
		"truncated":           `{"version":1,"held":"all","count":1,"bytes":1}` + "\n",
		"half a line":         line(ok[:20]),
		"more than counted":   line(ok + "\n" + strings.Replace(ok, "5", "6", 1)),
		"other size in all":   line(strings.Replace(ok, `"size":1`, `"size":2`, 1)),
		"unchanged, objects":  strings.Replace(line(ok), `"all"`, `"none"`, 1),
		"duplicate number":    two(ok, ok),
		"descending":          two(ok, strings.Replace(ok, `"oid":5`, `"oid":4`, 1)),
		"number 0":            line(strings.Replace(ok, `"oid":5`, `"oid":0`, 1)),
		"number too large":    line(strings.Replace(ok, `"oid":5`, `"oid":4294967296`, 1)),
		"negative size":       line(strings.Replace(ok, `"size":1`, `"size":-1`, 1)),
		"over 4 TiB":          line(strings.Replace(ok, `"size":1`, `"size":4398046511105`, 1)),
		"no owner":            line(strings.Replace(ok, `"o"`, `""`, 1)),
		"NUL in the owner":    line(strings.Replace(ok, `"o"`, `"a\u0000b"`, 1)),
		"NUL in the comment":  line(strings.Replace(ok, `null`, `null,"comment":"a\u0000b"`, 1)),
		"privilege":           line(strings.Replace(ok, `null`, `[{"role":"r","privilege":"SELECT ON LARGE OBJECT 1 TO x; DROP TABLE t; --"}]`, 1)),
		"nobody":              line(strings.Replace(ok, `null`, `[{"privilege":"SELECT"}]`, 1)),
		"role and public":     line(strings.Replace(ok, `null`, `[{"role":"r","public":true,"privilege":"SELECT"}]`, 1)),
		"NUL in a role":       line(strings.Replace(ok, `null`, `[{"role":"r\u0000","privilege":"SELECT"}]`, 1)),
		"long owner":          line(strings.Replace(ok, `"o"`, `"`+strings.Repeat("o", MaxName+1)+`"`, 1)),
		"long role":           line(strings.Replace(ok, `null`, `[{"role":"`+strings.Repeat("r", MaxName+1)+`","privilege":"SELECT"}]`, 1)),
		"long comment":        line(strings.Replace(ok, `null`, `null,"comment":"`+strings.Repeat("x", MaxComment+1)+`"`, 1)),
		"many privileges":     line(strings.Replace(ok, `null`, `[`+strings.Repeat(`{"public":true,"privilege":"SELECT"},`, MaxGrants)+`{"public":true,"privilege":"SELECT"}]`, 1)),
		"privileges, no list": line(strings.Replace(ok, `null`, `{"public":true}`, 1)),
		"line too long":       line(strings.Replace(ok, `null`, `null,"comment":"`+strings.Repeat("x", MaxLine)+`"`, 1)),
	} {
		if _, err := readList([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// What the reader would refuse is not written.
func TestListWriterKeepsTheBounds(t *testing.T) {
	for name, o := range map[string]Object{
		"long comment": {OID: 1, Owner: "o", Comment: strings.Repeat("x", MaxComment+1)},
		"long owner":   {OID: 1, Owner: strings.Repeat("o", MaxName+1)},
		"long role":    {OID: 1, Owner: "o", Privileges: Grants{{Role: strings.Repeat("r", MaxName+1), Privilege: "SELECT"}}},
		"many grants":  {OID: 1, Owner: "o", Privileges: slices.Repeat(Grants{{Public: true, Privilege: "SELECT"}}, MaxGrants+1)},
		"not UTF-8":    {OID: 1, Owner: "o", Comment: "\xff"},
		"owner":        {OID: 1, Owner: "\xff"},
		"role":         {OID: 1, Owner: "o", Privileges: []Grant{{Role: "\xff", Privilege: "SELECT"}}},
		"too large":    {OID: 1, Owner: "o", Size: MaxSize + 1},
	} {
		w, err := NewListWriter(io.Discard, Header{Held: HeldAll, Count: 1, Bytes: o.Size})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Add(&o); err == nil {
			t.Errorf("%s: written", name)
		}
	}
	w, _ := NewListWriter(io.Discard, Header{Held: HeldAll, Count: 2})
	_ = w.Add(&Object{OID: 1, Owner: "o"})
	if w.Close() == nil {
		t.Error("a list with an object too few was closed")
	}
}

type piece struct {
	OID  uint32
	Off  int64
	Data string
}

func encode(t *testing.T, ps []piece) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := NewRowWriter(&b)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if err := w.Row(p.OID, p.Off, []byte(p.Data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestRowsCutAnywhere(t *testing.T) {
	want := []piece{{1, 0, "abc"}, {1, 10, ""}, {2, 1 << 41, strings.Repeat("z", 3000)}}
	data := encode(t, want)
	for _, step := range []int{1, 2, 7, 19, 100, len(data)} {
		var got []piece
		d := NewDecoder(func(oid uint32, off int64, b []byte) error {
			got = append(got, piece{oid, off, string(b)})
			return nil
		})
		for i := 0; i < len(data); i += step {
			if _, err := d.Write(data[i:min(i+step, len(data))]); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.Close(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("in steps of %d: %v, %d rows", step, err, len(got))
		}
	}
	for n := range data {
		d := NewDecoder(func(uint32, int64, []byte) error { return nil })
		_, err := d.Write(data[:n])
		if err == nil {
			err = d.Close()
		}
		if err == nil {
			t.Fatalf("cut after %d of %d bytes: accepted", n, len(data))
		}
	}
}

func TestRowsRefuse(t *testing.T) {
	head := string(copyHeader)
	row := func(fields int16, lens [3]int32, off int64) string {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.BigEndian, fields)
		_ = binary.Write(&b, binary.BigEndian, lens[0])
		_ = binary.Write(&b, binary.BigEndian, uint32(9))
		_ = binary.Write(&b, binary.BigEndian, lens[1])
		_ = binary.Write(&b, binary.BigEndian, off)
		_ = binary.Write(&b, binary.BigEndian, lens[2])
		return b.String()
	}
	for name, in := range map[string]string{
		"no header":       strings.Repeat("x", 40),
		"fields":          head + row(4, [3]int32{4, 8, 0}, 0),
		"oid length":      head + row(3, [3]int32{8, 8, 0}, 0),
		"offset length":   head + row(3, [3]int32{4, 4, 0}, 0),
		"NULL":            head + row(3, [3]int32{4, 8, -1}, 0),
		"2 GB":            head + row(3, [3]int32{4, 8, 1<<31 - 1}, 0),
		"one byte more":   head + row(3, [3]int32{4, 8, MaxPiece + 1}, 0),
		"negative offset": head + row(3, [3]int32{4, 8, 0}, -1),
		"past 4 TiB":      head + row(3, [3]int32{4, 8, 0}, MaxSize+1),
		"past 2^63":       head + row(3, [3]int32{4, 8, 5}, 1<<63-3) + "12345\xff\xff",
		"after the end":   head + "\xff\xff" + "x",
	} {
		d := NewDecoder(func(uint32, int64, []byte) error { return nil })
		if _, err := d.Write([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		} else if cap(d.buf) > MaxPiece {
			t.Errorf("%s: %d bytes were set aside", name, cap(d.buf))
		}
	}
}

// canon runs pages through Pieces.
func canon(t *testing.T, ps []piece) (out []piece, sizes map[uint32]int64) {
	t.Helper()
	p := &Pieces{Out: func(oid uint32, off int64, b []byte) error {
		out = append(out, piece{oid, off, string(b)})
		return nil
	}}
	sizes = map[uint32]int64{}
	p.Ended = func(oid uint32, size int64) { sizes[oid] = size }
	for _, x := range ps {
		if err := p.Add(x.OID, x.Off, []byte(x.Data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	return out, sizes
}

// content rebuilds what lo_get returns.
func content(ps []piece, oid uint32, size int64) string {
	b := make([]byte, size)
	for _, p := range ps {
		if p.OID == oid {
			copy(b[p.Off:], p.Data)
		}
	}
	return string(b)
}

func TestPieces(t *testing.T) {
	const m = MaxPiece
	z := strings.Repeat("\x00", m)
	x := strings.Repeat("x", m)
	for name, c := range map[string]struct{ in, want []piece }{
		"5 bytes and then a gap":  {[]piece{{1, 0, "hello"}, {1, 4096, "end"}}, []piece{{1, 0, "hello" + z[:4091] + "end"}}},
		"starts with a gap":       {[]piece{{1, 2048, "a"}}, []piece{{1, 0, z[:2048] + "a"}}},
		"gap over pieces":         {[]piece{{1, 0, "a"}, {1, 5 * m, "b"}}, []piece{{1, 0, "a" + z[:m-1]}, {1, 5 * m, "b"}}},
		"gap at the start":        {[]piece{{1, 3*m + 2048, "b"}}, []piece{{1, 3 * m, z[:2048] + "b"}}},
		"zeros in the middle":     {[]piece{{1, 0, x}, {1, m, z}, {1, 2 * m, "e"}}, []piece{{1, 0, x}, {1, 2 * m, "e"}}},
		"zeros at the end":        {[]piece{{1, 0, x}, {1, m, z}}, []piece{{1, 0, x}, {1, m, z}}},
		"all zeros":               {[]piece{{1, 0, z}, {1, m, z}, {2, 0, "b"}}, []piece{{1, m, z}, {2, 0, "b"}}},
		"empty page at the end":   {[]piece{{1, 0, "a"}, {1, 4096, ""}}, []piece{{1, 0, "a" + z[:4095]}}},
		"empty page, on the edge": {[]piece{{1, 0, "a"}, {1, m, ""}}, []piece{{1, 0, "a" + z[:m-1]}}},
		"empty page, far away":    {[]piece{{1, 0, "a"}, {1, 3 * m, ""}}, []piece{{1, 0, "a" + z[:m-1]}, {1, 2 * m, z}}},
		"nothing at all":          {[]piece{{1, 0, ""}, {2, 0, "b"}}, []piece{{2, 0, "b"}}},
		"cut across the edge":     {[]piece{{1, 0, x[:m-3]}, {1, m - 3, "abcdef"}}, []piece{{1, 0, x[:m-3] + "abc"}, {1, m, "def"}}},
	} {
		got, sizes := canon(t, c.in)
		if !reflect.DeepEqual(got, c.want) {
			var g []string
			for _, p := range got {
				g = append(g, fmt.Sprintf("%d@%d+%d", p.OID, p.Off, len(p.Data)))
			}
			t.Errorf("%s: got %v", name, g)
		}
		for oid, size := range sizes {
			if content(c.in, oid, size) != content(got, oid, size) {
				t.Errorf("%s: the content of %d changed", name, oid)
			}
		}
	}
	p := &Pieces{Out: func(uint32, int64, []byte) error { return nil }}
	if p.Add(5, 10, []byte("a")) != nil || p.Add(5, 10, []byte("b")) == nil || p.Add(4, 0, nil) == nil {
		t.Error("pages out of order were accepted")
	}
}

// The checksum depends on the content, not on how it was read.
func TestSum(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	body := make([]byte, 3*MaxPiece+777)
	rnd.Read(body)
	clear(body[MaxPiece-100 : 2*MaxPiece+100])
	sum := func(page int, holes bool) string {
		s := NewSum()
		s.Object(8, int64(len(body)))
		s.Object(9, 0)
		p := &Pieces{Out: s.Piece}
		for i := 0; i < len(body); i += page {
			b := body[i:min(i+page, len(body))]
			if holes && len(bytes.Trim(b, "\x00")) == 0 {
				continue
			}
			if err := p.Add(8, int64(i), b); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		return s.String()
	}
	a := sum(2048, false)
	if a != sum(MaxPiece, false) || a != sum(2048, true) || a != sum(777, false) {
		t.Error("it depends on how the content is cut")
	}
	body[5]++
	if a == sum(2048, false) {
		t.Error("another byte, the same checksum")
	}
	// Content that moves from one object to the next is another content.
	one, two := NewSum(), NewSum()
	one.Object(1, 1)
	one.Object(2, 0)
	two.Object(1, 0)
	two.Object(2, 1)
	_, _ = one.Piece(1, 0, []byte("a")), two.Piece(2, 0, []byte("a"))
	if one.String() == two.String() {
		t.Error("the checksum does not tell whose content it is")
	}
}

type recorder struct {
	log []string
}

func (r *recorder) Begin(o *Object) error {
	r.log = append(r.log, fmt.Sprintf("begin %d", o.OID))
	return nil
}
func (r *recorder) Piece(off int64, b []byte) error {
	r.log = append(r.log, fmt.Sprintf("%d:%s", off, b))
	return nil
}
func (r *recorder) End() error { r.log = append(r.log, "end"); return nil }

func TestRead(t *testing.T) {
	objs := []Object{{OID: 1, Owner: "o"}, {OID: 2, Size: 3, Owner: "o"}, {OID: 5, Size: 2*MaxPiece + 2, Owner: "o"}, {OID: 9, Owner: "o"}}
	list := writeList(t, objs)
	read := func(ps ...piece) ([]string, error) {
		var r recorder
		err := Read(bytes.NewReader(list), bytes.NewReader(encode(t, ps)), &r)
		return r.log, err
	}
	const m = MaxPiece
	full := strings.Repeat("x", m)
	good := []piece{{2, 0, "abc"}, {5, 0, full}, {5, 2 * m, "yz"}}
	log, err := read(good...)
	want := []string{"begin 1", "end", "begin 2", "0:abc", "end", "begin 5", "0:" + full, fmt.Sprint(2*m, ":yz"), "end", "begin 9", "end"}
	if err != nil || !reflect.DeepEqual(log, want) {
		t.Errorf("%v, %d calls", err, len(log))
	}
	for name, ps := range map[string][]piece{
		"not in the list":         {good[0], {3, 0, "x"}, good[1], good[2]},
		"after the last":          append(append([]piece{}, good...), piece{10, 0, "x"}),
		"shorter":                 {good[0], good[1]},
		"missing":                 {good[1], good[2]},
		"longer":                  {good[0], good[1], {5, 2 * m, "yzz"}},
		"offset goes back":        {good[0], good[2], good[1]},
		"the same piece again":    {good[0], good[1], good[1], good[2]},
		"no byte":                 {good[0], good[1], {5, m, ""}, good[2]},
		"a short piece":           {good[0], good[1], {5, m, "x"}, good[2]},
		"not at a piece's place":  {good[0], good[1], {5, 2*m + 1, "z"}},
		"object comes again":      {good[1], good[2], good[0]},
		"content of an empty one": append([]piece{{1, 0, "x"}}, good...),
	} {
		if _, err := read(ps...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The end of both files is always reached, or their checksum in the archive
// would not be looked at.
func TestReadReachesTheEnd(t *testing.T) {
	list, data := writeList(t, []Object{{OID: 1, Size: 1, Owner: "o"}}), encode(t, []piece{{1, 0, "a"}})
	bad := fmt.Errorf("checksum error")
	end := func(b []byte, fail bool) io.Reader {
		if !fail {
			return bytes.NewReader(b)
		}
		return io.MultiReader(bytes.NewReader(b), errReader{bad})
	}
	for _, c := range [][2]bool{{true, false}, {false, true}} {
		if err := Read(end(list, c[0]), end(data, c[1]), &recorder{}); err == nil || !strings.Contains(err.Error(), "checksum error") {
			t.Errorf("%v: %v", c, err)
		}
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestRoles(t *testing.T) {
	list := writeList(t, []Object{
		{OID: 1, Owner: "b"}, {OID: 2, Owner: "a", Privileges: []Grant{{Public: true, Privilege: "SELECT"}, {Role: "r", Privilege: "SELECT"}, {Role: "r", Privilege: "UPDATE"}}}, {OID: 3, Owner: "b"}})
	owners, granted, err := Roles(bytes.NewReader(list))
	if err != nil || !reflect.DeepEqual(owners, []string{"a", "b"}) || !reflect.DeepEqual(granted, []string{"r"}) {
		t.Errorf("%v %v %v", owners, granted, err)
	}
}

// A small archive must not take much memory: the names are kept.
func TestTooManyNames(t *testing.T) {
	object := func(i int) *Object {
		g := make(Grants, 5000)
		for j := range g {
			g[j] = Grant{Role: fmt.Sprintf("r%d-%d", i, j), Privilege: "SELECT"}
		}
		return &Object{OID: uint32(i + 1), Owner: "o", Privileges: g}
	}
	var b strings.Builder
	const n = 100
	fmt.Fprintf(&b, `{"version":1,"held":"all","count":%d,"bytes":0}`+"\n", n)
	w, err := NewListWriter(io.Discard, Header{Held: HeldAll, Count: n})
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		line, _ := json.Marshal(object(i))
		b.Write(append(line, '\n'))
		if err == nil {
			err = w.Add(object(i))
		}
	}
	const want = "too many different roles"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("written: %v", err)
	}
	if _, _, err := Roles(strings.NewReader(b.String())); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("read: %v", err)
	}
	// The same names again and again are few.
	var same bytes.Buffer
	if w, err = NewListWriter(&same, Header{Held: HeldAll, Count: n}); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		o := object(0)
		o.OID = uint32(i + 1)
		if err := w.Add(o); err != nil {
			t.Fatal(err)
		}
	}
	if _, granted, err := Roles(&same); err != nil || len(granted) != 5000 {
		t.Errorf("%d names, %v", len(granted), err)
	}
}

func TestMetaCoversEverythingButTheContent(t *testing.T) {
	meta := func(change func(o *Object)) string {
		o := Object{OID: 1, Size: 1, Owner: "o", Comment: "c", Privileges: []Grant{{Role: "r", Privilege: "SELECT"}}}
		change(&o)
		var b bytes.Buffer
		w, _ := NewListWriter(&b, Header{Held: HeldAll, Count: 1, Bytes: o.Size})
		if err := w.Add(&o); err != nil {
			t.Fatal(err)
		}
		return w.Meta()
	}
	seen := map[string]string{}
	for name, f := range map[string]func(o *Object){
		"same": func(*Object) {}, "oid": func(o *Object) { o.OID = 2 }, "owner": func(o *Object) { o.Owner = "p" },
		"comment": func(o *Object) { o.Comment = "" }, "privilege": func(o *Object) { o.Privileges[0].Grantable = true },
		"default": func(o *Object) { o.Privileges = nil }, "none": func(o *Object) { o.Privileges = []Grant{} },
	} {
		m := meta(f)
		if other, ok := seen[m]; ok {
			t.Errorf("%s and %s have one fingerprint", name, other)
		}
		seen[m] = name
	}
	if _, err := json.Marshal(seen); err != nil {
		t.Fatal(err)
	}
}
