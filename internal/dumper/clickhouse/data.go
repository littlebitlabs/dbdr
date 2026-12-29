package clickhouse

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/safe"
)

// defaultFetchBatchSize is the row count per extraction chunk when
// --fetch-batch-size isn't set.
const defaultFetchBatchSize = 100_000

// writeData writes the rows of e as INSERT statements.
//
// A table is not read in one unbounded query: a SELECT of several hundred
// million rows is what a busy server stalls for minutes at a time, and
// the driver's read timeout then ends the whole dump. It is read in
// ranges of its leading sorting key (see tableRanges), each of which goes
// to the spool first, so a failure costs one range and a retry leaves
// nothing half written.
//
// It used to page with "(key) > (last key of the page before) LIMIT n". A
// sorting key need not be unique, so the rows that shared the last key of
// a page and did not fit in it were left out (bug 0030).
func writeData(ctx context.Context, d *Dumper, w io.Writer, e *entity, cfg *config.Config, spool *compress.Spool) error {
	cw := &report.Counter{W: w}
	w = cw
	cfg.Report.Begin(e.Database, e.Name)
	defer func() { cfg.Report.End(e.Database, e.Name, cw.N) }()

	rowCount, err := countRows(ctx, d, e, "")
	if err != nil {
		return err
	}
	keyExprs := splitTopLevelExpressions(e.SortingKey)
	predicates, err := tableRanges(ctx, d, e, cfg, keyExprs, rowCount)
	if err != nil {
		return err
	}
	total := 0
	for _, predicate := range predicates {
		n, err := writeRange(ctx, d, w, e, cfg, predicate, keyExprs, spool)
		if err != nil {
			return fmt.Errorf("%s.%s: fetch data (after %d row(s) already dumped): %w", e.Database, e.Name, total, err)
		}
		total += n
	}
	if total > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	warnSingleRowInserts(e, cfg, total)
	cfg.Report.AddRows(e.Database, e.Name, int64(total), true)
	return nil
}

// tableRanges returns the conditions that part the about rowCount rows of
// e into ranges of about --fetch-batch-size: every row is in exactly one,
// whatever its key. It is one empty condition, the whole table, if e is
// small, has no sorting key, or has one that quantiles() does not take,
// such as a String.
func tableRanges(ctx context.Context, d *Dumper, e *entity, cfg *config.Config, keyExprs []string, rowCount uint64) ([]string, error) {
	chunkSize := cfg.FetchBatchSize
	if chunkSize <= 0 {
		chunkSize = defaultFetchBatchSize
	}
	n := int(min(rowCount/uint64(chunkSize), maxNativeRanges))
	if n <= 1 || len(keyExprs) == 0 {
		return []string{""}, nil
	}
	boundaries, err := computeRangeBoundaries(ctx, d.conn, e, keyExprs[0], "", n)
	if err != nil {
		if isUnsupportedQuantileType(err) {
			return []string{""}, nil
		}
		return nil, fmt.Errorf("compute range boundaries: %w", err)
	}
	return buildRangePredicates(keyExprs[0], boundaries), nil
}

// writeRange writes the rows of e that predicate selects ("" for all) to
// w, in the order of the sorting key, and returns how many there were. A
// transient failure is tried again.
func writeRange(ctx context.Context, d *Dumper, w io.Writer, e *entity, cfg *config.Config, predicate string, keyExprs []string, spool *compress.Spool) (int, error) {
	query := fmt.Sprintf("SELECT %s FROM %s.%s%s", e.selectList(), quoteIdent(e.Database), quoteIdent(e.Name), where(predicate))
	if len(keyExprs) > 0 {
		query += " ORDER BY " + strings.Join(keyExprs, ", ")
	}
	defer func() { _ = spool.Reset() }()
	spool.PassTo(w, 0)

	for attempt := 1; ; attempt++ {
		n, err := readRange(ctx, d, spool, e, cfg, predicate, query)
		if err == nil {
			return n, spool.CopyTo(w, 0, 0)
		}
		if spool.Passed() {
			return 0, fmt.Errorf("it is larger than the spool file may be, so it is not retried; give TMPDIR more space: %w", err)
		}
		if attempt > cfg.FetchRetries || !isRetryableErr(err) {
			return 0, err
		}
		time.Sleep(min(time.Duration(1<<uint(attempt-1))*time.Second, 30*time.Second))
		if err := d.reconnect(ctx, cfg); err != nil {
			return 0, fmt.Errorf("reconnect after fetch failure: %w", err)
		}
		if err := spool.Reset(); err != nil {
			return 0, err
		}
	}
}

// readRange is one attempt of writeRange. It writes to the spool.
func readRange(ctx context.Context, d *Dumper, spool io.Writer, e *entity, cfg *config.Config, predicate, query string) (int, error) {
	want, err := countRows(ctx, d, e, predicate)
	if err != nil {
		return 0, err
	}
	bw := bufio.NewWriterSize(spool, 1<<20)
	n, err := writeRows(ctx, d.conn, bw, e, cfg, query)
	if err != nil {
		return 0, err
	}
	if err := bw.Flush(); err != nil {
		return 0, err
	}
	return n, checkAllRead(ctx, d, e, predicate, want, n)
}

// errShortRead is a result that ended before its last row, and without an
// error: a dropped connection can look like that to the driver.
var errShortRead = errors.New("the connection ended before the last row")

// checkAllRead returns errShortRead if got rows are fewer than the server
// had before the query, want, and still has. (Rows can also have been
// deleted, or merged away.)
func checkAllRead(ctx context.Context, d *Dumper, e *entity, predicate string, want uint64, got int) error {
	if uint64(got) >= want {
		return nil
	}
	now, err := countRows(ctx, d, e, predicate)
	if err != nil {
		return err
	}
	if uint64(got) < now {
		return fmt.Errorf("%w: got %d of %d", errShortRead, got, now)
	}
	return nil
}

// splitTopLevelExpressions splits a comma-separated ORDER BY expression
// list (system.tables.sorting_key) into individual expressions, respecting
// parenthesis/bracket nesting so a multi-argument function call isn't
// split on its own internal commas (e.g. "toStartOfMonth(created_at), id"
// splits into ["toStartOfMonth(created_at)", "id"], not three pieces).
// Returns nil for an empty or effectively-empty ("tuple()") key.
func splitTopLevelExpressions(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" || s == "tuple()" {
		return nil
	}

	var result []string
	depth := 0
	start := 0
	var quote rune // set inside a quoted name or string
	escaped := false
	for i, r := range s {
		if quote != 0 {
			if !escaped && r == quote {
				quote = 0
			}
			escaped = !escaped && r == '\\'
			continue
		}
		switch r {
		case '`', '\'':
			quote = r
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case ',':
			if depth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					result = append(result, part)
				}
				start = i + 1
			}
		}
	}
	if part := strings.TrimSpace(s[start:]); part != "" {
		result = append(result, part)
	}
	return result
}

func isRetryableErr(err error) bool {
	if err == nil {
		return false
	}

	// An error the server reported is never transient, whatever its text
	// contains (a message that mentions "EOF" used to be retried).
	var srvErr *serverError
	if errors.As(err, &srvErr) {
		return false
	}
	if errors.Is(err, errShortRead) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, ch.ErrConnectionClosed) || errors.Is(err, ch.ErrAcquireConnTimeout) {
		return true
	}

	// clickhouse-go wraps low-level I/O errors in its own error types
	// (e.g. "clickhouse [Decode]: ... read tcp ...: i/o timeout") without
	// necessarily preserving net.Error through errors.As, so also match
	// on message content for the common transient cases.
	msg := err.Error()
	for _, needle := range []string{"i/o timeout", "connection reset", "broken pipe", "unexpected EOF", "connection refused", "EOF"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// writeRows runs query and writes its rows as INSERT statements for e. It
// returns how many there were.
func writeRows(ctx context.Context, conn driver.Conn, w io.Writer, e *entity, cfg *config.Config, query string) (int, error) {
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("select data: %w", err)
	}
	defer rows.Close()

	columnTypes := rows.ColumnTypes()
	columns := rows.Columns()
	if len(columns) == 0 {
		return 0, nil
	}

	scanTypes := make([]reflect.Type, len(columnTypes))
	for i, ct := range columnTypes {
		scanTypes[i] = ct.ScanType()
	}

	insertPrefix := fmt.Sprintf("INSERT INTO %s.%s (%s)", quoteIdent(e.Database), quoteIdent(e.Name), strings.Join(quoteIdents(columns), ", ")) + e.insertSettings()

	batchSize := 1
	if cfg.SplitInsert {
		batchSize = cfg.SplitInsertSize
	}

	batch := make([]string, 0, batchSize)
	rowCount := 0

	flush := func() {
		if len(batch) == 0 {
			return
		}
		writeInsert(w, insertPrefix, batch, cfg.DataCompact)
		batch = batch[:0]
	}

	for rows.Next() {
		dest := make([]any, len(scanTypes))
		for i, t := range scanTypes {
			dest[i] = reflect.New(t).Interface()
		}
		if err := rows.Scan(dest...); err != nil {
			return rowCount, fmt.Errorf("scan row %d: %w", rowCount+1, err)
		}

		vals := make([]string, len(dest))
		for i, d := range dest {
			vals[i] = formatValue(reflect.ValueOf(d).Elem().Interface())
		}
		batch = append(batch, "("+strings.Join(vals, ",")+")")
		rowCount++

		if len(batch) >= batchSize {
			flush()
		}
	}
	if err := rows.Err(); err != nil {
		return rowCount, fmt.Errorf("iterate rows: %w", err)
	}
	flush()

	return rowCount, nil
}

// singleRowInsertWarnRows is the table size from which a dump of
// single-row INSERTs gets a warning.
const singleRowInsertWarnRows = 100_000

// singleRowInsertWarning is what a dump says about a large table it
// wrote as one INSERT per row, or "" if there is nothing to say. Such a
// file is correct but slow to replay, and `dbdr restore` does not load
// SQL data at all (issue #38).
func singleRowInsertWarning(database, table string, rows int, splitInsert bool) string {
	if splitInsert || rows < singleRowInsertWarnRows {
		return ""
	}
	return fmt.Sprintf("warning: %s.%s: %d rows written as one INSERT each, which is slow to replay. "+
		"Pass --split-insert-size=10000, or use --format=native or --format=portable, which `dbdr restore` loads",
		database, table, rows)
}

func warnSingleRowInserts(e *entity, cfg *config.Config, rows int) {
	if msg := singleRowInsertWarning(e.Database, e.Name, rows, cfg.SplitInsert); msg != "" {
		fmt.Fprintln(safe.Stderr, msg)
	}
}

func writeInsert(w io.Writer, prefix string, rowTuples []string, compact bool) {
	if compact {
		fmt.Fprintf(w, "%s VALUES %s;\n", prefix, strings.Join(rowTuples, ","))
		return
	}
	fmt.Fprintf(w, "%s\nVALUES\n", prefix)
	for i, t := range rowTuples {
		sep := ","
		if i == len(rowTuples)-1 {
			sep = ";"
		}
		fmt.Fprintf(w, "    %s%s\n", t, sep)
	}
}

func quoteIdents(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = quoteIdent(n)
	}
	return out
}
