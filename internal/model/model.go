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
	// The value is DuckDB's default vector size, the batch a #sql result
	// arrives in, and a table read holds one fetch of this many rows,
	// which keeps the server's memory low.
	BatchSize = 2048

	// MaxBatchSize is the largest batch size a client may name. The value
	// was not measured.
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
	// The batch retains its columns, so this release leaves it the last
	// reference, and on an error it frees the columns already joined.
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
