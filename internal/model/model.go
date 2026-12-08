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
	"github.com/apache/arrow-go/v18/arrow/util"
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

// Weigh returns the weight of one row of a batch, the row counted from the
// batch's first row. Rebatch keeps the total weight of each batch it
// yields within its bound, except a batch of one row that alone weighs
// more.
type Weigh func(rec arrow.RecordBatch, row int) int64

// WeighOne weighs every row 1, so Rebatch cuts by row count.
func WeighOne(arrow.RecordBatch, int) int64 {
	return 1
}

// offsetBytes returns the width of one offset in a string, binary or list
// layout, and 0 for a fixed-size list, which has no offsets.
func offsetBytes(dt arrow.DataType) int64 {
	switch dt.ID() {
	case arrow.LARGE_STRING, arrow.LARGE_BINARY, arrow.LARGE_LIST:
		return 8
	case arrow.FIXED_SIZE_LIST:
		return 0
	default:
		return 4
	}
}

// validityBits returns the validity bits the IPC writer sends for n rows
// of arr. The writer sends a bitmap only for an array with nulls, and
// never for a null or a union array, whose layouts have none. A slice
// without nulls of an array with nulls goes out without a bitmap, so the
// count can only overstate it.
func validityBits(arr arrow.Array, n int64) int64 {
	switch arr.DataType().ID() {
	case arrow.NULL, arrow.SPARSE_UNION, arrow.DENSE_UNION:
		return 0
	}
	if arr.NullN() == 0 {
		return 0
	}
	return n
}

// valueBits returns the bits the IPC writer sends for the values and the
// offsets of the rows of arr from start up to end, end excluded as in
// NewSlice, children included. Rows count from the first row of arr,
// which may itself be a slice.
func valueBits(arr arrow.Array, start, end int) int64 {
	// The function tests independent cases over the layout of the column,
	// and each case is exact for the rows it measures. The fallback comes
	// last, because it estimates.
	n := int64(end - start)
	switch a := arr.(type) {
	// A row carries its value bytes and one offset. The offsets of a slice
	// count from its parent's values, so only the difference is the size.
	case array.BinaryLike:
		last := a.ValueOffset64(end-1) + int64(a.ValueLen(end-1))
		return 8 * (last - a.ValueOffset64(start) + n*offsetBytes(a.DataType()))
	// A row carries one offset and the child rows it names, because the IPC
	// writer writes only the child range of the slice's own rows.
	case *array.List, *array.LargeList, *array.Map, *array.FixedSizeList:
		l := a.(array.ListLike)
		first, _ := l.ValueOffsets(start)
		_, last := l.ValueOffsets(end - 1)
		return 8*n*offsetBytes(a.DataType()) + bodyBits(l.ListValues(), int(first), int(last))
	// The children of a struct are sliced to its rows, so they share the
	// row range.
	case *array.Struct:
		var total int64
		for i := range a.NumField() {
			total += bodyBits(a.Field(i), start, end)
		}
		return total
	// DuckDB answers a UNION as a sparse union. A row carries a one-byte
	// type id and its row in every child, because the children are sliced
	// to the union's rows, as the children of a struct are.
	case *array.SparseUnion:
		total := 8 * n
		for i := range a.NumFields() {
			total += bodyBits(a.Field(i), start, end)
		}
		return total
	}
	// A dictionary column is fixed width too, because a row carries only
	// its index. The dictionary's values go out once in a message of their
	// own.
	if fw, ok := arr.DataType().(arrow.FixedWidthDataType); ok {
		return n * int64(fw.BitWidth())
	}
	// Any other layout, such as a dense union or a list view, counts the
	// bytes of its buffers spread over its rows. That overstates a slice,
	// whose sum includes the whole parent buffers. It understates a string
	// or binary view, whose data buffers the IPC writer sends whole with
	// every slice, but neither the native engine nor DuckDB answers views.
	return 8 * util.TotalArraySize(arr) * n / int64(arr.Len())
}

// bodyBits returns the bits the IPC writer sends for the rows of arr from
// start up to end: their validity, their values and their offsets,
// children included.
func bodyBits(arr arrow.Array, start, end int) int64 {
	n := int64(end - start)
	if n == 0 {
		return 0
	}
	return validityBits(arr, n) + valueBits(arr, start, end)
}

// WeighBodyBits weighs a row by the bits it adds to the body of an IPC
// message: its validity, its values and its offsets, children included,
// so Rebatch cuts by message size. Bits add up across rows as the
// writer's buffers do, so a boolean row weighs one bit.
// MessageOverheadBytes bounds the rest of the message, and the caller's
// bound leaves room for it.
func WeighBodyBits(rec arrow.RecordBatch, row int) int64 {
	var total int64
	for _, col := range rec.Columns() {
		total += bodyBits(col, row, row+1)
	}
	return total
}

const (
	// messageHeaderBytes bounds the part of a record batch message's
	// metadata that does not grow with the schema: the flatbuffer tables of
	// the message and the record batch, the lengths of their two vectors,
	// the padding of the metadata to 8 bytes, and the continuation marker
	// and length prefix of the IPC stream. arrow-go writes 96 bytes of it
	// for 1 to 1000 columns, and the value leaves room above that.
	messageHeaderBytes = 256

	// nodeBytes is the size of the FieldNode entry that the metadata holds
	// for every array of the type tree.
	nodeBytes = 16

	// bufferBytes bounds what one buffer adds to a message besides the bits
	// that bodyBits counts: its 16-byte Buffer entry in the metadata, up to
	// 63 bytes of padding to the writer's 64-byte alignment, the offset of
	// up to 8 bytes that ends the last row, and the byte that rounding the
	// buffer's bits up to whole bytes adds.
	bufferBytes = 16 + 63 + 8 + 1
)

// layoutOf returns the number of arrays and of buffers that the IPC writer
// sends for a column of type dt, children included. A union's count
// includes the validity slot of its layout, which the writer leaves out,
// so the count overstates a union by one buffer.
func layoutOf(dt arrow.DataType) (nodes, buffers int64) {
	// The writer sends a dictionary column as its indices and an extension
	// column as its storage, and a null column has no buffers.
	switch t := dt.(type) {
	case *arrow.DictionaryType:
		return layoutOf(t.IndexType)
	case arrow.ExtensionType:
		return layoutOf(t.StorageType())
	case *arrow.NullType:
		return 1, 0
	}
	nodes, buffers = 1, int64(len(dt.Layout().Buffers))
	if nt, ok := dt.(arrow.NestedType); ok {
		for _, f := range nt.Fields() {
			n, b := layoutOf(f.Type)
			nodes += n
			buffers += b
		}
	}
	return nodes, buffers
}

// MessageOverheadBytes returns the most bytes that an IPC record batch
// message of the schema holds besides the bits WeighBodyBits counts for
// its rows: the metadata, and for each buffer its padding, its last offset
// and the rounding of its bits to bytes. It depends only on the schema, so
// a byte bound for a message is the limit minus this overhead.
func MessageOverheadBytes(sc *arrow.Schema) int64 {
	total := int64(messageHeaderBytes)
	for _, f := range sc.Fields() {
		nodes, buffers := layoutOf(f.Type)
		total += nodes*nodeBytes + buffers*bufferBytes
	}
	return total
}

// cutEnd returns the end, excluded, of the longest slice of rec that
// starts at row start and whose rows weigh at most max in total under
// weigh. The slice always holds the row at start, even when that row alone
// weighs more.
func cutEnd(rec arrow.RecordBatch, weigh Weigh, start int, max int64) int {
	// Taking the first row keeps the caller's walk advancing.
	n := int(rec.NumRows())
	end, total := start+1, weigh(rec, start)
	for end < n {
		w := weigh(rec, end)
		if total+w > max {
			break
		}
		total += w
		end++
	}
	return end
}

// Rebatch returns the batches of src, in order, each with a total weight
// of at most max under weigh, except a batch of one row that alone weighs
// more. A batch that fits passes through as it is, and a larger one is cut
// into zero-copy slices. No row is copied. It panics when max is below 1.
func Rebatch(src Batches, max int64, weigh Weigh) Batches {
	// A greedy cut walks the rows of each batch and ends a slice before the
	// row that would take it past max.
	//
	// 1. An error passes through before any weighing, because its batch is
	//    nil. It is the last element of src, so the sequence ends with it.
	// 2. A batch whose first cut reaches its last row passes through as it
	//    is. A batch of no rows has no row to cut and passes through too,
	//    so it keeps the schema in front of every receiver.
	// 3. A larger batch is cut into slices, each lent like the source batch
	//    and released after yield returns. A slice always takes its first
	//    row, so a row heavier than max goes out alone and the walk cannot
	//    stall. The first slice ends where step 2's cut ended, so no row is
	//    weighed twice except the one that ends a slice.

	// A max below 1 fits no row, so every row would go out alone. Every
	// caller passes a checked size or a constant, so such a max is a
	// caller's bug.
	if max < 1 {
		panic(fmt.Sprintf("model: rebatch bound %d is below 1", max))
	}
	return func(yield func(arrow.RecordBatch, error) bool) {
		for rec, err := range src {
			// 1. pass an error through
			if err != nil {
				yield(rec, err)
				return
			}

			// 2. pass through what fits
			n := int(rec.NumRows())
			end := n
			if n > 0 {
				end = cutEnd(rec, weigh, 0, max)
			}
			if end == n {
				if !yield(rec, nil) {
					return
				}
				continue
			}

			// 3. cut the rest
			for start := 0; start < n; start = end {
				if start > 0 {
					end = cutEnd(rec, weigh, start, max)
				}
				s := rec.NewSlice(int64(start), int64(end))
				more := yield(s, nil)
				s.Release()
				if !more {
					return
				}
			}
		}
	}
}
