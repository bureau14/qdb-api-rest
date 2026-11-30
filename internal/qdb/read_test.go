// The table read is pinned against the live qdbd fixture. A generated
// table, read back batch by batch, answers the rows that were written,
// whole or as a requested subset of columns. This is the package's only
// black-box test, because the table fixture imports internal/qdb, so a
// white-box test could not use it.
package qdb_test

import (
	"context"
	"slices"
	"testing"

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

// concat joins the batches column by column into one batch the caller
// owns.
func concat(t *rapid.T, schema *arrow.Schema, batches []arrow.RecordBatch) arrow.RecordBatch {
	t.Helper()
	cols := make([]arrow.Array, schema.NumFields())
	rows := int64(0)
	for i := range cols {
		parts := make([]arrow.Array, len(batches))
		for j, b := range batches {
			parts[j] = b.Column(i)
		}
		var err error
		if cols[i], err = array.Concatenate(parts, memory.DefaultAllocator); err != nil {
			t.Fatalf("concatenate column %d: %v", i, err)
		}
		defer cols[i].Release()
	}
	for _, b := range batches {
		rows += b.NumRows()
	}
	return array.NewRecordBatch(schema, cols, rows)
}

// read reads the table as the user into one batch the caller owns, and
// fails when a batch exceeds o.BatchSize, which the caller sets. Each
// batch is only lent by the sequence and is released when yield
// returns, so it is retained here.
func read(t *rapid.T, c *qdb.Cluster, u qdb.User, name string, o qdb.ReadOptions) arrow.RecordBatch {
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
	return concat(t, batches[0].Schema(), batches)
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
