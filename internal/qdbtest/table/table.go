// Package table is the generated table fixture, in building blocks that
// stack. GenerateSchema draws a table without rows. Generate draws a table
// with rows, held as a record batch in the reader's types. GenerateLike
// draws another table of the same columns. RemoveOnCleanup removes
// whatever a table leaves behind. Create creates the table, pushes its
// batch through the Arrow writer and removes it on the test's cleanup.
// Check and CheckColumn compare what a read answers with the batch
// written, by array equality. WithTable and Body build the batch an
// ingest body carries, for a test that pushes through its own door (an
// HTTP route). The blocks are functions of the test's rapid.T and take no
// options, because the consumers differ only in bounds, and one set
// serves all. The rules are in internal/AGENTS.md, Tests.
package table

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	qdbapi "github.com/bureau14/qdb-api-go/v3"
	"pgregory.net/rapid"

	"github.com/bureau14/qdb-api-rest/internal/celltext"
	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/qdb"
)

// T is the slice of testing.TB the fixture needs, so *testing.T and
// *rapid.T both fit.
type T interface {
	Helper()
	Fatalf(string, ...any)
	Errorf(string, ...any)
	Cleanup(func())
}

// Column is one column of a table's schema: its name, its QuasarDB
// column type and, for a symbol, its symtable.
type Column struct {
	Name     string
	Type     qdbapi.TsColumnType
	Symtable string // symbol columns only
}

// Table is a generated table: its name, its schema and its rows as one
// record batch, $timestamp first and then the columns in order, each in
// the Arrow type that the binding's ArrowType gives for its column type. A
// nil Batch is a table of no rows. The fixture releases the batch on
// the test's cleanup, and a test never releases it.
type Table struct {
	Name    string
	Columns []Column
	Batch   arrow.RecordBatch
}

// columnTypes is what a column's type is drawn from.
var columnTypes = []qdbapi.TsColumnType{
	qdbapi.TsColumnInt64,
	qdbapi.TsColumnDouble,
	qdbapi.TsColumnString,
	qdbapi.TsColumnSymbol,
	qdbapi.TsColumnBlob,
	qdbapi.TsColumnTimestamp,
}

// indexStart is the first index value, and every index begins here.
var indexStart = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// drawSymbol draws a symbol value, which is a symtable entry, in which
// the server rejects arbitrary bytes. The value is never empty, because
// the server stores the empty string as null.
func drawSymbol(rt *rapid.T) string {
	return rapid.StringMatching(`[a-zA-Z0-9]{1,16}`).Draw(rt, "symbol")
}

// drawString draws a string value from the characters the text wires
// must quote or escape (a space, a comma, a quote, <&>, an LF, a NUL)
// among plain ones. The value is never empty, because the server stores
// the empty string as null.
func drawString(rt *rapid.T) string {
	return rapid.StringMatching(`[a-zA-Z0-9 ,"<&>\n\x00]{1,16}`).Draw(rt, "string")
}

// drawTime draws a timestamp value in the range the result set accepts.
func drawTime(rt *rapid.T) time.Time {
	max := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	return time.Unix(0, rapid.Int64Range(0, max).Draw(rt, "nanos")).UTC()
}

// appendValue draws one value of the column type into the builder. The
// server reads a stored MinInt64 or NaN as null and a zero-length string
// or blob as null. None of them is drawn, because a value read back must
// be the value written.
func appendValue(rt *rapid.T, kind qdbapi.TsColumnType, b array.Builder) {
	switch b := b.(type) {
	case *array.Int64Builder:
		// MinInt64 is the server's null for int64.
		b.Append(rapid.Int64Range(math.MinInt64+1, math.MaxInt64).Draw(rt, "int64"))
	case *array.Float64Builder:
		// rapid.Float64 draws neither NaN, the server's null, nor an infinity.
		b.Append(rapid.Float64().Draw(rt, "double"))
	case *array.StringBuilder:
		if kind == qdbapi.TsColumnSymbol {
			b.Append(drawSymbol(rt))
		} else {
			b.Append(drawString(rt))
		}
	case *array.BinaryBuilder:
		b.Append(rapid.SliceOfN(rapid.Byte(), 1, 64).Draw(rt, "blob"))
	case *array.TimestampBuilder:
		b.Append(arrow.Timestamp(drawTime(rt).UnixNano()))
	default:
		panic(fmt.Sprintf("column type %v", kind))
	}
}

// generateArray draws n cells of the column type, each null with a
// probability of nullPct percent.
func generateArray(rt *rapid.T, kind qdbapi.TsColumnType, n, nullPct int) arrow.Array {
	b := array.NewBuilder(memory.DefaultAllocator, kind.ArrowType())
	defer b.Release()
	for range n {
		if rapid.IntRange(0, 99).Draw(rt, "null") < nullPct {
			b.AppendNull()
			continue
		}
		appendValue(rt, kind, b)
	}
	return b.NewArray()
}

// generateIndex draws a strictly ascending $timestamp column of n rows,
// with a drawn step from a fixed start, so no two rows collide.
func generateIndex(rt *rapid.T, n int) arrow.Array {
	step := time.Duration(rapid.Int64Range(1, int64(time.Hour)).Draw(rt, "index step"))
	b := array.NewTimestampBuilder(memory.DefaultAllocator, qdbapi.TsColumnTimestamp.ArrowType().(*arrow.TimestampType))
	defer b.Release()
	for i := range n {
		b.Append(arrow.Timestamp(indexStart.Add(time.Duration(i) * step).UnixNano()))
	}
	return b.NewArray()
}

// Schema returns the schema of the table's batch: $timestamp, non-nullable,
// then the columns in order, nullable, in the binding's Arrow types.
func Schema(tbl Table) *arrow.Schema {
	fields := make([]arrow.Field, 0, len(tbl.Columns)+1)
	fields = append(fields, arrow.Field{Name: "$timestamp", Type: qdbapi.TsColumnTimestamp.ArrowType()})
	for _, c := range tbl.Columns {
		fields = append(fields, arrow.Field{Name: c.Name, Type: c.Type.ArrowType(), Nullable: true})
	}
	return arrow.NewSchema(fields, nil)
}

// SchemaWithMeta returns the schema the Flight catalog answers for the
// table under include_schema. It has Schema's fields, and a symbol
// column's field carries qdb.MetaSymtable. The schema carries the shard
// size and the TTL as qdb.MetaShardSize and qdb.MetaTTL, in milliseconds.
// The fixture states the shape by construction, so a test compares
// against it rather than against the server's own builder.
func SchemaWithMeta(tbl Table, shard, ttl time.Duration) *arrow.Schema {
	// The implicit index first, non-nullable, as Schema places it.
	fields := make([]arrow.Field, 0, len(tbl.Columns)+1)
	fields = append(fields, arrow.Field{Name: "$timestamp", Type: qdbapi.TsColumnTimestamp.ArrowType()})
	for _, c := range tbl.Columns {
		// Each column nullable in the binding's Arrow type, as Schema
		// builds it. A symbol column names its symtable in the field's
		// metadata, because the Arrow type alone reads as a string.
		f := arrow.Field{Name: c.Name, Type: c.Type.ArrowType(), Nullable: true}
		if c.Type == qdbapi.TsColumnSymbol {
			f.Metadata = arrow.NewMetadata([]string{qdb.MetaSymtable}, []string{c.Symtable})
		}
		fields = append(fields, f)
	}
	// Both durations as an integer count of milliseconds, the C API's
	// unit, with a zero ttl meaning disabled.
	ms := func(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }
	meta := arrow.NewMetadata([]string{qdb.MetaShardSize, qdb.MetaTTL}, []string{ms(shard), ms(ttl)})
	return arrow.NewSchema(fields, &meta)
}

// GenerateRows draws the given number of rows into the table's batch. One
// drawn null density applies to the whole table, so runs range from no
// nulls to all-null columns. The batch is released on the test's cleanup.
func GenerateRows(rt *rapid.T, tbl Table, rows int) Table {
	nullPct := rapid.IntRange(0, 100).Draw(rt, "null pct")
	cols := make([]arrow.Array, 0, len(tbl.Columns)+1)
	cols = append(cols, generateIndex(rt, rows))
	for _, c := range tbl.Columns {
		cols = append(cols, generateArray(rt, c.Type, rows, nullPct))
	}
	tbl.Batch = array.NewRecordBatch(Schema(tbl), cols, int64(rows))
	for _, c := range cols {
		c.Release()
	}
	rt.Cleanup(tbl.Batch.Release)
	return tbl
}

// generateRows draws a row count of 0 to 40, then the rows through
// GenerateRows.
func generateRows(rt *rapid.T, tbl Table) Table {
	return GenerateRows(rt, tbl, rapid.IntRange(0, 40).Draw(rt, "rows"))
}

// generateColumn draws column i of the named table without cells: its name,
// its type and, for a symbol, a symtable named after both.
func generateColumn(rt *rapid.T, table string, i int) Column {
	c := Column{Name: fmt.Sprintf("c%d", i), Type: rapid.SampledFrom(columnTypes).Draw(rt, "type")}
	if c.Type == qdbapi.TsColumnSymbol {
		c.Symtable = table + "_" + c.Name
	}
	return c
}

// GenerateSchema draws a table without rows: a name and one to five
// columns of independently drawn types.
func GenerateSchema(rt *rapid.T) Table {
	name := "qdbtest_" + rapid.StringMatching(`[a-z]{16}`).Draw(rt, "table")
	cols := make([]Column, rapid.IntRange(1, 5).Draw(rt, "columns"))
	for i := range cols {
		cols[i] = generateColumn(rt, name, i)
	}
	return Table{Name: name, Columns: cols}
}

// Generate draws a table: a schema and its rows.
func Generate(rt *rapid.T) Table {
	return generateRows(rt, GenerateSchema(rt))
}

// GenerateLike draws a table of the given table's columns under a fresh
// name, with its own rows. The columns keep the same names and types, and a
// symbol column's symtable is named after the new table, so several tables
// share one column list.
func GenerateLike(rt *rapid.T, tbl Table) Table {
	like := Table{Name: "qdbtest_" + rapid.StringMatching(`[a-z]{16}`).Draw(rt, "table")}
	for _, c := range tbl.Columns {
		c.Symtable = ""
		if c.Type == qdbapi.TsColumnSymbol {
			c.Symtable = like.Name + "_" + c.Name
		}
		like.Columns = append(like.Columns, c)
	}
	return generateRows(rt, like)
}

// Select returns the query that answers the table's rows as written:
// $timestamp first, then the columns in order, rows ascending by
// $timestamp. A bare SELECT * would also answer the $table column.
func (tbl Table) Select() string {
	names := make([]string, 0, len(tbl.Columns)+1)
	names = append(names, "$timestamp")
	for _, c := range tbl.Columns {
		names = append(names, c.Name)
	}
	return "SELECT " + strings.Join(names, ", ") + " FROM " + tbl.Name
}

// SelectSQL is Select as DuckDB SQL over the cluster attached as qdb,
// with every name quoted. The scan answers no $table column, and ORDER BY
// fixes the row order, because the generated $timestamp values strictly
// increase.
func (tbl Table) SelectSQL() string {
	names := make([]string, 0, len(tbl.Columns)+1)
	names = append(names, quoteSQL("$timestamp"))
	for _, c := range tbl.Columns {
		names = append(names, quoteSQL(c.Name))
	}
	return "SELECT " + strings.Join(names, ", ") + " FROM qdb." + quoteSQL(tbl.Name) +
		" ORDER BY " + quoteSQL("$timestamp")
}

// quoteSQL renders name as a SQL identifier.
func quoteSQL(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// Rows returns the table's row count, which is zero for a nil batch.
func (tbl Table) Rows() int {
	if tbl.Batch == nil {
		return 0
	}
	return int(tbl.Batch.NumRows())
}

// Range returns the half-open span of the table's index as the reader
// takes a range, from the first $timestamp to the last plus one
// nanosecond. A table with no rows, whether its batch is nil or empty,
// answers the one-nanosecond span at indexStart, so a read of it is
// bounded too.
func (tbl Table) Range() (start, end time.Time) {
	// No rows were written, so there is no span to read. The
	// one-nanosecond span keeps the read bounded without inventing rows.
	if tbl.Rows() == 0 {
		return indexStart, indexStart.Add(time.Nanosecond)
	}
	// The index is strictly ascending, so its first and last values are
	// the span.
	index := tbl.Batch.Column(0).(*array.Timestamp)
	start = index.Value(0).ToTime(arrow.Nanosecond)
	last := index.Value(index.Len() - 1).ToTime(arrow.Nanosecond)
	// Plus one nanosecond, because the binding's range is half-open.
	return start, last.Add(time.Nanosecond)
}

// CellText returns the cell of the column in the row as the text formats
// write it, for use as a filter value, and false for a null cell or a
// cell that qdbd cannot compare.
func CellText(tbl Table, column string, row int) (string, bool) {
	a := tbl.Batch.Column(tbl.Batch.Schema().FieldIndices(column)[0])
	if a.IsNull(row) {
		return "", false
	}
	// qdbd refuses a literal that holds a NUL or bytes that are not UTF-8,
	// and the draw puts NULs in strings and any byte in blobs.
	comparable := func(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }
	switch a := a.(type) {
	case *array.Int64:
		return strconv.FormatInt(a.Value(row), 10), true
	case *array.Float64:
		// The shortest form that round-trips the float64, as the server
		// renders a double.
		return strconv.FormatFloat(a.Value(row), 'g', -1, 64), true
	case *array.Timestamp:
		// RFC 3339 in UTC with nine fractional digits, which holds the stored
		// nanoseconds exactly.
		return time.Unix(0, int64(a.Value(row))).UTC().Format(celltext.TimestampLayout), true
	case *array.String:
		return a.Value(row), comparable(a.Value(row))
	case *array.Binary:
		// A filter takes a blob as standard base64, as the text formats
		// write it, and the server compares the decoded bytes as text.
		return base64.StdEncoding.EncodeToString(a.Value(row)), comparable(string(a.Value(row)))
	}
	panic(fmt.Sprintf("column %s has type %s, which the fixture does not draw", column, a.DataType()))
}

// batchOf returns the table's batch, retained, or an empty batch of its
// schema when the table has none. The caller releases it.
func batchOf(tbl Table) arrow.RecordBatch {
	if tbl.Batch != nil {
		tbl.Batch.Retain()
		return tbl.Batch
	}
	schema := Schema(tbl)
	cols := make([]arrow.Array, schema.NumFields())
	for i, f := range schema.Fields() {
		cols[i] = array.MakeArrayOfNull(memory.DefaultAllocator, f.Type, 0)
	}
	rec := array.NewRecordBatch(schema, cols, 0)
	for _, c := range cols {
		c.Release()
	}
	return rec
}

// tableColumn builds a $table column of n rows, each holding the table's
// name.
func tableColumn(tbl Table, n int) arrow.Array {
	b := array.NewStringBuilder(memory.DefaultAllocator)
	defer b.Release()
	for range n {
		b.Append(tbl.Name)
	}
	return b.NewArray()
}

// expected returns the column that a read of the table answers for the
// name, and the caller releases it. For $table it is the table name in
// every row, and for any other name it is the batch's column of that
// name. It returns false when the table has no such column.
func expected(tbl Table, name string) (arrow.Array, bool) {
	if name == "$table" {
		return tableColumn(tbl, tbl.Rows()), true
	}
	rec := batchOf(tbl)
	defer rec.Release()
	idx := rec.Schema().FieldIndices(name)
	if idx == nil {
		return nil, false
	}
	col := rec.Column(idx[0])
	col.Retain()
	return col, true
}

// CheckColumn compares one column read back under name with the column
// written: the type, every validity bit, every value. Null slots are
// compared by validity only. Array equality ignores a field's
// nullability and metadata (the reader adds max_width to string and
// blob fields), so a query result and a bulk read check alike.
func CheckColumn(t T, tbl Table, name string, got arrow.Array) {
	t.Helper()
	want, ok := expected(tbl, name)
	if !ok {
		t.Fatalf("column %q read back, never written", name)
	}
	defer want.Release()
	if !array.Equal(want, got) {
		t.Fatalf("%s: read back\n%v\nwritten\n%v", name, got, want)
	}
}

// Check compares a record batch read back with the table, column by column
// by name, so a read that answers $table, $timestamp and the columns and
// one that answers a requested subset are checked alike.
func Check(t T, tbl Table, rec arrow.RecordBatch) {
	t.Helper()
	for i, f := range rec.Schema().Fields() {
		CheckColumn(t, tbl, f.Name, rec.Column(i))
	}
}

// WithTable returns the table's batch as an ingest body carries it, with a
// $table column of the name in front. The fixture releases it on the
// test's cleanup.
func WithTable(t T, tbl Table) arrow.RecordBatch {
	t.Helper()
	rec := batchOf(tbl)
	defer rec.Release()
	table := tableColumn(tbl, tbl.Rows())
	defer table.Release()
	fields := append([]arrow.Field{{Name: "$table", Type: qdbapi.TsColumnString.ArrowType()}}, rec.Schema().Fields()...)
	cols := append([]arrow.Array{table}, rec.Columns()...)
	out := array.NewRecordBatch(arrow.NewSchema(fields, nil), cols, rec.NumRows())
	t.Cleanup(out.Release)
	return out
}

// Concat returns one batch with the rows of the batches in order, under
// the schema they share, so a test compares a result however the server
// cut it. No batches give an empty batch of the schema, and one batch
// comes back retained. The caller releases the result, and a failed join
// fails the test.
func Concat(t T, schema *arrow.Schema, recs []arrow.RecordBatch) arrow.RecordBatch {
	t.Helper()
	// array.Concatenate needs at least one array, and a receiver still
	// needs the schema.
	if len(recs) == 0 {
		return model.EmptyBatch(schema)
	}
	if len(recs) == 1 {
		recs[0].Retain()
		return recs[0]
	}
	cols := make([]arrow.Array, schema.NumFields())
	// array.Concatenate joins arrays, so each column is joined across the
	// batches on its own.
	for i := range cols {
		parts := make([]arrow.Array, len(recs))
		for j, r := range recs {
			parts[j] = r.Column(i)
		}
		var err error
		if cols[i], err = array.Concatenate(parts, memory.DefaultAllocator); err != nil {
			t.Fatalf("concatenate column %s: %v", schema.Field(i).Name, err)
		}
		// The new batch retains its columns, so it is their only owner once
		// this release runs.
		defer cols[i].Release()
	}
	rows := int64(0)
	for _, r := range recs {
		rows += r.NumRows()
	}
	return array.NewRecordBatch(schema, cols, rows)
}

// Body returns the rows of the tables as one batch, with $table on each
// row, in the shape an ingest body carries. A test runs a format's encoder
// over it once to get a body of that format, with no header to strip and
// no lines to join. Body takes at least one table, and the tables must
// share a column list. The fixture releases the batch on the test's
// cleanup.
func Body(t T, tables ...Table) arrow.RecordBatch {
	t.Helper()
	parts := make([]arrow.RecordBatch, len(tables))
	for i, tbl := range tables {
		parts[i] = WithTable(t, tbl)
	}
	// The batches share the first one's schema, because one body is one
	// column list.
	out := Concat(t, parts[0].Schema(), parts)
	t.Cleanup(out.Release)
	return out
}

// columnInfos converts the table's columns for the create call.
func columnInfos(tbl Table) []qdbapi.TsColumnInfo {
	infos := make([]qdbapi.TsColumnInfo, len(tbl.Columns))
	for i, c := range tbl.Columns {
		if c.Type == qdbapi.TsColumnSymbol {
			infos[i] = qdbapi.NewSymbolColumnInfo(c.Name, c.Symtable)
		} else {
			infos[i] = qdbapi.NewTsColumnInfo(c.Name, c.Type)
		}
	}
	return infos
}

// entries lists every entry the table can leave behind: the table and its
// symtables. A symtable exists only once a symbol value has been pushed
// into it, so removing one that was never filled answers alias-not-found,
// which is the state the cleanup wants.
func entries(tbl Table) []string {
	names := []string{tbl.Name}
	for _, c := range tbl.Columns {
		if c.Symtable != "" {
			names = append(names, c.Symtable)
		}
	}
	return names
}

// call runs f as the user.
func call(c *qdb.Cluster, u qdb.User, f func(*qdb.Session) error) error {
	return c.Call(context.Background(), u, f)
}

// RemoveOnCleanup removes the table and its symtables on the test's
// cleanup, however the table came to exist, tolerating what is already
// gone. A failed removal is reported and never fatal, so a leak is visible.
func RemoveOnCleanup(t T, c *qdb.Cluster, tbl Table) {
	RemoveOnCleanupAs(t, c, qdb.User{}, tbl)
}

// RemoveOnCleanupAs is RemoveOnCleanup as the given user, for a cluster
// that refuses the anonymous user.
func RemoveOnCleanupAs(t T, c *qdb.Cluster, u qdb.User, tbl Table) {
	t.Cleanup(func() {
		for _, name := range entries(tbl) {
			err := call(c, u, func(s *qdb.Session) error { return s.RemoveTable(name) })
			if err != nil && !errors.Is(err, qdbapi.ErrAliasNotFound) {
				t.Errorf("remove %s: %v", name, err)
			}
		}
	})
}

// RemoveTagOnCleanupAs removes the tag's entry on the test's cleanup as
// the user, tolerating a tag that is already gone. A failed removal is
// reported and never fatal, so a leak is visible.
func RemoveTagOnCleanupAs(t T, c *qdb.Cluster, u qdb.User, tag string) {
	t.Cleanup(func() {
		// A tag entry outlives its carriers, so neither a detach nor the
		// table's removal removes it. RemoveTable removes an entry of any
		// type, as it removes a symtable.
		err := call(c, u, func(s *qdb.Session) error { return s.RemoveTable(tag) })
		if err != nil && !errors.Is(err, qdbapi.ErrAliasNotFound) {
			t.Errorf("remove tag %s: %v", tag, err)
		}
	})
}

// Create creates the table in the cluster, pushes its batch through the
// Arrow writer, and removes it on the test's cleanup. The cleanup is
// registered as soon as the table exists, so a failed push leaves nothing
// behind.
func Create(t T, c *qdb.Cluster, tbl Table) {
	t.Helper()
	CreateAs(t, c, qdb.User{}, tbl)
}

// CreateAs is Create as the given user, for a cluster that refuses the
// anonymous user.
func CreateAs(t T, c *qdb.Cluster, u qdb.User, tbl Table) {
	t.Helper()
	// The table exists before anything can fail, and its removal is
	// registered before anything is pushed:
	//
	//  1. create the table;
	//  2. register the removal, so a failed push leaves nothing behind;
	//  3. with no rows, return, so no session is leased for a push the
	//     writer would skip anyway;
	//  4. stage the batch in one fast-push writer and push through one
	//     session.

	// 1. create
	err := call(c, u, func(s *qdb.Session) error {
		return s.CreateTable(tbl.Name, 24*time.Hour, columnInfos(tbl)...)
	})
	if err != nil {
		t.Fatalf("create %s: %v", tbl.Name, err)
	}

	// 2. the removal, before any push
	RemoveOnCleanupAs(t, c, u, tbl)

	// 3. nothing to push. The writer skips a table of no rows, so no
	// session is leased for it
	if tbl.Rows() == 0 {
		return
	}

	// 4. one writer, one push
	w := qdbapi.NewArrowWriter(qdbapi.NewWriterOptions().WithFastPush())
	if err := w.SetTable(tbl.Name, tbl.Batch); err != nil {
		t.Fatalf("writer for %s: %v", tbl.Name, err)
	}
	if err := call(c, u, func(s *qdb.Session) error { return s.PushArrow(&w) }); err != nil {
		t.Fatalf("push %s: %v", tbl.Name, err)
	}
}
