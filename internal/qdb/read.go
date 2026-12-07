package qdb

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	qdbapi "github.com/bureau14/qdb-api-go/v3"

	"github.com/bureau14/qdb-api-rest/internal/celltext"
	"github.com/bureau14/qdb-api-rest/internal/model"
)

// ColumnEquals is one equality filter of a table read. It keeps the rows
// whose Column holds Value. Value is text as the CSV and NDJSON formats
// write a cell, such as 10 for an int64 column.
type ColumnEquals struct {
	Column, Value string
}

// ReadOptions narrows a table read. A nil Columns reads every column,
// $table and $timestamp first. A named list reads those columns in that
// order, with the specials only when named. Start and End are both set
// or both zero. The binding judges the pair when the reader opens,
// before any fetch. A read with Where answers only the rows that match
// every pair, and a nil Where answers every row. A pair may name
// $timestamp and not $table. The read refuses a pair on $table, a value
// that does not parse as its column's type and a double that is not
// finite, and qdbd judges everything else about a pair. BatchSize is
// the most rows one fetch returns, and zero means model.BatchSize.
type ReadOptions struct {
	Columns    []string
	Start, End time.Time
	Where      []ColumnEquals
	BatchSize  int
}

// readerOptions converts the options into the bulk reader's options for
// a read of the table called name, with clause as its WHERE clause. A
// zero range is no range, so the binding reads the whole table, and an
// empty clause keeps every row.
func (o ReadOptions) readerOptions(name, clause string) qdbapi.ReaderOptions {
	return qdbapi.NewReaderOptions().
		WithTables([]string{name}).
		WithColumns(o.Columns).
		WithTimeRange(o.Start, o.End).
		WithFilter(clause).
		WithBatchSize(cmp.Or(o.BatchSize, model.BatchSize))
}

// ErrUnknownColumn is the read error for a requested column the table
// does not have. The read checks the requested columns against the
// table's metadata before it opens the reader, because the reader itself
// refuses such a read only once it has rows to fetch.
var ErrUnknownColumn = errors.New("qdb: unknown column")

// ErrInvalidFilter is the read error for a filter value that does not
// parse as its column's type, or a double filter value that is not
// finite.
var ErrInvalidFilter = errors.New("qdb: invalid filter")

// specialFields are the two columns every table has and the reader
// answers non-nullable: the table a row came from and its index.
var specialFields = map[string]arrow.Field{
	"$table":     {Name: "$table", Type: qdbapi.TsColumnString.ArrowType()},
	"$timestamp": {Name: "$timestamp", Type: qdbapi.TsColumnTimestamp.ArrowType()},
}

// dataFields is the table's own columns as the reader answers them, each
// nullable and in the binding's Arrow type for its column type: as a
// list in the table's order, and as a map by name for picking a
// requested subset.
func dataFields(cols []qdbapi.TsColumnInfo) ([]arrow.Field, map[string]arrow.Field) {
	fields := make([]arrow.Field, len(cols))
	byName := make(map[string]arrow.Field, len(cols))
	for i, c := range cols {
		fields[i] = arrow.Field{Name: c.Name(), Type: c.Type().ArrowType(), Nullable: true}
		byName[c.Name()] = fields[i]
	}
	return fields, byName
}

// schemaOf returns the schema the reader gives for a table of these
// fields, as dataFields builds them, read under the options. An unknown
// requested name is ErrUnknownColumn.
func schemaOf(fields []arrow.Field, byName map[string]arrow.Field, o ReadOptions) (*arrow.Schema, error) {
	// The schema follows the reader's layout. Without a column list it is
	// $table, $timestamp, then the table's columns. With one it is the
	// requested names in their order, and the two specials appear only
	// when named, like any column.
	if o.Columns == nil {
		return arrow.NewSchema(append([]arrow.Field{specialFields["$table"], specialFields["$timestamp"]}, fields...), nil), nil
	}
	picked := make([]arrow.Field, len(o.Columns))
	for i, name := range o.Columns {
		f, ok := specialFields[name]
		if !ok {
			if f, ok = byName[name]; !ok {
				return nil, fmt.Errorf("%w: %s", ErrUnknownColumn, name)
			}
		}
		picked[i] = f
	}
	return arrow.NewSchema(picked, nil), nil
}

// quote returns s between two quote marks q, with a backslash before
// each q and each backslash in s. qdbd reads a string literal between
// single quotes and a name between double quotes this way.
func quote(s string, q byte) string {
	// qdbd refuses the SQL doubled quote, as in 'it''s', so a backslash
	// escapes q. The backslash itself is escaped too, or a value that ends
	// in a backslash would escape the closing quote.
	r := strings.NewReplacer(`\`, `\\`, string(q), `\`+string(q))
	return string(q) + r.Replace(s) + string(q)
}

// literal renders the text v as a WHERE literal for the field: parsed and
// without quotes for an int64, a double and a timestamp, and quoted for a
// string, a symbol and a blob. A text the field's type cannot hold, and
// an infinity or NaN for a double, fail with ErrInvalidFilter, which
// names the column and the text.
func literal(f arrow.Field, v string) (string, error) {
	// A number or a time goes into the clause without quotes, so only a
	// parsed value may go there, or a value such as `1 OR 1=1` would select
	// every row.
	cell, err := celltext.Parse(f, v)
	if err != nil {
		return "", fmt.Errorf("%w: %s %q: %w", ErrInvalidFilter, f.Name, v, err)
	}
	defer cell.Release()
	switch a := cell.(type) {
	case *array.Int64:
		return strconv.FormatInt(a.Value(0), 10), nil
	case *array.Float64:
		// FormatFloat writes an infinity and NaN as the bare words +Inf and
		// NaN, which qdbd may read as column names.
		if math.IsInf(a.Value(0), 0) || math.IsNaN(a.Value(0)) {
			return "", fmt.Errorf("%w: %s %q: not a finite number", ErrInvalidFilter, f.Name, v)
		}
		// The shortest form round-trips the float64, and qdbd accepts its
		// exponent forms, such as 1e+300.
		return strconv.FormatFloat(a.Value(0), 'g', -1, 64), nil
	case *array.Timestamp:
		// qdbd refuses a timestamp with an offset or between quotes, and it
		// accepts the text formats' layout bare. The binding types every
		// timestamp column in nanoseconds, the unit time.Unix takes.
		return time.Unix(0, int64(a.Value(0))).UTC().Format(celltext.TimestampLayout), nil
	// The binding reads a symbol column as a string, so a symbol lands here.
	case *array.String:
		return quote(a.Value(0), '\''), nil
	case *array.Binary:
		// qdbd compares a blob with a quoted literal, so the decoded bytes go
		// in as one. qdbd refuses such a literal when the bytes hold a NUL or
		// are not UTF-8.
		return quote(string(a.Value(0)), '\''), nil
	}
	// No type reaches this line, because celltext.Parse builds only the
	// five types above and refuses any other.
	return "", fmt.Errorf("%w: %s has type %s", ErrInvalidFilter, f.Name, f.Type)
}

// whereClause renders the pairs as one WHERE clause over the table's
// columns and $timestamp, joined by AND, or "" for no pairs. A pair on
// $table, a value that does not parse as its column's type, and a double
// that is not finite fail with ErrInvalidFilter.
func whereClause(byName map[string]arrow.Field, where []ColumnEquals) (string, error) {
	if len(where) == 0 {
		return "", nil
	}
	terms := make([]string, len(where))
	for i, w := range where {
		// A read covers one table, so a pair on $table would match every row
		// or none.
		if w.Column == "$table" {
			return "", fmt.Errorf("%w: $table cannot be filtered", ErrInvalidFilter)
		}
		f, ok := byName[w.Column]
		if !ok && w.Column == "$timestamp" {
			f, ok = specialFields[w.Column], true
		}
		// A column the table lacks has no type to parse by, so its value goes
		// in as a quoted string, which carries any text safely, and qdbd
		// judges the pair.
		lit := quote(w.Value, '\'')
		if ok {
			var err error
			if lit, err = literal(f, w.Value); err != nil {
				return "", err
			}
		}
		// qdbd reads names such as `a b` and `1x` only between double quotes.
		terms[i] = quote(w.Column, '"') + " = " + lit
	}
	return "WHERE " + strings.Join(terms, " AND "), nil
}

// lent turns the batches the reader owns into the lent model.Batches. The
// schema is the reader's, and it shapes the empty batch that an empty
// table yields.
func lent(owned iter.Seq2[arrow.RecordBatch, error], schema *arrow.Schema) model.Batches {
	return func(yield func(arrow.RecordBatch, error) bool) {
		// The binding hands out one owned reference per batch and wants it
		// released exactly once. Releasing after yield returns, whether the
		// receiver broke out or not, keeps that promise in one place.
		// Note: a value read from the batch aliases its buffers and is
		// garbage after the release. A receiver that keeps one copies it.
		yielded := false
		for rec, err := range owned {
			yielded = true
			more := yield(rec, err)
			if rec != nil {
				rec.Release()
			}
			if !more {
				return
			}
		}
		// The reader yields nothing for an empty table, not even a schema,
		// so the empty batch stands in and every receiver sees a batch.
		if !yielded {
			rec := model.EmptyBatch(schema)
			yield(rec, nil)
			rec.Release()
		}
	}
}

// Read reads the table through the bulk reader and hands its batches to
// the sink, one per fetch. The next batch is fetched only when yield
// returns. An error before the sink runs comes from the table, the range,
// a column, the filter or the breaker. The sink's own error is returned
// unchanged.
func (s *Session) Read(name string, o ReadOptions, sink func(model.Batches) error) error {
	// Everything that can refuse the read runs before the sink, so a caller
	// that decides a status, such as the HTTP handler, decides it before
	// the first byte.
	//
	//  1. It fetches the table's columns under the breaker, and the cluster
	//     judges whether the table exists. The columns come first, because
	//     both the schema of an empty table and the filter's clause depend
	//     on them.
	//  2. It shapes the schema under the options, which finds an unknown
	//     requested column.
	//  3. It renders the filter as a WHERE clause, which finds a value that
	//     does not parse as its column's type and a double that is not
	//     finite.
	//  4. It opens the reader under the breaker. The binding judges the
	//     range and the batch size, and qdbd judges the clause.
	//  5. It runs the sink over the lent batches.

	// 1. fetch the columns
	cols, err := s.columns(name)
	if err != nil {
		return err
	}
	// 2. shape the schema
	fields, byName := dataFields(cols)
	schema, err := schemaOf(fields, byName, o)
	if err != nil {
		return err
	}
	// 3. render the filter
	clause, err := whereClause(byName, o.Where)
	if err != nil {
		return err
	}
	// 4. open the reader
	var rd qdbapi.Reader
	err = s.gate.run(func() error {
		var err error
		rd, err = qdbapi.NewReader(s.session, o.readerOptions(name, clause))
		return err
	})
	if err != nil {
		return err
	}
	defer rd.Close()
	// 5. run the sink
	err = sink(lent(rd.Arrow(), schema))
	// The fetches run inside the sink, outside the gate, so their errors
	// come mixed with the sink's own, such as a broken pipe to the client.
	// Only an unavailable cluster counts as a failure here.
	s.gate.recordUnavailable(err)
	return err
}

// Read reads the table as the user through the bulk reader and runs the
// sink over its batches while the session is held, because every fetch
// needs the live handle. A read occupies one session of the user's pool
// for as long as the sink runs, and the budget bounds concurrent reads
// like any other call. A read is never retried, because the sink may have
// written to the caller.
func (c *Cluster) Read(ctx context.Context, u User, name string, o ReadOptions, sink func(model.Batches) error) error {
	// One call, so its duration spans every fetch and the client's
	// consumption of the stream.
	return c.ObservedCall(ctx, u, OpRead, func(s *Session) error { return s.Read(name, o, sink) })
}
