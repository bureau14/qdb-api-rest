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
	// It equals DuckDB's default vector size, so a #sql result whose
	// vectors are full passes through Rebatch without a copy. At this size
	// a table read fetches few rows at a time, which keeps the server's
	// memory low. A smaller size is refused, because a size of 1 would
	// answer one JSON element per row.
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

// Rebatch returns the rows of src as batches of n rows, in order, and
// only the last batch has fewer. The batches that join rows of several
// source batches are copied into buffers from mem. An error of src, or of
// a copy, is the last element. It panics when n is below 1.
func Rebatch(src Batches, n int, mem memory.Allocator) Batches {
	// Rebatch lays the rows of the source batches end to end and cuts them
	// every n rows, whatever the sizes of the source batches. It keeps the
	// pending rows as zero-copy slices of the source batches, so a source
	// batch stays alive only while a pending slice still needs it.
	//
	// 1. For each source batch, it slices off as many rows as the pending
	//    batch still lacks, until the source batch is used up. A full
	//    pending batch is joined and yielded at once, so only a tail shorter
	//    than n waits for the next source batch.
	// 2. After the last source batch, it yields what is pending as the
	//    short last batch.
	// 3. A source whose batches hold no rows yields one empty batch of its
	//    schema, because every receiver expects a batch and the Arrow
	//    encoder reads the schema from the first batch.

	// A batch size of 0 would yield empty batches without end, and a
	// negative one would slice backwards. Every caller passes a checked
	// size.
	if n < 1 {
		panic(fmt.Sprintf("model: batch size %d is below 1", n))
	}
	return func(yield func(arrow.RecordBatch, error) bool) {
		var (
			pending []arrow.RecordBatch
			rows    int64
			yielded bool
			schema  *arrow.Schema
		)
		// A source error leaves pending slices, and they are released here.
		defer func() {
			for _, p := range pending {
				p.Release()
			}
		}()
		// flush joins the pending rows into one batch, yields it, and
		// reports whether the receiver wants more.
		flush := func() bool {
			out, err := ConcatBatches(mem, pending[0].Schema(), pending)
			for _, p := range pending {
				p.Release()
			}
			pending, rows, yielded = pending[:0], 0, true
			if err != nil {
				yield(nil, err)
				return false
			}
			more := yield(out, nil)
			out.Release()
			return more
		}

		// 1. slice the source batches
		for rec, err := range src {
			// The pending rows are dropped, because the error ends the
			// sequence.
			if err != nil {
				yield(nil, err)
				return
			}
			schema = rec.Schema()
			for off := int64(0); off < rec.NumRows(); {
				// The rows this source batch still has, capped at what the
				// pending batch lacks.
				k := min(int64(n)-rows, rec.NumRows()-off)
				pending = append(pending, rec.NewSlice(off, off+k))
				rows, off = rows+k, off+k
				if rows == int64(n) && !flush() {
					return
				}
			}
		}

		// 2. yield the short last batch
		if rows > 0 {
			flush()
			return
		}

		// 3. answer the schema of an empty result
		// When the rows divide into whole batches, nothing is pending here
		// and every batch has already gone out.
		if yielded {
			return
		}
		// src is never empty, so its last batch gave the schema.
		e := EmptyBatch(schema)
		yield(e, nil)
		e.Release()
	}
}
