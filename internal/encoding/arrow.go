package encoding

import (
	"context"
	"fmt"
	"io"
	"iter"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/bureau14/qdb-api-rest/internal/model"
)

// ArrowContentType is the media type of the Arrow IPC streaming format.
const ArrowContentType = "application/vnd.apache.arrow.stream"

// Arrow encodes record batches as an Arrow IPC stream: the schema, each
// batch as one record batch, the end-of-stream marker.
type Arrow struct{}

// ContentType implements Encoder.
func (Arrow) ContentType() string { return ArrowContentType }

// EncodeStream implements Encoder. The stream opens on the first batch's
// schema and carries every batch as one record batch, so the producer's
// batch size is the wire's.
func (Arrow) EncodeStream(ctx context.Context, w io.Writer, batches iter.Seq2[arrow.RecordBatch, error]) error {
	// An IPC stream is one schema message, the record batches and an
	// end-of-stream marker.
	//
	// 1. It opens the writer when the first batch arrives, because only
	//    the first batch shows the schema.
	// 2. It checks the ctx and writes each batch whole, so a client that
	//    left is noticed at the batch boundary. The batch keeps the size its
	//    producer gave it, which query.Stream bounds for every result the
	//    server sends.
	// 3. It ends the stream.
	var ipcw *ipc.Writer
	for rec, err := range batches {
		if err != nil {
			return err
		}
		// 1. open the writer
		if ipcw == nil {
			ipcw = ipc.NewWriter(w, ipc.WithSchema(rec.Schema()))
		}
		// 2. write the batch
		if err := ctx.Err(); err != nil {
			return err
		}
		// The schema message already carries everything a batch of no rows
		// would, so a result of no rows is the schema and the marker alone.
		if rec.NumRows() == 0 {
			continue
		}
		if err := ipcw.Write(rec); err != nil {
			return err
		}
	}
	// 3. end the stream
	// A sequence of no batch cannot occur, because the Encoder contract has
	// every producer yield at least one. If one did, the writer is opened on
	// a schema with no fields, so the close still writes a stream.
	if ipcw == nil {
		ipcw = ipc.NewWriter(w, ipc.WithSchema(arrow.NewSchema(nil, nil)))
	}
	return ipcw.Close()
}

// arrowTable accumulates the slices of one table across the batches of a
// stream: the batch's schema in the reader's fields, the body column of
// each field, and the slices kept so far.
type arrowTable struct {
	name   string
	schema *arrow.Schema
	fields []int               // the body column of each schema field
	slices []arrow.RecordBatch // retained slices of the stream's batches
}

// newArrowTable types the body's columns by the table's schema:
// $timestamp first, then the body's data columns in their order. body is
// the schema after the cast. A name the table lacks, and a column whose
// type is still not the table's, such as text for a number, are
// ErrInvalidRows. The error of schemaOf passes through as is.
func newArrowTable(name string, body *arrow.Schema, schemaOf model.SchemaOf) (*arrowTable, error) {
	// The batch carries the reader's types, so its fields come from the
	// reader's schema.
	//
	// 1. We look the table up through schemaOf.
	// 2. We pick $timestamp and the body's data columns from the reader's
	//    schema by name. A name the table lacks is the body's fault.
	// 3. We check that each body column has the reader's type. Every table
	//    is checked against the same body columns, so the tables of one body
	//    agree in type without a check between them.
	// 4. We build the batch's schema from the reader's fields, in that
	//    order.

	// 1. look the table up
	schema, err := schemaOf(name)
	if err != nil {
		return nil, err
	}

	// 2. pick the fields
	// checkArrowHeader has proven $timestamp present in the body.
	bodyFields := []int{body.FieldIndices("$timestamp")[0]}
	for i, f := range body.Fields() {
		if f.Name != "$table" && f.Name != "$timestamp" {
			bodyFields = append(bodyFields, i)
		}
	}
	fields := make([]arrow.Field, len(bodyFields))
	for k, i := range bodyFields {
		f := body.Field(i)
		idx := schema.FieldIndices(f.Name)
		if idx == nil {
			return nil, fmt.Errorf("%w: table %s has no column %s", ErrInvalidRows, name, f.Name)
		}
		// 3. check each type
		// arrow.TypeEqual does not compare field metadata. The table reader
		// puts max_width there on text and binary columns, and most clients do
		// not send it.
		if want := schema.Field(idx[0]); !arrow.TypeEqual(f.Type, want.Type) {
			return nil, fmt.Errorf("%w: column %s has type %s, the table's is %s", ErrInvalidRows, f.Name, f.Type, want.Type)
		}
		fields[k] = schema.Field(idx[0])
	}

	// 4. build the schema
	return &arrowTable{name: name, schema: arrow.NewSchema(fields, nil), fields: bodyFields}, nil
}

// add keeps rows [i, j) of the batch as a slice. The slice shares the
// batch's buffers and stays valid after the reader moves to its next
// batch.
func (t *arrowTable) add(rec arrow.RecordBatch, i, j int64) {
	t.slices = append(t.slices, rec.NewSlice(i, j))
}

// batch concatenates the slices into one record batch under the reader's
// fields and releases the slices. A column whose slices do not fit in one
// array is ErrInvalidRows.
func (t *arrowTable) batch() (model.TableBatch, error) {
	defer t.release()
	cols := make([]arrow.Array, len(t.fields))
	rows := int64(0)
	for k, i := range t.fields {
		chunks := make([]arrow.Array, len(t.slices))
		for n, s := range t.slices {
			chunks[n] = s.Column(i)
		}
		// The copy is accepted, because the seam hands the push one batch per
		// table. The binding also takes several batches per table, but
		// model.TableBatch does not carry that form.
		col, err := array.Concatenate(chunks, memory.DefaultAllocator)
		if err != nil {
			for _, c := range cols[:k] {
				c.Release()
			}
			// The slices agree in type, so the failure is the body's. Text or
			// binary values that fit in each batch can pass the 32-bit offsets
			// when they are joined.
			return model.TableBatch{}, fmt.Errorf("%w: table %s: column %s: %w", ErrInvalidRows, t.name, t.schema.Field(k).Name, err)
		}
		cols[k] = col
		rows = int64(col.Len())
	}
	rec := array.NewRecordBatch(t.schema, cols, rows)
	for _, c := range cols {
		c.Release()
	}
	return model.TableBatch{Table: t.name, Batch: rec}, nil
}

func (t *arrowTable) release() {
	for _, s := range t.slices {
		s.Release()
	}
	t.slices = nil
}

// splitRuns calls f once per run of rows with the same $table, with the
// table name and the row range. A null or empty $table is ErrInvalidRows.
// The error names the row, counted from offset, which is the number of
// rows in the batches before this one.
func splitRuns(rec arrow.RecordBatch, table int, offset int64, f func(name string, i, j int64) error) error {
	col := rec.Column(table).(*array.String)
	for i := 0; i < col.Len(); {
		if col.IsNull(i) || col.Value(i) == "" {
			return fmt.Errorf("%w: row %d: no $table", ErrInvalidRows, offset+int64(i)+1)
		}
		// Rows of one table are usually contiguous, so the common body costs
		// one slice per table per batch. An interleaved body costs up to one
		// slice per row and still decodes. Per-table builders fed row by row
		// were rejected, because they copy every cell and a slice copies
		// nothing.
		name := col.Value(i)
		j := i + 1
		for j < col.Len() && !col.IsNull(j) && col.Value(j) == name {
			j++
		}
		if err := f(name, int64(i), int64(j)); err != nil {
			return err
		}
		i = j
	}
	return nil
}

// arrowHeader is where the two special columns sit in the stream's
// schema.
type arrowHeader struct {
	table, timestamp int
}

// checkArrowHeader checks the stream's schema, already in the reader's
// types: $table is a utf8 column and $timestamp is present.
func checkArrowHeader(schema *arrow.Schema) (arrowHeader, error) {
	table, timestamp := schema.FieldIndices("$table"), schema.FieldIndices("$timestamp")
	switch {
	case table == nil:
		return arrowHeader{}, fmt.Errorf("%w: schema names no $table", ErrInvalidRows)
	case !arrow.TypeEqual(schema.Field(table[0]).Type, arrow.BinaryTypes.String):
		return arrowHeader{}, fmt.Errorf("%w: $table has type %s, not utf8", ErrInvalidRows, schema.Field(table[0]).Type)
	case timestamp == nil:
		return arrowHeader{}, fmt.Errorf("%w: schema names no $timestamp", ErrInvalidRows)
	}
	return arrowHeader{table: table[0], timestamp: timestamp[0]}, nil
}

// checkIndex refuses a null $timestamp and names the row, counted from
// offset. The index cannot be null, and the binding would only report it
// at the push. The array keeps its null count, so a batch without nulls
// costs one read.
func checkIndex(rec arrow.RecordBatch, timestamp int, offset int64) error {
	col := rec.Column(timestamp)
	if col.NullN() == 0 {
		return nil
	}
	for i := range col.Len() {
		if col.IsNull(i) {
			return fmt.Errorf("%w: row %d: null $timestamp", ErrInvalidRows, offset+int64(i)+1)
		}
	}
	return nil
}

// Decode implements Decoder. The body is an Arrow IPC stream: one schema
// that names $table, $timestamp and the data columns in any order, and
// any number of record batches. A column has the reader's type, which is the
// type in which the table reader answers it, or one of the same kind that
// converts to it without loss.
func (Arrow) Decode(ctx context.Context, r io.Reader, schemaOf model.SchemaOf) ([]model.TableBatch, error) {
	// The decoder reads the stream batch by batch and slices each batch
	// into runs of one table, so a body of any batch count costs one copy
	// per table, and one more for each column that is cast.
	//
	// 1. We open the stream and cast its schema to the table reader's types.
	//    A body that is not a stream, or whose schema names no $table or
	//    $timestamp, is the body's fault.
	// 2. We cast each batch before anything reads it, so every later check
	//    sees the reader's types only.
	// 3. We check the batch for a null index and split it into runs. A
	//    table seen for the first time is typed through schemaOf.
	// 4. At the end every table becomes one batch, in first-seen order.
	tables := map[string]*arrowTable{}
	var order []*arrowTable
	release := func() {
		for _, t := range order {
			t.release()
		}
	}

	// 1. open the stream
	rd, err := ipc.NewReader(r)
	if err != nil {
		// Both error chains stay reachable. The sentinel decides the status,
		// and the reader's cause reveals a body-size cap the HTTP layer set.
		return nil, fmt.Errorf("%w: stream: %w", ErrInvalidRows, err)
	}
	defer rd.Release()
	schema := castSchema(rd.Schema())
	h, err := checkArrowHeader(schema)
	if err != nil {
		return nil, err
	}

	// 2. cast each batch
	rows := int64(0)
	for rd.Next() {
		// A client that left is noticed at the batch boundary, as the
		// encoder notices it.
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		rec, err := castBatch(rd.RecordBatch(), schema, rows)
		if err != nil {
			release()
			return nil, err
		}

		// 3. check and split
		if err := checkIndex(rec, h.timestamp, rows); err != nil {
			rec.Release()
			release()
			return nil, err
		}
		// The callback returns a fault of the body or the error of schemaOf,
		// and both are already in the form the caller classifies.
		err = splitRuns(rec, h.table, rows, func(name string, i, j int64) error {
			t, ok := tables[name]
			if !ok {
				var err error
				if t, err = newArrowTable(name, schema, schemaOf); err != nil {
					return err
				}
				tables[name] = t
				order = append(order, t)
			}
			t.add(rec, i, j)
			return nil
		})
		rows += rec.NumRows()
		// The runs hold references of their own to the columns.
		rec.Release()
		if err != nil {
			release()
			return nil, err
		}
	}
	if err := rd.Err(); err != nil {
		release()
		return nil, fmt.Errorf("%w: batch at row %d: %w", ErrInvalidRows, rows+1, err)
	}

	// 4. one batch per table
	out := make([]model.TableBatch, 0, len(order))
	for _, t := range order {
		b, err := t.batch()
		if err != nil {
			for _, o := range out {
				o.Batch.Release()
			}
			release()
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}
