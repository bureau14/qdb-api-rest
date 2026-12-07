// The table read is pinned against the live qdbd fixture. A generated
// table, read back batch by batch, answers the rows that were written,
// whole or as a requested subset of columns. This is the package's only
// black-box test, because the table fixture imports internal/qdb, so a
// white-box test could not use it.
package qdb_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	qdbapi "github.com/bureau14/qdb-api-go/v3"
	"pgregory.net/rapid"

	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/qdb"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/cluster"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/table"
)

func init() { qdbapi.SetLogger(&qdbapi.NilLogger{}) }

// read reads the table as the user into one batch the caller owns, and
// fails when a batch exceeds o.BatchSize, which the caller sets. Each
// batch is only lent by the sequence and is released when yield
// returns, so it is retained here.
func read(t table.T, c *qdb.Cluster, u qdb.User, name string, o qdb.ReadOptions) arrow.RecordBatch {
	t.Helper()
	var batches []arrow.RecordBatch
	err := c.Read(context.Background(), u, name, o, func(seq model.Batches) error {
		for rec, err := range seq {
			if err != nil {
				return err
			}
			if rec.NumRows() > int64(o.BatchSize) {
				t.Fatalf("a batch of %d rows, at most %d requested", rec.NumRows(), o.BatchSize)
			}
			rec.Retain()
			batches = append(batches, rec)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	defer func() {
		for _, b := range batches {
			b.Release()
		}
	}()
	// An empty table is one schema-only batch, so there is always a schema.
	return table.Concat(t, batches[0].Schema(), batches)
}

// names returns the batch's column names, in order.
func names(rec arrow.RecordBatch) []string {
	out := make([]string, rec.NumCols())
	for i, f := range rec.Schema().Fields() {
		out[i] = f.Name
	}
	return out
}

// TestReadAnswersRowsWritten: a generated table read back in batches of
// a drawn size answers $table, $timestamp and every column as written.
// A drawn subset of names answers only those, in that order. A drawn
// row count of zero is the schema-only batch.
func TestReadAnswersRowsWritten(t *testing.T) {
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		rapid.Check(t, func(rt *rapid.T) {
			tbl := table.Generate(rt)
			table.CreateAs(rt, f.Cluster, f.User, tbl)
			// A batch size below the row count is what makes the read span
			// fetches.
			o := qdb.ReadOptions{BatchSize: rapid.IntRange(1, 16).Draw(rt, "batch size")}
			whole := read(rt, f.Cluster, f.User, tbl.Name, o)
			defer whole.Release()
			all := []string{"$table", "$timestamp"}
			for _, col := range tbl.Columns {
				all = append(all, col.Name)
			}
			if got := names(whole); !slices.Equal(got, all) {
				rt.Fatalf("columns %v read back, want %v", got, all)
			}
			table.Check(rt, tbl, whole)

			// The subset is read in a drawn order, and the specials are drawn
			// like any other name.
			o.Columns = rapid.Permutation(all).Draw(rt, "order")[:rapid.IntRange(1, len(all)).Draw(rt, "picked")]
			subset := read(rt, f.Cluster, f.User, tbl.Name, o)
			defer subset.Release()
			if got := names(subset); !slices.Equal(got, o.Columns) {
				rt.Fatalf("columns %v read back, want %v", got, o.Columns)
			}
			table.Check(rt, tbl, subset)
		})
	})
}

// timestamps returns the nanoseconds of a $timestamp column, in order.
func timestamps(a arrow.Array) []int64 {
	ts := a.(*array.Timestamp)
	out := make([]int64, ts.Len())
	for i := range out {
		out[i] = int64(ts.Value(i))
	}
	return out
}

// sameCell reports whether cells i and j of the column hold the same value,
// and false when either is null.
func sameCell(a arrow.Array, i, j int) bool {
	// qdbd's equality matches no null cell, so a null in another row never
	// matches the drawn row, whose filtered cells are never null.
	if a.IsNull(i) || a.IsNull(j) {
		return false
	}
	switch a := a.(type) {
	case *array.Int64:
		return a.Value(i) == a.Value(j)
	case *array.Float64:
		// Doubles compare as numbers, so -0 and 0 are the same value, and a
		// filter on either matches both in qdbd. The table fixture draws no
		// NaN and no infinity.
		return a.Value(i) == a.Value(j)
	case *array.Timestamp:
		return a.Value(i) == a.Value(j)
	case *array.String:
		return a.Value(i) == a.Value(j)
	case *array.Binary:
		return bytes.Equal(a.Value(i), a.Value(j))
	}
	// The table fixture draws only the five types above.
	panic(fmt.Sprintf("column type %s", a.DataType()))
}

// matching returns the index values of the table's rows whose cells equal
// the cells of the given row in every filtered column.
func matching(tbl table.Table, row int, where []qdb.ColumnEquals) []int64 {
	index := timestamps(tbl.Batch.Column(0))
	var out []int64
	for r := range index {
		same := true
		for _, p := range where {
			col := tbl.Batch.Column(tbl.Batch.Schema().FieldIndices(p.Column)[0])
			same = same && sameCell(col, r, row)
		}
		if same {
			out = append(out, index[r])
		}
	}
	return out
}

// TestReadFilterAnswersMatchingRows checks that a read under equality pairs
// drawn from one row of a generated table answers the rows whose cells
// equal that row's cells, and no other row.
func TestReadFilterAnswersMatchingRows(t *testing.T) {
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		rapid.Check(t, func(rt *rapid.T) {
			// The test takes the cells of one row as filter values and checks
			// the read against the rows that hold the same values.
			//
			// 1. It draws a table with rows and one of its rows, then a
			//    non-empty subset of the cells of that row that a filter can
			//    name. A row without such a cell has no pair to draw, so the
			//    case is skipped.
			// 2. It creates the table and reads it under the pairs. Reading
			//    only $timestamp also shows that a filter column need not be
			//    read. A batch size below the row count makes the filtered
			//    read span several fetches.
			// 3. It compares the timestamps read with those of the rows whose
			//    cells equal the drawn row's cells by value.

			// 1. draw the table and the pairs
			tbl := table.GenerateRows(rt, table.GenerateSchema(rt), rapid.IntRange(1, 40).Draw(rt, "rows"))
			row := rapid.IntRange(0, tbl.Rows()-1).Draw(rt, "row")
			var cells []qdb.ColumnEquals
			for _, c := range tbl.Columns {
				// Temporary: qdbd parses some double literals one ulp off
				// (sc-20368), so a pair on a double column can miss its own row.
				// The draw takes double columns again once sc-20368 is fixed.
				if c.Type == qdbapi.TsColumnDouble {
					continue
				}
				if v, ok := table.CellText(tbl, c.Name, row); ok {
					cells = append(cells, qdb.ColumnEquals{Column: c.Name, Value: v})
				}
			}
			if len(cells) == 0 {
				rt.Skip("the row has no cell a filter can name")
			}
			where := rapid.Permutation(cells).Draw(rt, "order")[:rapid.IntRange(1, len(cells)).Draw(rt, "pairs")]

			// 2. read under the filter
			table.CreateAs(rt, f.Cluster, f.User, tbl)
			start, end := tbl.Range()
			o := qdb.ReadOptions{
				Columns:   []string{"$timestamp"},
				Start:     start,
				End:       end,
				Where:     where,
				BatchSize: rapid.IntRange(1, 16).Draw(rt, "batch size"),
			}
			got := read(rt, f.Cluster, f.User, tbl.Name, o)
			defer got.Release()

			// 3. compare the timestamps
			if want := matching(tbl, row, where); !slices.Equal(timestamps(got.Column(0)), want) {
				rt.Fatalf("rows at %v read under %v, want %v", timestamps(got.Column(0)), where, want)
			}
		})
	})
}

// strCol is the name of the string column of the literal table. qdbd reads
// a name with a space or a double quote only between double quotes, with a
// backslash before each double quote inside the name. A filter on this
// column shows that the read quotes and escapes the name.
const strCol = `s "q"`

// TestReadFilterRendersLiterals checks that a string value with a single
// quote, a backslash, a double quote or SQL text matches its own row
// alone, and that a timestamp written with an offset matches its row.
func TestReadFilterRendersLiterals(t *testing.T) {
	// Each row's string and timestamp differ from every other row's, so a
	// filter on either answers one row.
	strs := []string{`it's`, `back\slash`, `trail\`, `dq"x`, `x' OR 'a'='a`, `plain`}
	times := make([]time.Time, len(strs))
	for i := range times {
		// A fraction of a second shows that the rendered literal keeps the
		// time below the second.
		times[i] = time.Date(2021, 1, 1+i, 0, 0, 0, 500_000_000, time.UTC)
	}
	last := len(strs) - 1
	// The last row's time is written here in UTC+2. qdbd refuses an offset,
	// so the read must render the time in UTC.
	offset := times[last].In(time.FixedZone("", 2*3600)).Format(time.RFC3339Nano)
	cases := []struct {
		name string
		pair qdb.ColumnEquals
		row  int
	}{
		{"single quote", qdb.ColumnEquals{Column: strCol, Value: strs[0]}, 0},
		{"backslash", qdb.ColumnEquals{Column: strCol, Value: strs[1]}, 1},
		// Unescaped, the backslash would escape the closing quote.
		{"trailing backslash", qdb.ColumnEquals{Column: strCol, Value: strs[2]}, 2},
		{"double quote", qdb.ColumnEquals{Column: strCol, Value: strs[3]}, 3},
		// Unescaped, this value would close the literal and select every row.
		{"quote injection", qdb.ColumnEquals{Column: strCol, Value: strs[4]}, 4},
		{"timestamp with offset", qdb.ColumnEquals{Column: "t", Value: offset}, last},
		// literalTable puts row 2's index at 2020-01-01T00:00:02Z.
		{"$timestamp", qdb.ColumnEquals{Column: "$timestamp", Value: "2020-01-01T00:00:02Z"}, 2},
	}
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		tbl := literalTable(t, strs, times)
		table.CreateAs(t, f.Cluster, f.User, tbl)
		start, end := tbl.Range()
		index := timestamps(tbl.Batch.Column(0))
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				// The read helper checks each batch against the batch size, and
				// the one row a case answers fits the default.
				o := qdb.ReadOptions{Columns: []string{"$timestamp"}, Start: start, End: end, Where: []qdb.ColumnEquals{c.pair}, BatchSize: model.BatchSize}
				got := read(t, f.Cluster, f.User, tbl.Name, o)
				defer got.Release()
				if ts := timestamps(got.Column(0)); !slices.Equal(ts, index[c.row:c.row+1]) {
					t.Fatalf("rows at %v read, want the row at %d", ts, index[c.row])
				}
			})
		}
	})
}

// literalTable builds a table with the string column strCol and a
// timestamp column t, one row per pair of values, a second apart. The
// batch is released on the test's cleanup.
func literalTable(t *testing.T, strs []string, times []time.Time) table.Table {
	t.Helper()
	tbl := table.Table{
		Name:    "qdbtest_filter_literals",
		Columns: []table.Column{{Name: strCol, Type: qdbapi.TsColumnString}, {Name: "t", Type: qdbapi.TsColumnTimestamp}},
	}
	tsType := qdbapi.TsColumnTimestamp.ArrowType().(*arrow.TimestampType)
	index := array.NewTimestampBuilder(memory.DefaultAllocator, tsType)
	defer index.Release()
	s := array.NewStringBuilder(memory.DefaultAllocator)
	defer s.Release()
	ts := array.NewTimestampBuilder(memory.DefaultAllocator, tsType)
	defer ts.Release()
	for i := range strs {
		index.Append(arrow.Timestamp(time.Date(2020, 1, 1, 0, 0, i, 0, time.UTC).UnixNano()))
		s.Append(strs[i])
		ts.Append(arrow.Timestamp(times[i].UnixNano()))
	}
	cols := []arrow.Array{index.NewArray(), s.NewArray(), ts.NewArray()}
	tbl.Batch = array.NewRecordBatch(table.Schema(tbl), cols, int64(len(strs)))
	for _, c := range cols {
		c.Release()
	}
	t.Cleanup(tbl.Batch.Release)
	return tbl
}
