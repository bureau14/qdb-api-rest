// Tests for the decoders. They need no cluster. For every codec, the
// round trip draws tables through the fixture, encodes them as one body
// and checks that the decoder returns the batches that were drawn. The
// fault property draws one mutation of that body and checks that the
// decoder refuses it. The interleaved property shuffles the tables' rows
// through the stream encoder. The cast property writes Arrow columns in the
// types that the decoder converts, and checks that the values come back
// unchanged. TestDecodeFormatFaults lists the faults that no mutation of a
// batch produces.
package encoding

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/float16"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"pgregory.net/rapid"

	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/table"
)

// codecs pairs every format that decodes with its encoder. A new decoder
// joins the slice and with it the round trip. JSON's EncodeStream writes
// an array of results, so every property exercises the JSON decoder's
// array path. The short table of hand-built bodies exercises its bare
// result.
var codecs = []struct {
	Encoder
	Decoder
}{{CSV{}, CSV{}}, {NDJSON{}, NDJSON{}}, {Arrow{}, Arrow{}}, {JSON{}, JSON{}}}

// specials are the two columns the reader answers in front of every
// table. The fault table builds its one-column schemas on them.
var specials = []arrow.Field{
	{Name: "$table", Type: arrow.BinaryTypes.String},
	{Name: "$timestamp", Type: &arrow.TimestampType{Unit: arrow.Nanosecond}},
}

// constant answers the same schema for every table name.
func constant(schema *arrow.Schema) model.SchemaOf {
	return func(string) (*arrow.Schema, error) { return schema, nil }
}

// TestDecodeRoundTrip checks, for every codec, that one to three tables
// sharing a column list, drawn through the fixture and encoded as one
// body, decode to the batches that were drawn, in the order the body
// first names each table and without the tables that have no rows. A
// body that is a header alone decodes to no table at all.
func TestDecodeRoundTrip(t *testing.T) {
	for _, c := range codecs {
		t.Run(c.ContentType(), func(t *testing.T) {
			rapid.Check(t, func(rt *rapid.T) {
				// 1. draw the tables; a table may have no rows
				first := table.Generate(rt)
				tables := []table.Table{first}
				for range rapid.IntRange(0, 2).Draw(rt, "more tables") {
					tables = append(tables, table.GenerateLike(rt, first))
				}
				var want []table.Table
				for _, tbl := range tables {
					if tbl.Rows() > 0 {
						want = append(want, tbl)
					}
				}

				// 2. encode every table into one body
				body := encode(rt, c, table.Body(rt, tables...))

				// 3. decode it under a lookup that answers the reader's whole-table
				// schema for any name. The tables share one column list, so one
				// schema fits all of them.
				got, err := c.Decode(context.Background(), bytes.NewReader(body), constant(table.WithTable(rt, first).Schema()))
				if err != nil {
					rt.Fatalf("decode: %v", err)
				}

				// 4. the decoder returns one batch per table that had rows, in the
				// order the body first named them, each equal to the batch drawn
				if len(got) != len(want) {
					rt.Fatalf("decoded %d tables, want %d", len(got), len(want))
				}
				for i, tb := range got {
					if tb.Table != want[i].Name || !array.RecordEqual(want[i].Batch, tb.Batch) {
						rt.Errorf("table %d decoded as %s\n%v\nwant %s\n%v", i, tb.Table, tb.Batch, want[i].Name, want[i].Batch)
					}
					tb.Batch.Release()
				}
			})
		})
	}
}

// withoutColumn returns the batch without column i. The caller releases
// it.
func withoutColumn(rec arrow.RecordBatch, i int) arrow.RecordBatch {
	fields := slices.Delete(slices.Clone(rec.Schema().Fields()), i, i+1)
	cols := slices.Delete(slices.Clone(rec.Columns()), i, i+1)
	return array.NewRecordBatch(arrow.NewSchema(fields, nil), cols, rec.NumRows())
}

// renamedColumn returns the batch with column i renamed. The caller
// releases it.
func renamedColumn(rec arrow.RecordBatch, i int, name string) arrow.RecordBatch {
	fields := slices.Clone(rec.Schema().Fields())
	fields[i].Name = name
	return array.NewRecordBatch(arrow.NewSchema(fields, nil), rec.Columns(), rec.NumRows())
}

// withNullAt returns the batch with the given row of column i set to
// null. The caller releases it. The column is rebuilt from its own
// values, so only the two special columns, a string and a timestamp, are
// handled.
func withNullAt(t failer, rec arrow.RecordBatch, i int, row int) arrow.RecordBatch {
	t.Helper()
	b := array.NewBuilder(memory.DefaultAllocator, rec.Column(i).DataType())
	defer b.Release()
	for r := range int(rec.NumRows()) {
		if r == row || rec.Column(i).IsNull(r) {
			b.AppendNull()
			continue
		}
		switch a := rec.Column(i).(type) {
		case *array.String:
			b.(*array.StringBuilder).Append(a.Value(r))
		case *array.Timestamp:
			b.(*array.TimestampBuilder).Append(a.Value(r))
		default:
			t.Fatalf("withNullAt: column %s", rec.Column(i).DataType())
		}
	}
	col := b.NewArray()
	defer col.Release()
	cols := slices.Clone(rec.Columns())
	cols[i] = col
	return array.NewRecordBatch(rec.Schema(), cols, rec.NumRows())
}

// retyped returns the schema with data column i under another type: a
// double for an int64, and an int64 for anything else.
func retyped(schema *arrow.Schema, i int) *arrow.Schema {
	fields := slices.Clone(schema.Fields())
	if fields[i].Type.ID() == arrow.INT64 {
		fields[i].Type = arrow.PrimitiveTypes.Float64
	} else {
		fields[i].Type = arrow.PrimitiveTypes.Int64
	}
	return arrow.NewSchema(fields, nil)
}

// fault is one mutation of a body before it is encoded, with the error
// the decoder must then answer. The mutations are of the batch and of
// the schema lookup, so one list serves every format. apply takes the
// body as table.Body builds it, $table and $timestamp in front, and the
// reader's schema of the shared column list. It returns a batch the
// caller releases, so a mutation that keeps the body retains it.
type fault struct {
	name  string
	apply func(rt *rapid.T, body arrow.RecordBatch, schema *arrow.Schema) (arrow.RecordBatch, model.SchemaOf, error)
}

// errRefused stands in for the cluster's unknown-table error, which the
// decoders must pass through unwrapped so the handler can answer 404.
var errRefused = errors.New("no such table")

// faults is every mutation the property draws from, each named by the
// rule of the seam it exercises (internal/encoding/AGENTS.md, The
// seam). The data column indices count from 2, after $table and
// $timestamp. A row index is drawn when the mutation needs one. The
// last entry needs two tables with rows and is drawn only then.
var faults = []fault{
	// A body must say which table each row goes to. Without the column
	// the CSV header, the first NDJSON object and the Arrow schema all
	// name no $table.
	{"no $table", func(rt *rapid.T, body arrow.RecordBatch, schema *arrow.Schema) (arrow.RecordBatch, model.SchemaOf, error) {
		return withoutColumn(body, 0), constant(schema), ErrInvalidRows
	}},
	// A body must carry the index, because the writer cannot invent one.
	{"no $timestamp", func(rt *rapid.T, body arrow.RecordBatch, schema *arrow.Schema) (arrow.RecordBatch, model.SchemaOf, error) {
		return withoutColumn(body, 1), constant(schema), ErrInvalidRows
	}},
	// A column the table lacks is refused when the table is typed, so a
	// typo in a header is a fault and not a silently dropped column.
	{"unknown column", func(rt *rapid.T, body arrow.RecordBatch, schema *arrow.Schema) (arrow.RecordBatch, model.SchemaOf, error) {
		i := rapid.IntRange(2, int(body.NumCols())-1).Draw(rt, "column")
		return renamedColumn(body, i, body.Schema().Field(i).Name+"_nope"), constant(schema), ErrInvalidRows
	}},
	// A row that names no table is refused in every format: CSV writes
	// the null as the empty field, NDJSON as null, Arrow as a null slot.
	{"null $table", func(rt *rapid.T, body arrow.RecordBatch, schema *arrow.Schema) (arrow.RecordBatch, model.SchemaOf, error) {
		return withNullAt(rt, body, 0, rapid.IntRange(0, int(body.NumRows())-1).Draw(rt, "row")), constant(schema), ErrInvalidRows
	}},
	// The index cannot be null, and the decoder says so before the push
	// rather than leaving it to the writer.
	{"null $timestamp", func(rt *rapid.T, body arrow.RecordBatch, schema *arrow.Schema) (arrow.RecordBatch, model.SchemaOf, error) {
		return withNullAt(rt, body, 1, rapid.IntRange(0, int(body.NumRows())-1).Draw(rt, "row")), constant(schema), ErrInvalidRows
	}},
	// The lookup's error passes through as is, so the body is kept and
	// the lookup is what fails.
	{"table refused", func(rt *rapid.T, body arrow.RecordBatch, schema *arrow.Schema) (arrow.RecordBatch, model.SchemaOf, error) {
		body.Retain()
		return body, func(string) (*arrow.Schema, error) { return nil, errRefused }, errRefused
	}},
	// One body is one column list, types included, because the Arrow
	// writer checks one table at a time. The body is kept, and the lookup
	// answers the first table's schema for the table the body names
	// first and a retyped one for every other, so the second table seen
	// disagrees with the first.
	{"tables of differing type", func(rt *rapid.T, body arrow.RecordBatch, schema *arrow.Schema) (arrow.RecordBatch, model.SchemaOf, error) {
		body.Retain()
		first := body.Column(0).(*array.String).Value(0)
		other := retyped(schema, rapid.IntRange(2, schema.NumFields()-1).Draw(rt, "column"))
		return body, func(name string) (*arrow.Schema, error) {
			if name == first {
				return schema, nil
			}
			return other, nil
		}, ErrInvalidRows
	}},
}

// TestDecodeFaults checks, for every codec, that a body with one drawn
// fault decodes to ErrInvalidRows and no batches, and that a table the
// lookup refuses surfaces the lookup's own error.
// The faults are mutations of the batch before it is encoded, so one
// list serves every format.
func TestDecodeFaults(t *testing.T) {
	for _, c := range codecs {
		t.Run(c.ContentType(), func(t *testing.T) {
			rapid.Check(t, func(rt *rapid.T) {
				// 1. draw tables sharing a column list, as the round trip does,
				// and the reader's schema of that list, which every lookup
				// answers. A body of no rows is skipped rather than failed,
				// because a header alone names no table and an NDJSON body
				// of no rows is empty, so no row-level fault can be put in it
				first := table.Generate(rt)
				tables := []table.Table{first}
				for range rapid.IntRange(0, 2).Draw(rt, "more tables") {
					tables = append(tables, table.GenerateLike(rt, first))
				}
				body := table.Body(rt, tables...)
				if body.NumRows() == 0 {
					rt.Skip("no rows")
				}
				schema := table.WithTable(rt, first).Schema()

				// 2. draw a fault that applies. The last one compares two
				// tables, so it needs two tables that have rows, because a
				// table of no rows is never typed
				named := map[string]bool{}
				for _, tbl := range tables {
					if tbl.Rows() > 0 {
						named[tbl.Name] = true
					}
				}
				applicable := faults[:len(faults)-1]
				if len(named) > 1 {
					applicable = faults
				}
				f := rapid.SampledFrom(applicable).Draw(rt, "fault")
				mutated, schemaOf, want := f.apply(rt, body, schema)
				defer mutated.Release()

				// 3. the mutated body, encoded by the codec under test, decodes
				// to the fault's error and no batches. errors.Is covers both
				// the sentinel and the lookup's own error, and got must be nil,
				// because a decoder that failed releases what it built
				got, err := c.Decode(context.Background(), bytes.NewReader(encode(rt, c, mutated)), schemaOf)
				if !errors.Is(err, want) || got != nil {
					rt.Fatalf("%s: %v, %v", f.name, got, err)
				}
			})
		})
	}
}

// concatenated joins the batches column by column under the first
// batch's schema. The caller releases the result.
func concatenated(t failer, recs []arrow.RecordBatch) arrow.RecordBatch {
	t.Helper()
	schema := recs[0].Schema()
	cols := make([]arrow.Array, schema.NumFields())
	rows := int64(0)
	for i := range cols {
		chunks := make([]arrow.Array, len(recs))
		for j, r := range recs {
			chunks[j] = r.Column(i)
		}
		var err error
		if cols[i], err = array.Concatenate(chunks, memory.DefaultAllocator); err != nil {
			t.Fatalf("concatenate: %v", err)
		}
		defer cols[i].Release()
	}
	for _, r := range recs {
		rows += r.NumRows()
	}
	return array.NewRecordBatch(schema, cols, rows)
}

// TestDecodeInterleaved checks, for every codec, that the rows of two
// or three tables cut into pieces and shuffled into one body decode to
// one batch per table, in the order the body first names each, with the
// table's rows in body order. The body is the stream encoder over the
// pieces, so the Arrow body carries several record batches.
func TestDecodeInterleaved(t *testing.T) {
	for _, c := range codecs {
		t.Run(c.ContentType(), func(t *testing.T) {
			rapid.Check(t, func(rt *rapid.T) {
				// 1. draw two or three tables sharing a column list and cut each
				// table's rows into one to three pieces at drawn row indices. A
				// piece is kept twice: with the $table column, as the body
				// carries it, and without, as the decoded batch must answer it.
				// Slices share the fixture's buffers and are released on
				// cleanup, as the fixture releases its own batches
				first := table.Generate(rt)
				tables := []table.Table{first}
				for range rapid.IntRange(1, 2).Draw(rt, "more tables") {
					tables = append(tables, table.GenerateLike(rt, first))
				}
				type piece struct {
					table int
					rows  arrow.RecordBatch // the piece without $table, for the expectation
					body  arrow.RecordBatch // the piece with $table, for the body
				}
				var pieces []piece
				for k, tbl := range tables {
					// A table of no rows has no piece and must not appear in the
					// decoded tables either
					if tbl.Rows() == 0 {
						continue
					}
					with := table.WithTable(rt, tbl)
					// The cuts are distinct interior row indices, so every piece
					// has at least one row. A table of one row cannot be cut
					var cuts []int
					if tbl.Rows() > 1 {
						cuts = rapid.SliceOfNDistinct(rapid.IntRange(1, tbl.Rows()-1), 0, min(2, tbl.Rows()-1), rapid.ID[int]).Draw(rt, "cuts")
						slices.Sort(cuts)
					}
					bounds := append(append([]int{0}, cuts...), tbl.Rows())
					for i := range len(bounds) - 1 {
						lo, hi := int64(bounds[i]), int64(bounds[i+1])
						pc := piece{k, tbl.Batch.NewSlice(lo, hi), with.NewSlice(lo, hi)}
						rt.Cleanup(pc.rows.Release)
						rt.Cleanup(pc.body.Release)
						pieces = append(pieces, pc)
					}
				}
				if len(pieces) == 0 {
					rt.Skip("no rows")
				}
				// The shuffle is what interleaves the tables: two pieces of one
				// table may end up apart, with another table's piece between
				pieces = rapid.Permutation(pieces).Draw(rt, "order")

				// 2. the expectation, from the shuffled order alone: the tables
				// in the order the body first names them, and per table its
				// pieces in body order, which is the order the decoder must
				// keep the rows in
				var order []int
				byTable := map[int][]arrow.RecordBatch{}
				for _, pc := range pieces {
					if _, seen := byTable[pc.table]; !seen {
						order = append(order, pc.table)
					}
					byTable[pc.table] = append(byTable[pc.table], pc.rows)
				}

				// 3. the body is the stream encoder over the pieces, one step
				// each, which for Arrow writes one record batch per piece and
				// for the text wires one header and the rows of every piece, so
				// the decoder meets several batches and runs that span them
				bodies := make([]arrow.RecordBatch, len(pieces))
				for i, pc := range pieces {
					bodies[i] = pc.body
				}
				var buf bytes.Buffer
				if err := c.EncodeStream(context.Background(), &buf, sequence(bodies, nil)); err != nil {
					rt.Fatalf("encode: %v", err)
				}
				got, err := c.Decode(context.Background(), &buf, constant(table.WithTable(rt, first).Schema()))
				if err != nil {
					rt.Fatalf("decode: %v", err)
				}

				// 4. one batch per table, in first-seen order, each equal to its
				// pieces concatenated. RecordEqual compares the columns by
				// position, and the decoded batch has $timestamp first and then
				// the data columns in the table's order, as the fixture's batch
				// has
				if len(got) != len(order) {
					rt.Fatalf("decoded %d tables, want %d", len(got), len(order))
				}
				for i, tb := range got {
					want := concatenated(rt, byTable[order[i]])
					if tb.Table != tables[order[i]].Name || !array.RecordEqual(want, tb.Batch) {
						rt.Errorf("table %d decoded as %s\n%v\nwant %s\n%v", i, tb.Table, tb.Batch, tables[order[i]].Name, want)
					}
					want.Release()
					tb.Batch.Release()
				}
			})
		})
	}
}

// kind groups the types that a client can send for one column type. reader is
// the type in which the table reader answers such a column, and the decoder
// casts each of types to it. types contains reader too.
type kind struct {
	reader arrow.DataType
	types  []arrow.DataType
}

var (
	texts      = kind{arrow.BinaryTypes.String, []arrow.DataType{arrow.BinaryTypes.String, arrow.BinaryTypes.LargeString, arrow.BinaryTypes.StringView}}
	timestamps = kind{&arrow.TimestampType{Unit: arrow.Nanosecond}, []arrow.DataType{
		&arrow.TimestampType{Unit: arrow.Second},
		&arrow.TimestampType{Unit: arrow.Millisecond, TimeZone: "Europe/Paris"},
		&arrow.TimestampType{Unit: arrow.Microsecond},
		&arrow.TimestampType{Unit: arrow.Nanosecond},
		&arrow.TimestampType{Unit: arrow.Nanosecond, TimeZone: "UTC"},
	}}
	kinds = []kind{
		texts,
		timestamps,
		{arrow.BinaryTypes.Binary, []arrow.DataType{arrow.BinaryTypes.Binary, arrow.BinaryTypes.LargeBinary, arrow.BinaryTypes.BinaryView}},
		// The decoder refuses uint64, whose upper half does not fit in an int64.
		{arrow.PrimitiveTypes.Int64, []arrow.DataType{
			arrow.PrimitiveTypes.Int8, arrow.PrimitiveTypes.Int16, arrow.PrimitiveTypes.Int32, arrow.PrimitiveTypes.Int64,
			arrow.PrimitiveTypes.Uint8, arrow.PrimitiveTypes.Uint16, arrow.PrimitiveTypes.Uint32,
		}},
		{arrow.PrimitiveTypes.Float64, []arrow.DataType{arrow.FixedWidthTypes.Float16, arrow.PrimitiveTypes.Float32, arrow.PrimitiveTypes.Float64}},
	}
	indexTypes = []arrow.DataType{
		arrow.PrimitiveTypes.Int8, arrow.PrimitiveTypes.Int16, arrow.PrimitiveTypes.Int32, arrow.PrimitiveTypes.Int64,
		arrow.PrimitiveTypes.Uint8, arrow.PrimitiveTypes.Uint16, arrow.PrimitiveTypes.Uint32, arrow.PrimitiveTypes.Uint64,
	}
)

// drawType draws one of the types, or a dictionary of one.
func drawType(t *rapid.T, types []arrow.DataType) arrow.DataType {
	dt := rapid.SampledFrom(types).Draw(t, "type")
	if rapid.Bool().Draw(t, "dictionary") {
		return &arrow.DictionaryType{IndexType: rapid.SampledFrom(indexTypes).Draw(t, "index type"), ValueType: dt}
	}
	return dt
}

// appendWant appends one drawn value to a column of the reader's type.
type appendWant func(want array.Builder)

// appendDrawn draws a value and appends it to src. It returns a function that
// calls `to` on the same value and appends the result to the expected column.
func appendDrawn[N, W any](t *rapid.T, gen *rapid.Generator[N], src interface{ Append(N) }, to func(N) W) appendWant {
	v := gen.Draw(t, "value")
	src.Append(v)
	return func(want array.Builder) { want.(interface{ Append(W) }).Append(to(v)) }
}

// widen returns the number in the reader's type.
func widen[N int8 | int16 | int32 | int64 | uint8 | uint16 | uint32 | float32 | float64, W int64 | float64](v N) W {
	return W(v)
}

// keep returns the value as it is.
func keep[V any](v V) V { return v }

// appendDrawnFloat16 draws a float16 and appends it to src. The expected value comes
// from the integer the float16 is built from.
func appendDrawnFloat16(t *rapid.T, src *array.Float16Builder) appendWant {
	var n float16.Num
	var want float64
	if rapid.Bool().Draw(t, "subnormal") {
		// The cast converts a subnormal in a branch of its own, because
		// arrow-go reads one wrong. Its value is its fraction k times 2^-24.
		k := rapid.Uint16Range(1, 0x3ff).Draw(t, "fraction")
		n, want = float16.FromBits(k), float64(k)*0x1p-24
		if rapid.Bool().Draw(t, "negative") {
			n, want = float16.FromBits(0x8000|k), -want
		}
	} else {
		// The 11-bit significand holds every eighth up to 256.
		k := rapid.IntRange(-2048, 2048).Draw(t, "eighths")
		n, want = float16.New(float32(k)/8), float64(k)/8
	}
	src.Append(n)
	return func(b array.Builder) { b.(*array.Float64Builder).Append(want) }
}

// appendDrawnValue draws a value of src's type and appends it to src.
func appendDrawnValue(t *rapid.T, src array.Builder) appendWant {
	switch b := src.(type) {
	case *array.Int8Builder:
		return appendDrawn(t, rapid.Int8(), b, widen[int8, int64])
	case *array.Int16Builder:
		return appendDrawn(t, rapid.Int16(), b, widen[int16, int64])
	case *array.Int32Builder:
		return appendDrawn(t, rapid.Int32(), b, widen[int32, int64])
	case *array.Int64Builder:
		return appendDrawn(t, rapid.Int64(), b, keep[int64])
	case *array.Uint8Builder:
		return appendDrawn(t, rapid.Uint8(), b, widen[uint8, int64])
	case *array.Uint16Builder:
		return appendDrawn(t, rapid.Uint16(), b, widen[uint16, int64])
	case *array.Uint32Builder:
		return appendDrawn(t, rapid.Uint32(), b, widen[uint32, int64])
	case *array.Float16Builder:
		return appendDrawnFloat16(t, b)
	case *array.Float32Builder:
		return appendDrawn(t, rapid.Float32(), b, widen[float32, float64])
	case *array.Float64Builder:
		return appendDrawn(t, rapid.Float64(), b, keep[float64])
	case *array.TimestampBuilder:
		// The value stays within the range that its unit can hold in
		// nanoseconds.
		unit := int64(b.Type().(*arrow.TimestampType).Unit.Multiplier())
		v := rapid.Int64Range(math.MinInt64/unit, math.MaxInt64/unit).Draw(t, "value")
		b.Append(arrow.Timestamp(v))
		return func(want array.Builder) { want.(*array.TimestampBuilder).Append(arrow.Timestamp(v * unit)) }
	case interface{ Append(string) }:
		return appendDrawn(t, rapid.String(), b, keep[string])
	case interface{ Append([]byte) }:
		return appendDrawn(t, rapid.SliceOf(rapid.Byte()), b, keep[[]byte])
	}
	t.Fatalf("appendDrawnValue: %s", src.Type())
	return nil
}

// drawColumn draws a column of rows cells in one of the types of k, and
// returns it with the same cells in the reader's type. value draws one cell
// and appends it. The caller releases both columns.
func drawColumn(t *rapid.T, k kind, rows int, nullable bool, value func(*rapid.T, array.Builder) appendWant) (src, want arrow.Array) {
	dt := drawType(t, k.types)
	wb := array.NewBuilder(memory.DefaultAllocator, k.reader)
	defer wb.Release()
	isNull := func() bool { return nullable && rapid.IntRange(0, 3).Draw(t, "null") == 0 }

	dict, ok := dt.(*arrow.DictionaryType)
	if !ok {
		sb := array.NewBuilder(memory.DefaultAllocator, dt)
		defer sb.Release()
		for range rows {
			if isNull() {
				sb.AppendNull()
				wb.AppendNull()
				continue
			}
			// value appends a drawn cell to the body's column, and the function
			// it returns appends the same cell to the expected column.
			value(t, sb)(wb)
		}
		return sb.NewArray(), wb.NewArray()
	}

	// A dictionary is built from an index array and a values array, because
	// arrow-go's builder refuses large and view values.
	vb := array.NewBuilder(memory.DefaultAllocator, dict.ValueType)
	defer vb.Release()
	appends := make([]appendWant, rapid.IntRange(1, 4).Draw(t, "values"))
	for i := range appends {
		appends[i] = value(t, vb)
	}
	// The last value is null, so a null cell comes from the index or from the
	// value it points at.
	vb.AppendNull()
	ib := array.NewBuilder(memory.DefaultAllocator, dict.IndexType)
	defer ib.Release()
	for range rows {
		i := rapid.IntRange(0, len(appends)-1).Draw(t, "index")
		switch {
		case !isNull():
			appends[i](wb)
		case rapid.Bool().Draw(t, "null index"):
			ib.AppendNull()
			wb.AppendNull()
			continue
		default:
			i = len(appends)
			wb.AppendNull()
		}
		// Every index builder reads a number from its text, so the eight index
		// types need no case each.
		if err := ib.AppendValueFromString(strconv.Itoa(i)); err != nil {
			t.Fatalf("index: %v", err)
		}
	}
	values, indices := vb.NewArray(), ib.NewArray()
	defer values.Release()
	defer indices.Release()
	return array.NewDictionaryArray(dict, indices, values), wb.NewArray()
}

// drawCompatible draws the rows of one table in compatible types: the body
// with $table, $timestamp and one to five data columns, and the batch that
// the decoder must answer for it. Both are released on cleanup.
func drawCompatible(t *rapid.T) (body, want arrow.RecordBatch) {
	// The decoder returns no batch for an empty body.
	rows := rapid.IntRange(1, 20).Draw(t, "rows")
	var bodyFields, wantFields []arrow.Field
	var bodyCols, wantCols []arrow.Array
	add := func(name string, k kind, nullable bool, value func(*rapid.T, array.Builder) appendWant) {
		src, reader := drawColumn(t, k, rows, nullable, value)
		t.Cleanup(src.Release)
		t.Cleanup(reader.Release)
		// Every field is nullable, as pyarrow declares a field by default. The
		// decoder does not read the flag.
		bodyFields = append(bodyFields, arrow.Field{Name: name, Type: src.DataType(), Nullable: true})
		bodyCols = append(bodyCols, src)
		// The decoder drops $table from its batch.
		if name != "$table" {
			wantFields = append(wantFields, arrow.Field{Name: name, Type: k.reader, Nullable: true})
			wantCols = append(wantCols, reader)
		}
	}

	// Every row names the same table, and neither $table nor $timestamp may
	// be null.
	const required, nullable = false, true
	add("$table", texts, required, func(_ *rapid.T, b array.Builder) appendWant {
		b.(interface{ Append(string) }).Append("a")
		return func(want array.Builder) { want.(*array.StringBuilder).Append("a") }
	})
	add("$timestamp", timestamps, required, appendDrawnValue)
	for i := range rapid.IntRange(1, 5).Draw(t, "columns") {
		add("c"+strconv.Itoa(i), rapid.SampledFrom(kinds).Draw(t, "kind"), nullable, appendDrawnValue)
	}

	body = array.NewRecordBatch(arrow.NewSchema(bodyFields, nil), bodyCols, int64(rows))
	want = array.NewRecordBatch(arrow.NewSchema(wantFields, nil), wantCols, int64(rows))
	t.Cleanup(body.Release)
	t.Cleanup(want.Release)
	return body, want
}

// TestDecodeCast checks that a body in any mix of compatible Arrow types
// decodes to the same values in the reader's types, nulls included.
func TestDecodeCast(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// The body and the expected batch are built side by side from the same
		// drawn values.
		//
		// 1. We draw the body's columns and the batch they must decode to.
		// 2. We encode the body cut in two at a drawn row, so that a
		//    dictionary serves more than one batch.
		// 3. We decode it and compare the batch with the expected one.

		// 1. draw the columns
		body, want := drawCompatible(rt)

		// 2. encode the body in two batches
		cut := rapid.Int64Range(0, body.NumRows()).Draw(rt, "cut")
		head, tail := body.NewSlice(0, cut), body.NewSlice(cut, body.NumRows())
		defer head.Release()
		defer tail.Release()
		stream := ipcStream(rt, head, tail)

		// 3. decode and compare
		got, err := Arrow{}.Decode(context.Background(), bytes.NewReader(stream), constant(want.Schema()))
		if err != nil || len(got) != 1 {
			rt.Fatalf("decode %v: %v, %v", body.Schema(), got, err)
		}
		defer got[0].Batch.Release()
		if got[0].Table != "a" || !array.RecordEqual(want, got[0].Batch) {
			rt.Fatalf("decoded %s\n%v\nwant\n%v", got[0].Table, got[0].Batch, want)
		}
	})
}

// fullBuilder is a string builder that reports a set number of bytes, so
// that a test reaches the 2 GiB limit without the memory.
type fullBuilder struct {
	*array.StringBuilder
	dataLen int
}

func (b fullBuilder) DataLen() int { return b.dataLen }

// TestBytesAppenderLimit checks that a cell which would take a text column
// past the 32-bit offsets is refused, and that one which just fits is
// appended.
func TestBytesAppenderLimit(t *testing.T) {
	sb := array.NewStringBuilder(memory.DefaultAllocator)
	defer sb.Release()
	oneByte := func(int) string { return "x" }
	if err := bytesAppender(fullBuilder{sb, math.MaxInt32 - 1}, oneByte)(0); err != nil || sb.Len() != 1 {
		t.Errorf("a cell that fits: %v, %d cells", err, sb.Len())
	}
	if err := bytesAppender(fullBuilder{sb, math.MaxInt32}, oneByte)(0); err == nil || sb.Len() != 1 {
		t.Errorf("a cell past the limit: %v, %d cells", err, sb.Len())
	}
}

// oneRow returns an Arrow body of one row, with the three given columns as
// $table, $timestamp and i. It releases them.
func oneRow(t failer, tableName, timestamp, i arrow.Array) []byte {
	t.Helper()
	cols := []arrow.Array{tableName, timestamp, i}
	rec := array.NewRecordBatch(arrow.NewSchema([]arrow.Field{
		{Name: "$table", Type: tableName.DataType()},
		{Name: "$timestamp", Type: timestamp.DataType()},
		{Name: "i", Type: i.DataType(), Nullable: true},
	}, nil), cols, 1)
	defer rec.Release()
	for _, c := range cols {
		c.Release()
	}
	return ipcStream(t, rec)
}

// micros returns a timestamp[us] column of one cell.
func micros(v int64) arrow.Array {
	b := array.NewTimestampBuilder(memory.DefaultAllocator, &arrow.TimestampType{Unit: arrow.Microsecond})
	defer b.Release()
	b.Append(arrow.Timestamp(v))
	return b.NewArray()
}

// column returns a column of the type dt from a JSON array.
func column(t failer, dt arrow.DataType, values string) arrow.Array {
	t.Helper()
	a, _, err := array.FromJSON(memory.DefaultAllocator, dt, strings.NewReader(values))
	if err != nil {
		t.Fatalf("%s from %s: %v", dt, values, err)
	}
	return a
}

// dictionary returns the dictionary column of the two given columns. It
// releases both.
func dictionary(index, values arrow.Array) arrow.Array {
	defer index.Release()
	defer values.Release()
	return array.NewDictionaryArray(&arrow.DictionaryType{IndexType: index.DataType(), ValueType: values.DataType()}, index, values)
}

// brokenValues returns an Arrow body with a dictionary column whose one text
// value ends past its data.
func brokenValues(t failer) []byte {
	t.Helper()
	text := func(s string) arrow.Array { return column(t, arrow.BinaryTypes.String, `["`+s+`"]`) }
	body := oneRow(t, text("a"), micros(0), dictionary(column(t, arrow.PrimitiveTypes.Int32, "[0]"), text(strings.Repeat("x", 1000))))
	// The metadata before the offsets can hold the same bytes, because it gives
	// the length of the data as 1000. After the offsets come only the text and a
	// row of short columns, so the last match is the offsets.
	offsets := bytes.LastIndex(body, []byte{0, 0, 0, 0, 0xe8, 0x03, 0, 0})
	if offsets < 0 {
		t.Fatalf("the body holds no offsets [0, 1000]")
	}
	// arrow-go's writer refuses such values, so the finished body is changed.
	// This is the second byte of the end offset, the second int32, so the end
	// moves from 1000 to 32744, past the 1000 bytes of data.
	body[offsets+5] = 0x7f
	return body
}

// TestDecodeFormatFaults checks the faults that the drawn mutations do not
// reach, each as a row for one format: bytes that are not the format, a
// fraction in an int64 column, a value of the wrong JSON kind, a columnar
// JSON body of the wrong shape, and an Arrow column that cannot be cast.
func TestDecodeFormatFaults(t *testing.T) {
	// Every case decodes under one schema of one int64 column, which is
	// enough for a fault of the bytes or of a value's kind
	ints := constant(arrow.NewSchema(append(append([]arrow.Field{}, specials...), arrow.Field{Name: "i", Type: arrow.PrimitiveTypes.Int64, Nullable: true}), nil))

	// The columns of the Arrow bodies: a valid $table, and an int64 column
	// that holds the cells or the values of a dictionary
	tableName := func() arrow.Array { return column(t, arrow.BinaryTypes.String, `["a"]`) }
	int64s := func(values string) arrow.Array { return column(t, arrow.PrimitiveTypes.Int64, values) }

	// The JSON bodies are built from one result of one row, which every
	// JSON case varies in one place
	const tableCol = `{"name":"$table","type":"utf8","data":["a"]}`
	const timestampCol = `{"name":"$timestamp","type":"timestamp","data":["1970-01-01T00:00:00Z"]}`
	const iCol = `{"name":"i","type":"int64","data":[1]}`
	result := `{"columns":[` + tableCol + `,` + timestampCol + `,` + iCol + `]}`

	for name, tc := range map[string]struct {
		dec  Decoder
		body []byte
	}{
		// an int64 column takes an integer literal only, so 1.5 is a fault
		// and not a cast, on both text wires
		"csv: fraction in an int64":    {CSV{}, []byte("$table,$timestamp,i\na,1970-01-01T00:00:00Z,1.5\n")},
		"ndjson: fraction in an int64": {NDJSON{}, []byte(`{"$table":"a","$timestamp":"1970-01-01T00:00:00Z","i":1.5}` + "\n")},
		// the standard library's parse error surfaces as the body's fault
		"ndjson: not json": {NDJSON{}, []byte(`{"$table":` + "\n")},
		// a row is an object, and an array cannot be read into a map
		"ndjson: not an object": {NDJSON{}, []byte(`[1]` + "\n")},
		// $table routes the row, so it must be a string, and a timestamp is
		// written as a string, so a number cannot be one
		"ndjson: $table not a string": {NDJSON{}, []byte(`{"$table":1,"$timestamp":"1970-01-01T00:00:00Z","i":1}` + "\n")},
		"ndjson: number in a string":  {NDJSON{}, []byte(`{"$table":"a","$timestamp":0,"i":1}` + "\n")},
		// the IPC reader refuses what is not a stream when it reads the schema
		"arrow: not a stream": {Arrow{}, []byte("nope")},
		// a time outside the range of 64-bit nanoseconds, which ends in the
		// years 1677 and 2262, would wrap to a wrong time. This one is the
		// largest timestamp[us], which a generator would rarely draw
		"arrow: timestamp too late": {Arrow{}, oneRow(t, tableName(), micros(math.MaxInt64), int64s("[1]"))},
		// clients store 0001-01-01 for "no date"
		"arrow: timestamp too early": {Arrow{}, oneRow(t, tableName(), micros(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).UnixMicro()), int64s("[1]"))},
		// a cast to int64 would store the upper half of uint64 as negative
		// numbers
		"arrow: uint64": {Arrow{}, oneRow(t, tableName(), micros(0), column(t, arrow.PrimitiveTypes.Uint64, "[1]"))},
		// $table names a table, so it must be text
		"arrow: $table not text": {Arrow{}, oneRow(t, int64s("[1]"), micros(0), int64s("[1]"))},
		// the null gives the values a validity bitmap, and arrow-go reads its
		// padding as null at index 5. Without a check of the bounds the cell
		// would be stored as null
		"arrow: dictionary index": {Arrow{}, oneRow(t, tableName(), micros(0), dictionary(column(t, arrow.PrimitiveTypes.Int32, "[5]"), int64s("[1, null]")))},
		// arrow-go reads the int8 index -1 as 255, and a dictionary of 256
		// values has a value there
		"arrow: negative dictionary index": {Arrow{}, oneRow(t, tableName(), micros(0), dictionary(column(t, arrow.PrimitiveTypes.Int8, "[-1]"), int64s("[0"+strings.Repeat(",0", 255)+"]")))},
		// arrow-go panics when it builds the values, and the decoder recovers
		// and answers the body's fault
		"arrow: dictionary values": {Arrow{}, brokenValues(t)},
		// the standard library's parse error surfaces as the body's fault
		"json: not json": {JSON{}, []byte(`{"columns":`)},
		// the body is one result or an array of results
		"json: not a result": {JSON{}, []byte(`1`)},
		// a member a result does not declare is refused, so a misspelled
		// key is not an empty result
		"json: unknown member": {JSON{}, []byte(`{"columns":[` + tableCol + `,` + timestampCol + `],"x":1}`)},
		// a second value after the body is refused, not dropped
		"json: trailing value": {JSON{}, []byte(result + `{}`)},
		// every column of a result has the same number of cells
		"json: ragged columns": {JSON{}, []byte(`{"columns":[` + tableCol + `,` + timestampCol + `,{"name":"i","type":"int64","data":[1,2]}]}`)},
		// a column name appears once in a result
		"json: duplicate column": {JSON{}, []byte(`{"columns":[` + tableCol + `,` + timestampCol + `,` + iCol + `,` + iCol + `]}`)},
		// the first result fixes the column list for the results after it
		"json: columns differ": {JSON{}, []byte(`[` + result + `,{"columns":[` + tableCol + `,` + timestampCol + `]}]`)},
		// a result of no columns names no $table
		"json: nil result": {JSON{}, []byte(`{"columns":[]}`)},
	} {
		got, err := tc.dec.Decode(context.Background(), bytes.NewReader(tc.body), ints)
		if !errors.Is(err, ErrInvalidRows) || got != nil {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}

// TestNDJSONSparseRows checks that a later object may omit a column,
// which reads as null, and may name its members in any order. The body
// is written by hand, because no encoder writes a sparse object.
func TestNDJSONSparseRows(t *testing.T) {
	schema := arrow.NewSchema(append(append([]arrow.Field{}, specials...),
		arrow.Field{Name: "i", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		arrow.Field{Name: "s", Type: arrow.BinaryTypes.String, Nullable: true}), nil)
	body := `{"$table":"a","$timestamp":"1970-01-01T00:00:00Z","i":1,"s":"x"}` + "\n" +
		`{"s":"y","$timestamp":"1970-01-01T00:00:01Z","$table":"a"}` + "\n" +
		`{"$timestamp":"1970-01-01T00:00:02Z","$table":"a","i":3}` + "\n"
	got, err := NDJSON{}.Decode(context.Background(), strings.NewReader(body), constant(schema))
	if err != nil || len(got) != 1 {
		t.Fatalf("decode: %v, %v", got, err)
	}
	defer got[0].Batch.Release()
	rec := got[0].Batch
	if rec.NumRows() != 3 || rec.NumCols() != 3 {
		t.Fatalf("decoded %v", rec)
	}
	i, s := rec.Column(1).(*array.Int64), rec.Column(2).(*array.String)
	ok := i.Value(0) == 1 && i.IsNull(1) && i.Value(2) == 3 && s.Value(0) == "x" && s.Value(1) == "y" && s.IsNull(2)
	if !ok {
		t.Fatalf("decoded %v", rec)
	}
}
