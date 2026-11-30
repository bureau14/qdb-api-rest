// Package model is the server's neutral representation of table data.
// It holds the types, built on Arrow, that the layers hand each other
// and that none of them owns. The encoders and decoders encode and
// decode it, and the cluster binding fills and pushes it. The package
// does no I/O and knows no wire format and no C API.
package model

import (
	"fmt"
	"iter"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// TableBatch is one table's rows: $timestamp first, then the data columns
// the body carried, in the body's order. The receiver owns the batch and
// releases it once.
type TableBatch struct {
	Table string
	Batch arrow.RecordBatch
}

// SchemaOf returns the schema the bulk reader answers for a whole table:
// $table, $timestamp, then the data columns, in the reader's Arrow types.
// For a table the cluster does not know, it returns the cluster's error
// as is.
type SchemaOf func(table string) (*arrow.Schema, error)

// Batches is a result as the receiver sees it: a sequence of record
// batches, each lent until yield returns and released by the sequence,
// so the receiver releases none. An error element carries a nil batch
// and is the last. The sequence is never empty.
type Batches = iter.Seq2[arrow.RecordBatch, error]

const (
	// BatchSize is the rows per record batch of a result when the client
	// names no batch size, and the smallest batch size a client may name.
	// It equals DuckDB's default vector size, the largest batch a #sql
	// result has whatever the client names. At this size a table read
	// fetches few rows at a time, which keeps the server's memory low. A
	// smaller size is refused, because a size of 1 would answer one JSON
	// element per row.
	BatchSize = 2048

	// MaxBatchSize is the largest batch size a client may name. The value
	// is an arbitrary pick, not a measurement.
	MaxBatchSize = 65536
)

// EmptyBatch returns a batch with the given schema and no rows. A reader
// that would yield no batch yields this one instead, so every receiver
// sees the schema.
// The caller owns the batch and releases it once.
func EmptyBatch(schema *arrow.Schema) arrow.RecordBatch {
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

// ConcatBatches returns one batch with the rows of the batches in order,
// under the schema they share, with the copies allocated from mem. No
// batches give an empty batch of the schema, one batch comes back
// retained, and more batches are copied into new buffers. The caller
// releases the result. The error names the column that failed to join.
func ConcatBatches(mem memory.Allocator, schema *arrow.Schema, recs []arrow.RecordBatch) (arrow.RecordBatch, error) {
	// array.Concatenate needs at least one array, and a receiver still
	// needs the schema.
	if len(recs) == 0 {
		return EmptyBatch(schema), nil
	}
	if len(recs) == 1 {
		recs[0].Retain()
		return recs[0], nil
	}
	cols := make([]arrow.Array, 0, schema.NumFields())
	// The new batch retains its columns, so releasing them here leaves the
	// batch as their only owner. On an error, the release frees the columns
	// joined so far.
	defer func() {
		for _, c := range cols {
			c.Release()
		}
	}()
	// array.Concatenate joins arrays, so each column is joined across the
	// batches on its own.
	for i := range schema.NumFields() {
		parts := make([]arrow.Array, len(recs))
		for j, r := range recs {
			parts[j] = r.Column(i)
		}
		col, err := array.Concatenate(parts, mem)
		if err != nil {
			return nil, fmt.Errorf("concatenate column %s: %w", schema.Field(i).Name, err)
		}
		cols = append(cols, col)
	}
	rows := int64(0)
	for _, r := range recs {
		rows += r.NumRows()
	}
	return array.NewRecordBatch(schema, cols, rows), nil
}

// Rebatch returns the batches of src, in order, with none above n rows. A
// batch of at most n rows passes through as it is, and a larger one is cut
// into zero-copy slices of n rows, the last one shorter. No row is copied.
// It panics when n is below 1.
func Rebatch(src Batches, n int) Batches {
	// A batch size of 0 would cut empty slices without end, and a negative
	// one would slice backwards. Every caller passes a checked size.
	if n < 1 {
		panic(fmt.Sprintf("model: batch size %d is below 1", n))
	}
	return func(yield func(arrow.RecordBatch, error) bool) {
		for rec, err := range src {
			// An error and a batch that fits pass through, and a batch of no
			// rows keeps the schema in front of every receiver.
			if err != nil || rec.NumRows() <= int64(n) {
				if !yield(rec, err) {
					return
				}
				continue
			}
			for off := int64(0); off < rec.NumRows(); off += int64(n) {
				// The slice is lent like the source batch, so it is released
				// after yield returns.
				s := rec.NewSlice(off, min(off+int64(n), rec.NumRows()))
				more := yield(s, nil)
				s.Release()
				if !more {
					return
				}
			}
		}
	}
}
