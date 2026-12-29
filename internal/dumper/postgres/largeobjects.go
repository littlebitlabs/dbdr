package postgres

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/largeobject"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// This file reads and creates large objects (bug 0033;
// docs/bugs/0033-large-objects-design.md). A row holds the number of one and
// no more, in a column of any type, so all of a database are dumped, and each
// gets its own number back.

// largeReader reads the large objects of a database. There are two ways, and
// neither works for every login that may read them: the server's functions
// refuse a member of pg_read_all_data, and only that role and a superuser may
// read the table.
type largeReader struct {
	conn  *pgx.Conn
	table bool // read pg_largeobject

	count, bytes int64
	// unread is how many the login may not read; unreadable names the first.
	unread     int64
	unreadable []string
}

// largeReadable is true for an object, m, that lo_get gives to the login.
// PostgreSQL has a function for it only from version 18 on.
const largeReadable = `((SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user) OR current_setting('lo_compat_privileges')::bool
	OR EXISTS (SELECT FROM pg_catalog.aclexplode(coalesce(m.lomacl, pg_catalog.acldefault('L', m.lomowner))) a
		WHERE a.privilege_type = 'SELECT' AND (a.grantee = 0 OR pg_catalog.pg_has_role(a.grantee, 'USAGE'))))`

// firstNames is how many of the objects in question a message names.
const firstNames = 10

// openLarge counts the objects and says which way to read them.
func openLarge(ctx context.Context, conn *pgx.Conn) (*largeReader, error) {
	r := &largeReader{conn: conn}
	err := conn.QueryRow(ctx, `SELECT count(*), has_table_privilege('pg_catalog.pg_largeobject', 'SELECT') FROM pg_catalog.pg_largeobject_metadata`).Scan(&r.count, &r.table)
	if err != nil {
		return nil, fmt.Errorf("count large objects: %w", err)
	}
	if r.count == 0 || r.table {
		return r, nil
	}
	rows, err := conn.Query(ctx, `SELECT m.oid, pg_catalog.pg_get_userbyid(m.lomowner), count(*) OVER ()
		FROM pg_catalog.pg_largeobject_metadata m WHERE NOT `+largeReadable+` ORDER BY m.oid LIMIT `+strconv.Itoa(firstNames))
	if err != nil {
		return nil, fmt.Errorf("read the privileges of large objects: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var oid uint32
		var owner string
		if err := rows.Scan(&oid, &owner, &r.unread); err != nil {
			return nil, err
		}
		r.unreadable = append(r.unreadable, fmt.Sprintf("%d of %s", oid, owner))
	}
	return r, rows.Err()
}

// why says which objects the login may not read.
func (r *largeReader) why() string {
	more := ""
	if r.unread > int64(len(r.unreadable)) {
		more = ", ..."
	}
	return fmt.Sprintf("the login may not read %d of the %d large object(s): %s%s", r.unread, r.count, strings.Join(r.unreadable, ", "), more)
}

const largeReadAdvice = "Dump as a superuser, as a member of pg_read_all_data (PostgreSQL 14 and later) or of the roles that own them, or leave all large objects out with --large-objects=none"

// all is a query of every object by number, with its size. A page of the
// table is a quarter of a block of the server.
func (r *largeReader) all() string {
	if r.table {
		return `SELECT m.oid, m.lomowner, m.lomacl, coalesce((SELECT l.pageno::int8 * ` + largePage + ` + length(l.data)
				FROM pg_catalog.pg_largeobject l WHERE l.loid = m.oid ORDER BY l.pageno DESC LIMIT 1), 0) AS size
			FROM pg_catalog.pg_largeobject_metadata m ORDER BY m.oid`
	}
	const read, end = "262144", "2" // INV_READ, SEEK_END
	return `SELECT x.oid, x.lomowner, x.lomacl, pg_catalog.lo_lseek64(x.fd, 0, ` + end + `) AS size, pg_catalog.lo_close(x.fd)
		FROM (SELECT oid, lomowner, lomacl, pg_catalog.lo_open(oid, ` + read + `) AS fd FROM pg_catalog.pg_largeobject_metadata ORDER BY oid OFFSET 0) x`
}

const largePage = `(current_setting('block_size')::int8 / 4)`

// size sets bytes.
func (r *largeReader) size(ctx context.Context) error {
	if err := r.conn.QueryRow(ctx, `SELECT coalesce(sum(size), 0)::int8 FROM (`+r.all()+`) s`).Scan(&r.bytes); err != nil {
		return fmt.Errorf("read the sizes of the large objects: %w", err)
	}
	return nil
}

// read calls object for every object, and then piece for the pieces of all.
// It must be called in a transaction that has one snapshot.
func (r *largeReader) read(ctx context.Context, object func(*largeobject.Object) error, piece func(uint32, int64, []byte) error) error {
	rows, err := r.conn.Query(ctx, `SELECT o.oid, o.size, pg_catalog.pg_get_userbyid(o.lomowner),
			CASE WHEN o.lomacl IS NOT NULL THEN (
				SELECT coalesce(json_agg(json_build_object('public', g.grantee = 0, 'privilege', g.privilege_type, 'grantable', g.grantable,
					'role', CASE WHEN g.grantee = 0 THEN '' ELSE pg_catalog.pg_get_userbyid(g.grantee) END)
					ORDER BY g.grantee <> 0, pg_catalog.pg_get_userbyid(g.grantee) COLLATE "C", g.privilege_type), '[]')
				FROM (SELECT grantee, privilege_type, bool_or(is_grantable) AS grantable FROM pg_catalog.aclexplode(o.lomacl) GROUP BY 1, 2) g) END::text,
			coalesce(pg_catalog.obj_description(o.oid, 'pg_largeobject'), '')
		FROM (`+r.all()+`) o`)
	if err != nil {
		return fmt.Errorf("list the large objects: %w", err)
	}
	defer rows.Close()
	var withContent, total int64
	for rows.Next() {
		o := &largeobject.Object{}
		var privileges *string
		if err := rows.Scan(&o.OID, &o.Size, &o.Owner, &privileges, &o.Comment); err != nil {
			return fmt.Errorf("list the large objects: %w", err)
		}
		if privileges != nil {
			if err := json.Unmarshal([]byte(*privileges), &o.Privileges); err != nil {
				return fmt.Errorf("the privileges of large object %d: %w", o.OID, err)
			}
		}
		if err := object(o); err != nil {
			return err
		}
		if o.Size > 0 {
			withContent++
			total += o.Size
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list the large objects: %w", err)
	}

	pieces := &largeobject.Pieces{Out: piece, Ended: func(_ uint32, size int64) {
		if size > 0 {
			withContent--
			total -= size
		}
	}}
	content := `SELECT loid, pageno::int8 * ` + largePage + `, data FROM pg_catalog.pg_largeobject ORDER BY loid, pageno`
	if !r.table {
		content = fmt.Sprintf(`SELECT s.oid, g.off, pg_catalog.lo_get(s.oid, g.off, %d) FROM (%s) s CROSS JOIN LATERAL generate_series(0::int8, s.size - 1, %[1]d::int8) AS g(off)`, largeobject.MaxPiece, r.all())
	}
	d := largeobject.NewDecoder(pieces.Add)
	if _, err := r.conn.PgConn().CopyTo(ctx, d, "COPY ("+content+") TO STDOUT (FORMAT binary)"); err != nil {
		return fmt.Errorf("read the large objects: %w", err)
	}
	if err := d.Close(); err != nil {
		return err
	}
	if err := pieces.Close(); err != nil {
		return err
	}
	if withContent != 0 || total != 0 {
		return fmt.Errorf("the content of the large objects is not of the objects that the server lists: %d object(s) and %d bytes too few; is pg_largeobject damaged?", withContent, total)
	}
	return nil
}

// withLargeSettings runs do in a transaction whose statements may take as long
// as it needs, and use the index of pg_largeobject: a sort would write all
// content to the server's disk. What was set before is put back.
func withLargeSettings(ctx context.Context, conn *pgx.Conn, do func() error) error {
	settings := [][2]string{{"statement_timeout", "0"}, {"enable_sort", "off"}}
	var before []string
	for _, s := range settings {
		var v string
		if err := conn.QueryRow(ctx, "SELECT current_setting($1)", s[0]).Scan(&v); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "SELECT set_config($1, $2, true)", s[0], s[1]); err != nil {
			return err
		}
		before = append(before, v)
	}
	if err := do(); err != nil {
		return err
	}
	for i, s := range settings {
		if _, err := conn.Exec(ctx, "SELECT set_config($1, $2, true)", s[0], before[i]); err != nil {
			return err
		}
	}
	return nil
}

// ---- dump ----

// largeLeftOut is how the report of what is left out names n large objects.
func largeLeftOut(cfg *config.Config, n int64) string {
	line := fmt.Sprintf("large object (%d)", n)
	switch {
	case cfg.SchemaOnly:
		return line + ": rows, in a dump with --only=data and --format=native"
	case cfg.Format != config.FormatNative:
		return line + ": --format=native is the only one that has them"
	case cfg.LargeObjects == "none":
		return line + report.AskedLarge
	}
	return line + ": not with --include-table, unless --large-objects=all"
}

// countLarge returns how many large objects the database has.
func countLarge(ctx context.Context, conn *pgx.Conn) (int64, error) {
	var n int64
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM pg_catalog.pg_largeobject_metadata").Scan(&n); err != nil {
		return 0, fmt.Errorf("count large objects: %w", err)
	}
	return n, nil
}

// reportLarge says that a dump has none of the database's large objects.
func reportLarge(ctx context.Context, conn *pgx.Conn, cfg *config.Config) error {
	n, err := countLarge(ctx, conn)
	if err != nil || n == 0 {
		return err
	}
	line := largeLeftOut(cfg, n)
	cfg.Report.AddLeftOut(cfg.Database, line)
	fmt.Fprintf(safe.Stderr, "note: database %q has rows this dump does not hold:\n  %s\n", cfg.Database, line)
	return nil
}

// planLarge decides whether a native dump has an entry for the large objects,
// and refuses it before anything is written if they cannot be read. It is nil
// if there is nothing to write.
func planLarge(ctx context.Context, conn *pgx.Conn, cfg *config.Config) (*largeReader, error) {
	had := cfg.Base.LargeObjects(cfg.Database) != nil
	if !cfg.WantsLargeObjects() {
		if had {
			return nil, exitcode.Wrap(exitcode.Refused, fmt.Errorf("--base=%s holds the large objects of database %q, and this run leaves them out (--include-table, or --large-objects=none). An increment has to say what became of them: add --large-objects=all, or take a full dump. Nothing was written of database %[2]q", cfg.BaseFile, cfg.Database))
		}
		return nil, reportLarge(ctx, conn, cfg)
	}
	r, err := openLarge(ctx, conn)
	if err != nil || r.count == 0 && !had {
		return nil, err
	}
	if r.unread > 0 {
		return nil, exitcode.Wrap(exitcode.Refused, fmt.Errorf("postgres: database %q: %s. A dump without them would have rows that refer to nothing. %s. Nothing was written of database %[1]q", cfg.Database, r.why(), largeReadAdvice))
	}
	return r, nil
}

// dumpLarge writes the entries of the large objects. An increment has the
// content only if anything about them changed.
func (r *largeReader) dump(ctx context.Context, cfg *config.Config, archive *compress.Archive) error {
	start := time.Now()
	err := withLargeSettings(ctx, r.conn, func() error {
		if err := r.size(ctx); err != nil {
			return err
		}
		if base := cfg.Base.LargeObjects(cfg.Database); base != nil && base.Fingerprint != "" && r.count == base.Count && r.bytes == base.Bytes {
			sum, meta, err := r.write(ctx, cfg, nil)
			if err != nil {
				return err
			}
			if cfg.Report.LargeObjectsFingerprint(cfg.Database, sum, meta) == base.Fingerprint {
				if err := entry(archive, cfg, largeobject.ListEntry, func(w io.Writer) error {
					_, err := largeobject.NewListWriter(w, largeobject.Header{Held: largeobject.HeldNone, Count: r.count, Bytes: r.bytes})
					return err
				}); err != nil {
					return err
				}
				fmt.Fprintf(safe.Stderr, "\n  %d large object(s): unchanged", r.count)
				return cfg.Report.SetLargeObjects(cfg.Database, report.LargeObjects{Count: r.count, Bytes: r.bytes, Held: report.HeldNone}, sum, meta)
			}
		}
		sum, meta, err := r.write(ctx, cfg, archive)
		if err != nil {
			return err
		}
		fmt.Fprintf(safe.Stderr, "\n  %d large object(s), %s: done in %s", r.count, humanBytes(r.bytes), time.Since(start).Round(time.Millisecond))
		return cfg.Report.SetLargeObjects(cfg.Database, report.LargeObjects{Count: r.count, Bytes: r.bytes}, sum, meta)
	})
	if err != nil {
		if r.conn.IsClosed() || r.conn.PgConn().TxStatus() == 'E' {
			return fmt.Errorf("%w: %w", errSnapshotLost, err)
		}
		return err
	}
	return archive.LargeObjectsDone(cfg.Database)
}

func entry(archive *compress.Archive, cfg *config.Config, name string, write func(io.Writer) error) error {
	w, err := archive.Entry(tablekey.Prefix(cfg.Database) + name)
	if err != nil {
		return err
	}
	if err := write(w); err != nil {
		return err
	}
	return archive.EndEntry()
}

// write reads all objects and writes them to archive, or only sums them if it
// is nil. sum is "" if the manifest is to have none.
func (r *largeReader) write(ctx context.Context, cfg *config.Config, archive *compress.Archive) (sum, meta string, err error) {
	total := largeobject.NewSum()
	var list *largeobject.ListWriter
	var data *largeobject.RowWriter
	prefix := tablekey.Prefix(cfg.Database)
	next := func(name string) (io.Writer, error) {
		if archive == nil {
			return io.Discard, nil
		}
		return archive.Entry(prefix + name)
	}
	w, err := next(largeobject.ListEntry)
	if err != nil {
		return "", "", err
	}
	if list, err = largeobject.NewListWriter(w, largeobject.Header{Held: largeobject.HeldAll, Count: r.count, Bytes: r.bytes}); err != nil {
		return "", "", err
	}
	if r.count == 0 {
		if archive != nil {
			err = archive.EndEntry()
		}
		return "", "", err
	}
	// The list ends when the first piece comes, or none did.
	endList := func() error {
		if data != nil {
			return nil
		}
		if err := list.Close(); err != nil {
			return err
		}
		if archive != nil {
			if err := archive.EndEntry(); err != nil {
				return err
			}
		}
		w, err := next(largeobject.DataEntry)
		if err != nil {
			return err
		}
		data, err = largeobject.NewRowWriter(w)
		return err
	}
	err = r.read(ctx, func(o *largeobject.Object) error {
		total.Object(o.OID, o.Size)
		return list.Add(o)
	}, func(oid uint32, off int64, b []byte) error {
		if err := endList(); err != nil {
			return err
		}
		if cfg.ManifestChecksums {
			_ = total.Piece(oid, off, b)
		}
		return data.Row(oid, off, b)
	})
	if err == nil {
		err = endList()
	}
	if err == nil {
		err = data.Close()
	}
	if err == nil && archive != nil {
		err = archive.EndEntry()
	}
	if err != nil || !cfg.ManifestChecksums {
		return "", "", err
	}
	return total.String(), list.Meta(), nil
}

// ---- verify and dry run ----

// ProfileLargeObjects is part of dumper.LargeObjectStore. dbdr reads the
// content and sums it itself, through the code that a dump uses: PostgreSQL
// has no function that hashes more than 1 GB.
func (d *Dumper) ProfileLargeObjects(ctx context.Context, cfg *config.Config, database string, checksum bool) (have dumper.LargeProfile, unread int64, err error) {
	conn, err := d.ensureDB(ctx, database)
	if err != nil {
		return have, 0, err
	}
	if _, err := conn.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		return have, 0, err
	}
	defer func() {
		if !conn.IsClosed() {
			_, _ = conn.Exec(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	err = withLargeSettings(ctx, conn, func() error {
		r, err := openLarge(ctx, conn)
		if err != nil {
			return err
		}
		have.Count, unread = r.count, r.unread
		if unread > 0 {
			return nil
		}
		if err := r.size(ctx); err != nil {
			return err
		}
		have.Bytes = r.bytes
		if !checksum {
			return nil
		}
		sum := largeobject.NewSum()
		if err := r.read(ctx, func(o *largeobject.Object) error {
			sum.Object(o.OID, o.Size)
			return nil
		}, sum.Piece); err != nil {
			return err
		}
		have.Checksum = sum.String()
		return nil
	})
	return have, unread, err
}

// checkLargeDump is the check of a --dry-run, and the size to expect.
func checkLargeDump(ctx context.Context, conn *pgx.Conn, cfg *config.Config) (*dumper.Check, int64, error) {
	c := &dumper.Check{Name: "large objects", Status: dumper.CheckOK}
	if cfg.Format != config.FormatNative || !cfg.WantsLargeObjects() {
		n, err := countLarge(ctx, conn)
		if err != nil || n == 0 {
			return nil, 0, err
		}
		c.Status, c.Detail = dumper.CheckNote, "not in the dump: "+largeLeftOut(cfg, n)
		if cfg.Base.LargeObjects(cfg.Database) != nil {
			c.Status, c.Detail = dumper.CheckFail, "the base has them, and this increment would not: add --large-objects=all, or take a full dump"
		}
		return c, 0, nil
	}
	r, err := openLarge(ctx, conn)
	if err != nil || r.count == 0 {
		return nil, 0, err
	}
	var size int64
	if err := conn.QueryRow(ctx, "SELECT pg_table_size('pg_catalog.pg_largeobject')").Scan(&size); err != nil {
		return nil, 0, err
	}
	if r.unread > 0 {
		c.Status, c.Detail = dumper.CheckFail, r.why()+". "+largeReadAdvice
	} else {
		c.Detail = fmt.Sprintf("the login may read all %d large object(s) of database %q, about %s", r.count, cfg.Database, humanBytes(size))
	}
	return c, size, nil
}

// ---- restore ----

// How much goes into one transaction. A GRANT and a comment take a lock for
// each object until its end, and a server has room for about 13,000 with its
// default settings, a small one for far fewer.
const (
	largeBatchObjects = 1000
	largeBatchHeavy   = 200
	largeBatchBytes   = 16 << 20
	largeSendBytes    = 4 << 20
	largeLookup       = 10000
)

// largeBatch is what is in the open transaction.
type largeBatch struct {
	objects, heavy int
	bytes          int64
}

// full reports whether an object must go into the next one. heavy is one
// with privileges or a comment.
func (b *largeBatch) full(size int64, heavy bool) bool {
	return b.objects > 0 && (b.objects == largeBatchObjects || heavy && b.heavy == largeBatchHeavy || b.bytes+size > largeBatchBytes)
}

func (b *largeBatch) add(size int64, heavy bool) {
	b.objects++
	b.bytes += size
	if heavy {
		b.heavy++
	}
}

// defaultPrivileges are what the server gives on a new large object of some
// owner (ALTER DEFAULT PRIVILEGES, PostgreSQL 18).
type defaultPrivileges struct {
	Roles []string // PUBLIC is not among them, and always gets a REVOKE
}

// largePrivileges are the statements that give an object the privileges the
// archive has, whatever the server gave it. def is nil if that was nothing.
func largePrivileges(o *largeobject.Object, noOwner bool, def *defaultPrivileges) []string {
	if o.Privileges == nil && def == nil {
		return nil
	}
	on := fmt.Sprintf(" ON LARGE OBJECT %d ", o.OID)
	from, owner := []string{"PUBLIC"}, "CURRENT_USER"
	if !noOwner {
		owner = quoteIdent(o.Owner)
		from = append(from, owner)
	}
	if def != nil {
		for _, r := range def.Roles {
			if noOwner || r != o.Owner {
				from = append(from, quoteIdent(r))
			}
		}
	}
	out := []string{"REVOKE ALL" + on + "FROM " + strings.Join(from, ", ")}
	if o.Privileges == nil {
		return append(out, "GRANT ALL"+on+"TO "+owner)
	}
	for i := 0; i < len(o.Privileges); i++ {
		g := o.Privileges[i]
		what, to, option := g.Privilege, "PUBLIC", ""
		if !g.Public {
			to = quoteIdent(g.Role)
		}
		if g.Grantable {
			option = " WITH GRANT OPTION"
		}
		if i+1 < len(o.Privileges) {
			if n := o.Privileges[i+1]; n.Role == g.Role && n.Public == g.Public && n.Grantable == g.Grantable && n.Privilege != g.Privilege {
				what += ", " + n.Privilege
				i++
			}
		}
		out = append(out, "GRANT "+what+on+"TO "+to+option)
	}
	return out
}

const largeWaysOut = "DROP TABLE and DROP SCHEMA leave large objects where they are. If the database is to be restored into anew, create it anew; or, if none of its large objects is needed, remove them all in steps, by repeating this until it returns no row: SELECT lo_unlink(oid) FROM (SELECT oid FROM pg_largeobject_metadata LIMIT 1000) AS o"

// CheckLargeObjects is part of dumper.LargeObjectStore.
func (d *Dumper) CheckLargeObjects(ctx context.Context, cfg *config.Config, database string, list dumper.Opener) error {
	conn, err := d.ensureDB(ctx, database)
	var pe *pgconn.PgError
	state := cfg.Loaded.LargeObjects(database)
	if errors.As(err, &pe) && pe.Code == "3D000" { // no such database
		if state.Last != 0 || state.TxID != 0 {
			return largeGone(database)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if err := settleLarge(ctx, conn, database, &state, list); err != nil {
		return err
	}
	f, err := list()
	if err != nil {
		return err
	}
	defer f.Close()
	l, err := largeobject.OpenList(f)
	if err != nil {
		return exitcode.Wrap(exitcode.Archive, err)
	}
	var oids []uint32
	var taken, loaded int64 // loaded: by an earlier run, and not looked up yet
	var first []string
	look := func() error {
		rows, err := conn.Query(ctx, "SELECT oid FROM pg_catalog.pg_largeobject_metadata WHERE oid = ANY($1::oid[]) ORDER BY oid", oids)
		if err != nil {
			return fmt.Errorf("look up large objects: %w", err)
		}
		there, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
		if err != nil {
			return fmt.Errorf("look up large objects: %w", err)
		}
		for _, oid := range there {
			if oid <= state.Last {
				loaded--
				continue
			}
			taken++
			if len(first) < firstNames {
				first = append(first, strconv.FormatUint(uint64(oid), 10))
			}
		}
		oids = oids[:0]
		return nil
	}
	for {
		o, err := l.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return exitcode.Wrap(exitcode.Archive, err)
		}
		if o.OID <= state.Last {
			loaded++
		}
		if oids = append(oids, o.OID); len(oids) == largeLookup {
			if err := look(); err != nil {
				return err
			}
		}
	}
	if err := look(); err != nil {
		return err
	}
	if loaded != 0 {
		return largeGone(database)
	}
	if taken == 0 {
		return nil
	}
	more := ""
	if taken > int64(len(first)) {
		more = ", ..."
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("database %q has %d large object(s) with a number that the dump also has: %s%s. Rows refer to a large object by its number, so each must get its own back, and none that is there is changed. %s. To restore without large objects, add --large-objects=none. This run loaded nothing",
		database, taken, strings.Join(first, ", "), more, largeWaysOut))
}

func largeGone(database string) error {
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("large objects that this restore had loaded into %s are no longer there: something else removed them. Create the database anew, delete the --resume file and restore from the beginning", database))
}

// endLargeSession ends the session of an earlier attempt, if the server still
// has it. When a line is cut the server does not notice, and goes on waiting
// with an open transaction; one that creates the same objects would wait for
// that for as long. A login may end its own sessions.
func endLargeSession(ctx context.Context, conn *pgx.Conn, name string) error {
	if name == "" {
		return nil
	}
	for wait := 0; ; wait++ {
		var left int
		if err := conn.QueryRow(ctx, `SELECT count(pg_catalog.pg_terminate_backend(pid)) FROM pg_catalog.pg_stat_activity
			WHERE application_name = $1 AND usename = session_user AND pid <> pg_catalog.pg_backend_pid()`, name).Scan(&left); err != nil {
			return fmt.Errorf("end the session of an earlier attempt: %w", err)
		}
		if left == 0 {
			return nil
		}
		if wait == 120 {
			return fmt.Errorf("the session of an earlier attempt to load large objects, %q in pg_stat_activity, does not end; end it, or wait, and run this again", name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// settleLarge finds out what became of an earlier attempt: it ends its session
// and looks whether the transaction is committed whose COMMIT was sent, or
// about to be. The server's record of transactions cannot tell. After a crash
// it can give an ID again that it had not written down, to anybody. So the
// objects must be there, and be that transaction's.
func settleLarge(ctx context.Context, conn *pgx.Conn, database string, s *resume.LargeLoad, list dumper.Opener) error {
	if err := endLargeSession(ctx, conn, s.Session); err != nil {
		return err
	}
	s.Session = ""
	if s.TxID == 0 {
		return nil
	}
	f, err := list()
	if err != nil {
		return exitcode.Wrap(exitcode.Archive, err)
	}
	defer f.Close()
	l, err := largeobject.OpenList(f)
	if err != nil {
		return exitcode.Wrap(exitcode.Archive, err)
	}
	var want, there, ours int64
	var first, last uint32
	var oids []uint32
	look := func() error {
		var n, own int64
		if err := conn.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE xmin::text = $2) FROM pg_catalog.pg_largeobject_metadata WHERE oid = ANY($1::oid[])",
			oids, strconv.FormatUint(uint64(uint32(s.TxID)), 10)).Scan(&n, &own); err != nil {
			return fmt.Errorf("look up large objects: %w", err)
		}
		there, ours, oids = there+n, ours+own, oids[:0]
		return nil
	}
	for last < s.TxLast {
		o, err := l.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return exitcode.Wrap(exitcode.Archive, err)
		}
		if o.OID <= s.Last || o.OID > s.TxLast {
			last = max(last, o.OID)
			continue
		}
		if want++; want == 1 {
			first = o.OID
		}
		last = o.OID
		if oids = append(oids, o.OID); len(oids) == largeLookup {
			if err := look(); err != nil {
				return err
			}
		}
	}
	if err := look(); err != nil {
		return err
	}
	switch landed(want, there, ours) {
	case largeCommitted:
		s.Last, s.Digest = s.TxLast, s.TxDigest
	case largeNotCommitted:
	default:
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("the load of the large objects of %s was interrupted at a COMMIT, and it cannot be told whether the server did it: of the %d object(s) from %d to %d, %d are there, and %d are as that transaction left them. Something else made or changed the others, or the archive is not the same. Create the database anew, delete the --resume file and restore from the beginning; or, if nobody needs the ones that are there, remove those that the archive has too with lo_unlink, and run this again. This run loaded nothing",
			database, want, first, s.TxLast, there, ours))
	}
	s.TxID, s.TxLast, s.TxDigest = 0, 0, ""
	return nil
}

// What became of a transaction.
const (
	largeUnknown = iota
	largeCommitted
	largeNotCommitted
)

// landed tells from the objects of a transaction what became of it: want is
// how many it was to create, there how many exist, and ours how many of those
// were last changed by a transaction of that ID.
func landed(want, there, ours int64) int {
	switch {
	case want == 0:
		return largeUnknown // it had one at least: the list is another
	case there == 0:
		return largeNotCommitted
	case ours == want:
		return largeCommitted
	}
	return largeUnknown
}

// LoadLargeObjects is part of dumper.LargeObjectStore. Each object comes whole
// or not at all. After a lost connection the load goes on behind the last
// transaction that was committed.
func (d *Dumper) LoadLargeObjects(ctx context.Context, cfg *config.Config, database string, list, data dumper.Opener) error {
	state := cfg.Loaded.LargeObjects(database)
	for attempt := 1; ; attempt++ {
		before := state.Last
		conn, err := d.ensureDB(ctx, database)
		if err == nil {
			if err = settleLarge(ctx, conn, database, &state, list); err == nil {
				err = loadLarge(ctx, conn, cfg, database, &state, list, data)
			}
			if err != nil && !conn.IsClosed() {
				_, _ = conn.Exec(context.WithoutCancel(ctx), "ROLLBACK")
			}
		}
		if state.TxID == 0 {
			if serr := cfg.Loaded.SetLargeObjects(database, state); err == nil {
				err = serr
			}
		}
		if err == nil {
			_, _ = conn.Exec(ctx, "RESET application_name")
			return nil
		}
		if state.Last > before {
			attempt = 1 // it got further
		}
		err = fmt.Errorf("load the large objects of %s: %w", database, err)
		if ctx.Err() != nil || attempt > cfg.FetchRetries || conn != nil && !retryableLoadError(err, conn.IsClosed()) {
			return err
		}
		backoff := min(time.Duration(1<<uint(attempt-1))*time.Second, 30*time.Second)
		fmt.Fprintf(safe.Stderr, "\n  the connection was lost (%v); going on in %s...", err, backoff)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(backoff):
		}
	}
}

// largeLoader creates the objects of an archive, as a largeobject.Handler.
type largeLoader struct {
	ctx      context.Context
	conn     *pgx.Conn
	cfg      *config.Config
	database string
	state    *resume.LargeLoad
	defaults map[string]*defaultPrivileges // by owner; "" is the login

	send    *pgconn.Batch
	queued  int   // bytes in send
	size    int64 // weight of cur
	open    bool
	batch   largeBatch
	role    string
	cur     *largeobject.Object
	heavy   bool
	skip    bool
	passed  bool // sameArchive found no fault
	created bool
	last    uint32           // object that is whole in the transaction
	sum     *largeobject.Sum // of all that was read
}

func loadLarge(ctx context.Context, conn *pgx.Conn, cfg *config.Config, database string, state *resume.LargeLoad, list, data dumper.Opener) error {
	l := &largeLoader{ctx: ctx, conn: conn, cfg: cfg, database: database, state: state, send: &pgconn.Batch{}, sum: largeobject.NewSum()}
	// So that this session can be found and ended if the line to it is cut.
	// It is on record before the session takes any lock.
	name := make([]byte, 8)
	if _, err := rand.Read(name); err != nil {
		return err
	}
	state.Session = "dbdr large objects " + hex.EncodeToString(name)
	if err := cfg.Loaded.SetLargeObjects(database, *state); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_catalog.set_config('application_name', $1, false)", state.Session); err != nil {
		return err
	}
	var err error
	if l.defaults, err = largeDefaults(ctx, conn); err != nil {
		return err
	}
	lf, err := list()
	if err != nil {
		return exitcode.Wrap(exitcode.Archive, err)
	}
	defer lf.Close()
	df, err := data()
	if err != nil {
		return exitcode.Wrap(exitcode.Archive, err)
	}
	defer df.Close()
	if err := largeobject.Read(lf, df, l); err != nil {
		var pe *pgconn.PgError
		if !conn.IsClosed() && !errors.As(err, &pe) && exitcode.Of(err) != exitcode.Refused && l.sent(err) == nil {
			err = exitcode.Wrap(exitcode.Archive, err)
		}
		return err
	}
	// Both entries were read to their end, and are what the dump wrote.
	if err := l.sameArchive(); err != nil {
		return err
	}
	if err := l.commit(); err != nil {
		return err
	}
	state.Session = ""
	return nil
}

// errServer marks what is not the archive's fault.
type errServer struct{ error }

func (e errServer) Unwrap() error { return e.error }

func (l *largeLoader) sent(err error) error {
	var s errServer
	if errors.As(err, &s) {
		return s
	}
	return nil
}

// sameArchive refuses if the objects that were passed over are not the ones
// that were loaded. It is asked when they have all been read, and before
// anything else is loaded.
func (l *largeLoader) sameArchive() error {
	if l.passed {
		return nil
	}
	if l.state.Last != 0 && l.sum.String() != l.state.Digest {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("the archive is not what was loaded into %s: its large objects up to number %d, which an earlier run loaded, are others now. That archive, or this one, is damaged or was replaced. Create the database anew, delete the --resume file and restore from the beginning. This run loaded no large object", l.database, l.state.Last))
	}
	l.passed = true
	return nil
}

// largeDefaults reads the default privileges for large objects.
func largeDefaults(ctx context.Context, conn *pgx.Conn) (map[string]*defaultPrivileges, error) {
	rows, err := conn.Query(ctx, `SELECT pg_catalog.pg_get_userbyid(d.defaclrole), pg_catalog.pg_get_userbyid(d.defaclrole) = current_user, a.grantee = 0, pg_catalog.pg_get_userbyid(a.grantee)
		FROM pg_catalog.pg_default_acl d LEFT JOIN LATERAL pg_catalog.aclexplode(d.defaclacl) a ON true
		WHERE d.defaclobjtype = 'L' ORDER BY 1, 4`)
	if err != nil {
		return nil, fmt.Errorf("read the default privileges: %w", err)
	}
	defer rows.Close()
	out := map[string]*defaultPrivileges{}
	for rows.Next() {
		var owner string
		var mine bool
		var public *bool
		var role *string
		if err := rows.Scan(&owner, &mine, &public, &role); err != nil {
			return nil, err
		}
		p := out[owner]
		if p == nil {
			p = &defaultPrivileges{}
			out[owner] = p
		}
		if mine {
			out[""] = p
		}
		switch {
		case public == nil || *public:
		case len(p.Roles) == 0 || p.Roles[len(p.Roles)-1] != *role:
			p.Roles = append(p.Roles, *role)
		}
	}
	return out, rows.Err()
}

func (l *largeLoader) sql(q string) {
	l.send.ExecParams(q, nil, nil, nil, nil)
	l.queued += len(q) + statementCost
}

// sendSome sends what is queued if it is much.
func (l *largeLoader) sendSome() error {
	if l.queued < largeSendBytes {
		return nil
	}
	_, err := l.flush()
	return err
}

func (l *largeLoader) Begin(o *largeobject.Object) error {
	l.cur, l.created = o, false
	if l.skip = o.OID <= l.state.Last; !l.skip {
		if err := l.sameArchive(); err != nil {
			return err
		}
	}
	l.size = l.weight(o)
	if l.skip {
		return l.sumUp(o)
	}
	l.heavy = o.Comment != "" || !l.cfg.NoPrivileges && (o.Privileges != nil || l.defaultsOf(o) != nil)
	if l.batch.full(l.size, l.heavy) {
		if err := l.commit(); err != nil {
			return err
		}
	}
	// After the commit, whose digest ends with the object before this one.
	if err := l.sumUp(o); err != nil {
		return err
	}
	if !l.open {
		l.sql("BEGIN")
		l.sql("SET LOCAL statement_timeout = 0")
		l.open, l.role = true, ""
	}
	// The object is made by its owner. ALTER ... OWNER TO after it would take
	// a lock for each.
	if !l.cfg.NoOwner && l.role != o.Owner {
		l.sql("SET LOCAL ROLE " + quoteIdent(o.Owner))
		l.role = o.Owner
	}
	return nil
}

func (l *largeLoader) sumUp(o *largeobject.Object) error {
	l.sum.Object(o.OID, o.Size)
	return l.sum.Meta(o)
}

// weight is how much an object adds to its transaction, and to what is sent:
// a comment and privileges take room as content does.
func (l *largeLoader) weight(o *largeobject.Object) int64 {
	n := o.Size + int64(len(o.Comment))
	if !l.cfg.NoPrivileges {
		for _, g := range o.Privileges {
			n += int64(len(g.Role)) + statementCost
		}
	}
	return n
}

// statementCost is about what a statement takes beside its content.
const statementCost = 100

func (l *largeLoader) defaultsOf(o *largeobject.Object) *defaultPrivileges {
	if l.cfg.NoOwner {
		return l.defaults[""]
	}
	return l.defaults[o.Owner]
}

// The parameters go in binary form.
var binaryFormat = []int16{pgtype.BinaryFormatCode, pgtype.BinaryFormatCode, pgtype.BinaryFormatCode}

func (l *largeLoader) Piece(off int64, data []byte) error {
	if err := l.sum.Piece(l.cur.OID, off, data); err != nil || l.skip {
		return err
	}
	oid := binary.BigEndian.AppendUint32(nil, l.cur.OID)
	if !l.created && off == 0 && !l.ownerMayNot() {
		l.send.ExecParams("SELECT pg_catalog.lo_from_bytea($1, $2)", [][]byte{oid, data}, []uint32{pgtype.OIDOID, pgtype.ByteaOID}, binaryFormat[:2], nil)
	} else {
		l.create()
		at := binary.BigEndian.AppendUint64(nil, uint64(off))
		l.send.ExecParams("SELECT pg_catalog.lo_put($1, $2, $3)", [][]byte{oid, at, data}, []uint32{pgtype.OIDOID, pgtype.Int8OID, pgtype.ByteaOID}, binaryFormat, nil)
	}
	l.created = true
	l.queued += len(data) + statementCost
	return l.sendSome()
}

func (l *largeLoader) create() {
	if !l.created {
		l.send.ExecParams("SELECT pg_catalog.lo_create($1)", [][]byte{binary.BigEndian.AppendUint32(nil, l.cur.OID)}, []uint32{pgtype.OIDOID}, binaryFormat[:1], nil)
		l.queued += statementCost
		if l.ownerMayNot() {
			l.sql(fmt.Sprintf("GRANT ALL ON LARGE OBJECT %d TO CURRENT_USER", l.cur.OID))
		}
	}
	l.created = true
}

// ownerMayNot reports whether default privileges could keep the owner itself
// from writing what it has just created. The GRANT is undone by
// largePrivileges.
func (l *largeLoader) ownerMayNot() bool { return !l.cfg.NoPrivileges && l.defaultsOf(l.cur) != nil }

func (l *largeLoader) End() error {
	if l.skip {
		return nil
	}
	l.create()
	if !l.cfg.NoPrivileges {
		for _, s := range largePrivileges(l.cur, l.cfg.NoOwner, l.defaultsOf(l.cur)) {
			l.sql(s)
			if err := l.sendSome(); err != nil {
				return err
			}
		}
	}
	if l.cur.Comment != "" {
		l.sql(fmt.Sprintf("COMMENT ON LARGE OBJECT %d IS %s", l.cur.OID, quoteLiteral(l.cur.Comment)))
	}
	l.batch.add(l.size, l.heavy)
	l.last = l.cur.OID
	return l.sendSome()
}

// flush sends what is queued and returns the last statement's result.
func (l *largeLoader) flush() (*pgconn.Result, error) {
	send := l.send
	l.send, l.queued = &pgconn.Batch{}, 0
	res, err := l.conn.PgConn().ExecBatch(l.ctx, send).ReadAll()
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return nil, exitcode.Wrap(exitcode.Refused, fmt.Errorf("a large object with a number of the dump was created here while the restore ran, by something else: %w (%s). It was not changed, and the large objects from this transaction on were not loaded. %s", err, pe.Detail, largeWaysOut))
		}
		return nil, errServer{err}
	}
	if len(res) == 0 {
		return nil, nil
	}
	return res[len(res)-1], nil
}

// commit ends the open transaction. Its ID is on record before the COMMIT is
// sent, so that if the answer does not come the objects can be told from
// somebody else's.
func (l *largeLoader) commit() error {
	if !l.open {
		return nil
	}
	l.sql("SELECT pg_catalog.txid_current()::text")
	res, err := l.flush()
	if err != nil {
		return err
	}
	last := l.last
	if l.state.TxID, err = strconv.ParseInt(string(res.Rows[0][0]), 10, 64); err != nil {
		return errServer{err}
	}
	digest := l.sum.String()
	l.state.TxLast, l.state.TxDigest = last, digest
	if err := l.cfg.Loaded.SetLargeObjects(l.database, *l.state); err != nil {
		return errServer{err}
	}
	l.sql("COMMIT")
	if res, err = l.flush(); err != nil {
		return err
	}
	if tag := res.CommandTag.String(); tag != "COMMIT" {
		return errServer{fmt.Errorf("the server answered %s to a COMMIT", tag)}
	}
	*l.state = resume.LargeLoad{Last: last, Digest: digest, Session: l.state.Session}
	l.open, l.batch = false, largeBatch{}
	return nil
}
