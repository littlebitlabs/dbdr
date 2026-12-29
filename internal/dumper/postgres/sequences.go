package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// introspectSequences returns every sequence of the database's own
// schemas: those of serial columns, those of identity columns
// (SeqIdentity), those no column owns, and those of extensions. Of the last,
// Registered are the ones whose value a dump holds: the extension registers
// them, or a table with a column that owns them. pg_dump writes the rows of
// such a table and not where its sequence stands.
//
// A login can see a sequence and not be allowed to read it. Asked for
// its value all the same, the server would end the snapshot the whole
// dump reads from, so the right is looked at first (bug 0026).
func introspectSequences(ctx context.Context, conn *pgx.Conn) ([]*entity, error) {
	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname, format_type(s.seqtypid, NULL), s.seqstart, s.seqmin, s.seqmax,
		       s.seqincrement, s.seqcycle, s.seqcache, c.relpersistence = 'u',
		       coalesce(tn.nspname, ''), coalesce(t.relname, ''), coalesce(a.attname, ''), coalesce(d.deptype = 'i', false),
		       r.reads, CASE WHEN r.uses AND NOT r.reads THEN pg_sequence_last_value(c.oid) END,
		       coalesce(xt.extname, ''),
		       xt.cond IS NOT NULL OR xt.extname IS NOT NULL AND EXISTS (SELECT 1 FROM pg_extension oe WHERE t.oid = ANY (oe.extconfig))
		FROM pg_sequence s
		JOIN pg_class c ON c.oid = s.seqrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_depend d ON d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.objsubid = 0
		     AND d.refclassid = 'pg_class'::regclass AND d.refobjsubid > 0 AND d.deptype IN ('a', 'i')
		LEFT JOIN pg_class t ON t.oid = d.refobjid
		LEFT JOIN pg_namespace tn ON tn.oid = t.relnamespace
		LEFT JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
		CROSS JOIN LATERAL (
			-- A standby has no rows of an unlogged relation to read.
			SELECT NOT (c.relpersistence = 'u' AND pg_is_in_recovery())
			         AND has_schema_privilege(n.oid, 'USAGE') AND has_table_privilege(c.oid, 'SELECT') AS reads,
			       NOT (c.relpersistence = 'u' AND pg_is_in_recovery()) AND has_sequence_privilege(c.oid, 'USAGE') AS uses
		) r`+membershipJoin+`
		WHERE `+userNamespace+`
		ORDER BY n.nspname, c.relname`)
	if err != nil {
		return nil, fmt.Errorf("query sequences: %w", err)
	}
	defer rows.Close()
	var out []*entity
	for rows.Next() {
		e := &entity{Kind: kindSequence}
		var reads bool
		var last *int64
		if err := rows.Scan(&e.Schema, &e.Name, &e.SeqDataType, &e.SeqStart, &e.SeqMin, &e.SeqMax,
			&e.SeqIncrement, &e.SeqCycle, &e.SeqCache, &e.Unlogged,
			&e.SeqOwnerSchema, &e.SeqOwnerTable, &e.SeqOwnerColumn, &e.SeqIdentity, &reads, &last, &e.Extension, &e.Registered); err != nil {
			return nil, fmt.Errorf("scan sequence: %w", err)
		}
		switch {
		case reads:
			e.seqReadable = true
		case last != nil:
			e.SeqLastValue = *last
		default:
			// With USAGE alone the server gives the value once nextval()
			// was called. Before that it could be anything ALTER
			// SEQUENCE ... RESTART made it.
			e.SeqUnread = true
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// readSequenceValues reads where each sequence stands, from the sequence
// itself: pg_sequences does not say where one starts that was set back
// or forward and not used since.
func readSequenceValues(ctx context.Context, conn *pgx.Conn, seqs []*entity) error {
	batch := &pgx.Batch{}
	for _, e := range seqs {
		if e.seqReadable {
			batch.Queue("SELECT last_value, NOT is_called FROM " + e.qualifiedName()).QueryRow(func(row pgx.Row) error {
				if err := row.Scan(&e.SeqLastValue, &e.SeqNeverCalled); err != nil {
					return fmt.Errorf("read the value of sequence %s: %w", e.qualifiedName(), err)
				}
				return nil
			})
		}
	}
	if batch.Len() == 0 {
		return nil
	}
	return conn.SendBatch(ctx, batch).Close()
}

// setvalStatement puts a sequence where it was, or is "" if a new one is
// there already, or if where it was is not known.
func setvalStatement(e *entity) string {
	if e.SeqUnread || (e.SeqNeverCalled && e.SeqLastValue == e.SeqStart) {
		return ""
	}
	return fmt.Sprintf("SELECT pg_catalog.setval(%s, %d, %t)", quoteLiteral(e.qualifiedName()), e.SeqLastValue, !e.SeqNeverCalled)
}

// sequenceBounds is the MINVALUE and MAXVALUE of a sequence of this type
// that names none.
func sequenceBounds(dataType string, increment int64) (lowest, highest int64) {
	switch dataType {
	case "smallint":
		lowest, highest = -1<<15, 1<<15-1
	case "integer":
		lowest, highest = -1<<31, 1<<31-1
	default:
		lowest, highest = -1<<63, 1<<63-1
	}
	if increment < 0 {
		return lowest, -1
	}
	return 1, highest
}

// identityOptions is what an identity column's sequence has that a new
// one would not: " (START WITH 100 CYCLE)", or "".
func identityOptions(seq *entity) string {
	if seq == nil {
		return ""
	}
	var o []string
	if seq.Schema != seq.SeqOwnerSchema || seq.Name != seq.SeqOwnerTable+"_"+seq.SeqOwnerColumn+"_seq" {
		o = append(o, "SEQUENCE NAME "+seq.qualifiedName())
	}
	lowest, highest := sequenceBounds(seq.SeqDataType, seq.SeqIncrement)
	start := seq.SeqMin
	if seq.SeqIncrement < 0 {
		start = seq.SeqMax
	}
	if seq.SeqStart != start {
		o = append(o, fmt.Sprintf("START WITH %d", seq.SeqStart))
	}
	if seq.SeqIncrement != 1 {
		o = append(o, fmt.Sprintf("INCREMENT BY %d", seq.SeqIncrement))
	}
	if seq.SeqMin != lowest {
		o = append(o, fmt.Sprintf("MINVALUE %d", seq.SeqMin))
	}
	if seq.SeqMax != highest {
		o = append(o, fmt.Sprintf("MAXVALUE %d", seq.SeqMax))
	}
	if seq.SeqCache > 1 {
		o = append(o, fmt.Sprintf("CACHE %d", seq.SeqCache))
	}
	if seq.SeqCycle {
		o = append(o, "CYCLE")
	}
	if len(o) == 0 {
		return ""
	}
	return " (" + strings.Join(o, " ") + ")"
}

// identityPersistence are the statements for identity sequences that are
// logged where their table is not, or the other way round. Before
// PostgreSQL 15 no sequence was unlogged, and nothing can be said.
func identityPersistence(seqs []*entity, tables map[string]*entity, serverVersion int) []string {
	if serverVersion < 150000 {
		return nil
	}
	var out []string
	for _, s := range seqs {
		t := tables[tablekey.Postgres(s.SeqOwnerSchema, s.SeqOwnerTable)]
		if t == nil || t.Unlogged == s.Unlogged {
			continue
		}
		word := "LOGGED"
		if s.Unlogged {
			word = "UNLOGGED"
		}
		out = append(out, optional(fmt.Sprintf("ALTER SEQUENCE %s SET %s", s.qualifiedName(), word)))
	}
	return out
}
