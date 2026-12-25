package clickhouse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/report"
)

// defaultFetchBatchSize is the row count per extraction chunk when
// --fetch-batch-size isn't set.
const defaultFetchBatchSize = 100_000

// writeData streams all rows of e and writes them as INSERT statements.
//
// Tables with a usable sorting key are paginated by key range in bounded
// chunks (see writeDataChunked) rather than read in one unbounded query:
// a single multi-hundred-million-row SELECT held open for however long
// that takes is exactly the kind of query a busy server can stall for
// minutes at a time, and clickhouse-go's read timeout (5 minutes by
// default) then kills the whole dump with no way to resume. Chunking
// bounds each individual query and makes a transient failure cost one
// chunk's progress, not the whole table. Tables with no sorting key
// (Log-family engines, an explicit ORDER BY tuple()) fall back to the
// original single-query behavior.
func writeData(ctx context.Context, d *Dumper, w io.Writer, e *entity, cfg *config.Config) error {
	cw := &report.Counter{W: w}
	w = cw
	cfg.Report.Begin(e.Database, e.Name)
	defer func() { cfg.Report.End(e.Database, e.Name, cw.N) }()

	keyExprs := splitTopLevelExpressions(e.SortingKey)
	if len(keyExprs) == 0 {
		return writeDataUnchunked(ctx, d.conn, w, e, cfg, "")
	}
	return writeDataChunked(ctx, d, w, e, cfg, keyExprs)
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
	for i, r := range s {
		switch r {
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

// writeDataChunked paginates e's data by keyExprs (its sorting key),
// fetching and formatting one bounded chunk at a time. Each chunk is
// buffered in memory and only written to w once it completes in full, so
// a mid-chunk failure can be retried (after reconnecting) without risking
// duplicate output -- the previous chunk's cursor (lastKeyValues) is only
// advanced after a chunk succeeds.
func writeDataChunked(ctx context.Context, d *Dumper, w io.Writer, e *entity, cfg *config.Config, keyExprs []string) error {
	chunkSize := cfg.FetchBatchSize
	if chunkSize <= 0 {
		chunkSize = defaultFetchBatchSize
	}
	maxAttempts := cfg.FetchRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastKeyValues []any
	totalRows := 0

	for {
		var buf bytes.Buffer
		var rowsInChunk int
		var newLastKeyValues []any
		var chunkErr error

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			buf.Reset()
			rowsInChunk, newLastKeyValues, chunkErr = fetchChunk(ctx, d.conn, &buf, e, cfg, keyExprs, lastKeyValues, chunkSize)
			if chunkErr == nil {
				break
			}
			if attempt == maxAttempts || !isRetryableErr(chunkErr) {
				break
			}

			backoff := time.Duration(1<<uint(attempt-1)) * time.Second
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			time.Sleep(backoff)

			if err := d.reconnect(ctx, cfg); err != nil {
				return fmt.Errorf("%s.%s: reconnect after fetch failure: %w", e.Database, e.Name, err)
			}
		}
		if chunkErr != nil {
			return fmt.Errorf("%s.%s: fetch data (after %d row(s) already dumped): %w", e.Database, e.Name, totalRows, chunkErr)
		}

		if _, err := w.Write(buf.Bytes()); err != nil {
			return fmt.Errorf("write data for %s.%s: %w", e.Database, e.Name, err)
		}
		totalRows += rowsInChunk
		lastKeyValues = newLastKeyValues

		if rowsInChunk == 0 {
			break
		}
		// Deliberately NOT "rowsInChunk < chunkSize": a mid-stream
		// connection hiccup can truncate a chunk's row stream without
		// res.Err() ever surfacing an error, which would otherwise look
		// identical to a legitimate short final page and silently stop
		// the dump early -- losing however many rows were left. Only a
		// genuinely empty page is a reliable end-of-table signal; a
		// short-but-nonempty one still gets one more (correctly bounded,
		// possibly empty) fetch to confirm.
	}

	if totalRows > 0 {
		fmt.Fprintln(w)
	}
	warnSingleRowInserts(e, cfg, totalRows)
	cfg.Report.AddRows(e.Database, e.Name, int64(totalRows), true)

	// The cursor above only walks rows whose whole key compares with
	// itself. The rest -- a NULL or NaN in any key column -- can be
	// neither ordered nor resumed from, so they are fetched once here
	// (bug 0012).
	if err := writeDataUnchunked(ctx, d.conn, w, e, cfg, incomparableKeysPredicate(keyExprs)); err != nil {
		return fmt.Errorf("%s.%s: fetch rows with a NULL or NaN key: %w", e.Database, e.Name, err)
	}
	return nil
}

// comparableKeysPredicate matches the rows whose sorting key, taken as a
// tuple, compares with itself: no key column is NULL or NaN. Only those
// rows can be paginated by "(keys) > (last keys)".
func comparableKeysPredicate(keyExprs []string) string {
	keyList := strings.Join(keyExprs, ", ")
	return fmt.Sprintf("ifNull((%s) >= (%s), 0)", keyList, keyList)
}

// incomparableKeysPredicate is the complement of comparableKeysPredicate.
func incomparableKeysPredicate(keyExprs []string) string {
	return "NOT " + comparableKeysPredicate(keyExprs)
}

// fetchChunk runs one bounded, key-paginated SELECT for e and writes
// INSERT statements for its rows into buf. It returns the row count and
// the pagination key values of the last row scanned (nil if the chunk was
// empty), for use as the next chunk's lower bound.
func fetchChunk(ctx context.Context, conn driver.Conn, buf *bytes.Buffer, e *entity, cfg *config.Config, keyExprs []string, lastKeyValues []any, chunkSize int) (rowCount int, newLastKeyValues []any, err error) {
	query, args := buildChunkQuery(e, keyExprs, lastKeyValues, chunkSize)

	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return 0, nil, fmt.Errorf("select data: %w", err)
	}
	defer rows.Close()

	columnTypes := rows.ColumnTypes()
	columns := rows.Columns()
	numKeyCols := len(keyExprs)
	numRealCols := len(columns) - numKeyCols
	if numRealCols <= 0 {
		return 0, nil, fmt.Errorf("unexpected column count %d for %d pagination key expression(s)", len(columns), numKeyCols)
	}

	scanTypes := make([]reflect.Type, len(columnTypes))
	for i, ct := range columnTypes {
		scanTypes[i] = ct.ScanType()
	}

	insertPrefix := fmt.Sprintf("INSERT INTO %s.%s (%s)", quoteIdent(e.Database), quoteIdent(e.Name), strings.Join(quoteIdents(columns[:numRealCols]), ", "))

	batchSize := 1
	if cfg.SplitInsert {
		batchSize = cfg.SplitInsertSize
	}
	batch := make([]string, 0, batchSize)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		writeInsert(buf, insertPrefix, batch, cfg.DataCompact)
		batch = batch[:0]
	}

	var lastDest []any // only the final row's scan destination is ever needed as the next chunk's cursor
	for rows.Next() {
		dest := make([]any, len(scanTypes))
		for i, t := range scanTypes {
			dest[i] = reflect.New(t).Interface()
		}
		if err := rows.Scan(dest...); err != nil {
			return rowCount, nil, fmt.Errorf("scan row %d: %w", rowCount+1, err)
		}

		vals := make([]string, numRealCols)
		for i := 0; i < numRealCols; i++ {
			vals[i] = formatValue(reflect.ValueOf(dest[i]).Elem().Interface())
		}
		batch = append(batch, "("+strings.Join(vals, ",")+")")
		rowCount++
		lastDest = dest

		if len(batch) >= batchSize {
			flush()
		}
	}
	if err := rows.Err(); err != nil {
		return rowCount, nil, fmt.Errorf("iterate rows: %w", err)
	}
	flush()

	if lastDest == nil {
		return rowCount, nil, nil
	}
	lastVals := make([]any, numKeyCols)
	for i := 0; i < numKeyCols; i++ {
		lastVals[i] = reflect.ValueOf(lastDest[numRealCols+i]).Elem().Interface()
	}
	return rowCount, lastVals, nil
}

// buildChunkQuery builds the SELECT for one chunk: the real columns plus
// each pagination key expression aliased as a synthetic trailing column
// (so its value is available for the next chunk's lower bound even when
// the key is a function of a column, not a column itself), bounded below
// by lastKeyValues via row-wise tuple comparison (ClickHouse evaluates
// "(a, b) > (x, y)" lexicographically, matching "ORDER BY a, b"
// semantics) and above by LIMIT chunkSize.
func buildChunkQuery(e *entity, keyExprs []string, lastKeyValues []any, chunkSize int) (string, []any) {
	keyList := strings.Join(keyExprs, ", ")

	syntheticCols := make([]string, len(keyExprs))
	for i, expr := range keyExprs {
		syntheticCols[i] = fmt.Sprintf("(%s) AS __dbdump_key%d", expr, i)
	}

	query := fmt.Sprintf("SELECT *, %s FROM %s.%s", strings.Join(syntheticCols, ", "), quoteIdent(e.Database), quoteIdent(e.Name))

	// Every chunk is limited to rows whose key compares with itself. A row
	// with a NULL or NaN key matches no "(keys) > (last keys)" bound, and
	// without this condition the first chunk, which has no bound, would
	// return some of them and the later chunks none (bug 0012). Those rows
	// are fetched separately, after the last chunk.
	query += " WHERE " + comparableKeysPredicate(keyExprs)

	var args []any
	if lastKeyValues != nil {
		placeholders := make([]string, len(keyExprs))
		for i := range keyExprs {
			placeholders[i] = fmt.Sprintf("$%d", i+1)
		}
		query += fmt.Sprintf(" AND (%s) > (%s)", keyList, strings.Join(placeholders, ", "))
		args = lastKeyValues
	}

	query += fmt.Sprintf(" ORDER BY %s LIMIT %d", keyList, chunkSize)
	return query, args
}

// isRetryableErr reports whether err looks like a transient network/
// connection failure worth reconnecting and retrying, as opposed to a
// data or query-correctness error that would just fail identically again.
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

// writeDataUnchunked is the original single-query extraction, used for
// tables with no usable sorting key and, with a predicate, for the rows a
// key cursor cannot reach. An empty predicate selects every row.
func writeDataUnchunked(ctx context.Context, conn driver.Conn, w io.Writer, e *entity, cfg *config.Config, predicate string) error {
	query := fmt.Sprintf("SELECT * FROM %s.%s", quoteIdent(e.Database), quoteIdent(e.Name))
	if predicate != "" {
		query += " WHERE " + predicate
	}
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return fmt.Errorf("select data: %w", err)
	}
	defer rows.Close()

	columnTypes := rows.ColumnTypes()
	columns := rows.Columns()
	if len(columns) == 0 {
		return nil
	}

	scanTypes := make([]reflect.Type, len(columnTypes))
	for i, ct := range columnTypes {
		scanTypes[i] = ct.ScanType()
	}

	insertPrefix := fmt.Sprintf("INSERT INTO %s.%s (%s)", quoteIdent(e.Database), quoteIdent(e.Name), strings.Join(quoteIdents(columns), ", "))

	batchSize := 1
	if cfg.SplitInsert {
		batchSize = cfg.SplitInsertSize
	}

	batch := make([]string, 0, batchSize)
	rowCount := 0

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		writeInsert(w, insertPrefix, batch, cfg.DataCompact)
		batch = batch[:0]
		return nil
	}

	for rows.Next() {
		dest := make([]any, len(scanTypes))
		for i, t := range scanTypes {
			dest[i] = reflect.New(t).Interface()
		}
		if err := rows.Scan(dest...); err != nil {
			return fmt.Errorf("scan row %d: %w", rowCount+1, err)
		}

		vals := make([]string, len(dest))
		for i, d := range dest {
			vals[i] = formatValue(reflect.ValueOf(d).Elem().Interface())
		}
		batch = append(batch, "("+strings.Join(vals, ",")+")")
		rowCount++

		if len(batch) >= batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate rows: %w", err)
	}
	if err := flush(); err != nil {
		return err
	}

	if rowCount > 0 {
		fmt.Fprintln(w)
	}
	// A table read in two fetches (its comparable rows, then the rest)
	// is counted by its caller; one read whole is counted here.
	if predicate == "" {
		warnSingleRowInserts(e, cfg, rowCount)
	}
	cfg.Report.AddRows(e.Database, e.Name, int64(rowCount), true)
	return nil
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
		fmt.Fprintln(os.Stderr, msg)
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
