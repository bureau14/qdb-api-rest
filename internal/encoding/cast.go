package encoding

import (
	"fmt"
	"math"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/float16"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// targetType returns the reader's type that a column of type t is cast to,
// which is of the same kind and keeps every value that fits in it exact. A
// reader's type is one of the five types in which the table reader answers a
// column. targetType returns t itself when t is a reader's type already or has
// no reader's type of its kind.
func targetType(t arrow.DataType) arrow.DataType {
	switch t.ID() {
	// uint64 is absent, because its upper half does not fit in an int64.
	case arrow.INT8, arrow.INT16, arrow.INT32, arrow.UINT8, arrow.UINT16, arrow.UINT32:
		return arrow.PrimitiveTypes.Int64
	case arrow.FLOAT16, arrow.FLOAT32:
		return arrow.PrimitiveTypes.Float64
	case arrow.TIMESTAMP:
		// Arrow stores a zoned timestamp as a UTC instant with the zone as a
		// label. The cast keeps the instant and drops the label, because
		// QuasarDB stores no zone.
		return &arrow.TimestampType{Unit: arrow.Nanosecond}
	case arrow.LARGE_STRING, arrow.STRING_VIEW:
		return arrow.BinaryTypes.String
	case arrow.LARGE_BINARY, arrow.BINARY_VIEW:
		return arrow.BinaryTypes.Binary
	case arrow.DICTIONARY:
		// A dictionary goes where its values go. One whose values have no
		// reader's type, such as uint64, is returned as it is.
		to := targetType(t.(*arrow.DictionaryType).ValueType)
		switch to.ID() {
		case arrow.INT64, arrow.FLOAT64, arrow.TIMESTAMP, arrow.STRING, arrow.BINARY:
			return to
		}
	}
	return t
}

// castSchema returns the schema with each field's type replaced by the type
// that targetType gives for it.
func castSchema(s *arrow.Schema) *arrow.Schema {
	fields := s.Fields()
	for i := range fields {
		fields[i].Type = targetType(fields[i].Type)
	}
	meta := s.Metadata()
	return arrow.NewSchema(fields, &meta)
}

// halfValue returns the value of a float16.
func halfValue(n float16.Num) float64 {
	bits := n.Uint16()
	// A zero exponent marks a subnormal, whose value is its fraction times
	// 2^-24. arrow-go's Float32 returns a wrong number for it, such as
	// 1.9e-39 for 1.0e-5.
	if bits&0x7c00 == 0 {
		v := float64(bits&0x03ff) * 0x1p-24
		if n.Signbit() {
			return -v
		}
		return v
	}
	return float64(n.Float32())
}

// numberAppender returns a function that appends cell i of a number column
// to b in b's type, which holds every value of N.
func numberAppender[N int8 | int16 | int32 | int64 | uint8 | uint16 | uint32 | float32 | float64, W int64 | float64](b interface{ Append(W) }, value func(i int) N) func(i int) error {
	return func(i int) error {
		b.Append(W(value(i)))
		return nil
	}
}

// bytesAppender returns a function that appends cell i of a text or binary
// column to b, and fails once the column's bytes pass 2 GiB.
func bytesAppender[V string | []byte](b interface {
	Append(V)
	DataLen() int
}, value func(i int) V,
) func(i int) error {
	return func(i int) error {
		v := value(i)
		// The reader's types have 32-bit offsets, and the builder would let
		// them wrap. A dictionary can repeat one long value until a small body
		// gets here.
		if b.DataLen()+len(v) > math.MaxInt32 {
			return fmt.Errorf("the column's values pass %d bytes in one batch", math.MaxInt32)
		}
		b.Append(v)
		return nil
	}
}

// nanosAppender returns a function that appends cell i of a timestamp column
// to b in nanoseconds, and fails for a time that 64-bit nanoseconds cannot
// hold.
func nanosAppender(b *array.TimestampBuilder, a *array.Timestamp) func(i int) error {
	unit := a.DataType().(*arrow.TimestampType).Unit
	perUnit := int64(unit.Multiplier())
	nanos := nanosReader(a)
	return func(i int) error {
		// nanosReader multiplies without a check, and a wrapped product is a
		// wrong time that looks valid.
		if v := int64(a.Value(i)); v < math.MinInt64/perUnit || v > math.MaxInt64/perUnit {
			return fmt.Errorf("timestamp %d%s does not fit in 64-bit nanoseconds", v, unit)
		}
		b.Append(arrow.Timestamp(nanos(i)))
		return nil
	}
}

// castAppender returns a function that appends cell i of a to b, whose type
// is the one that targetType gives for a's type.
func castAppender(a arrow.Array, b array.Builder) func(i int) error {
	switch a := a.(type) {
	case *array.Int8:
		return numberAppender(b.(*array.Int64Builder), a.Value)
	case *array.Int16:
		return numberAppender(b.(*array.Int64Builder), a.Value)
	case *array.Int32:
		return numberAppender(b.(*array.Int64Builder), a.Value)
	// An int64 or float64 column is not cast, but either can be the values of
	// a dictionary.
	case *array.Int64:
		return numberAppender(b.(*array.Int64Builder), a.Value)
	case *array.Float64:
		return numberAppender(b.(*array.Float64Builder), a.Value)
	case *array.Uint8:
		return numberAppender(b.(*array.Int64Builder), a.Value)
	case *array.Uint16:
		return numberAppender(b.(*array.Int64Builder), a.Value)
	case *array.Uint32:
		return numberAppender(b.(*array.Int64Builder), a.Value)
	case *array.Float16:
		return numberAppender(b.(*array.Float64Builder), func(i int) float64 { return halfValue(a.Value(i)) })
	case *array.Float32:
		return numberAppender(b.(*array.Float64Builder), a.Value)
	case *array.Timestamp:
		return nanosAppender(b.(*array.TimestampBuilder), a)
	case array.StringLike:
		return bytesAppender(b.(*array.StringBuilder), a.Value)
	// The plain, large and view forms of binary share this method, and arrow-go
	// names no interface for it.
	case interface{ Value(int) []byte }:
		return bytesAppender(b.(*array.BinaryBuilder), a.Value)
	}
	// targetType gives a target to the types above only, so no other array
	// reaches this function. A dictionary of dictionaries does not either,
	// because a field of an IPC schema has one dictionary encoding at most.
	panic(fmt.Sprintf("encoding: no cast from %s", a.DataType()))
}

// recoverMalformed, which the caller defers, turns a panic into an
// ErrInvalidRows that holds the panic's text and names the row of the body,
// counted from 1. It computes that row from row, the index in the batch, and
// offset, the number of rows in the batches before it. Without a panic it does
// nothing.
func recoverMalformed(err *error, row *int, offset int64) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("%w: row %d: malformed column: %v", ErrInvalidRows, offset+int64(*row)+1, p)
	}
}

// dictionaryValues returns the values that a dictionary column's indices point
// at. A malformed values array is ErrInvalidRows, which names the first row of
// the batch.
func dictionaryValues(d *array.Dictionary, offset int64) (values arrow.Array, err error) {
	// The values serve every row of the batch, so the first row stands for the
	// batch in the error.
	firstRow := 0
	defer recoverMalformed(&err, &firstRow, offset)
	// arrow-go builds the values array on this call, and it panics when the
	// values' own offsets are out of bounds.
	return d.Dictionary(), nil
}

// indexReader returns a function that reads the index in cell i of a dictionary
// column, and fails for an index that points at none of the values.
func indexReader(d *array.Dictionary, values int) func(i int) (int, error) {
	t := d.DataType().(*arrow.DictionaryType).IndexType
	signed := arrow.IsSignedInteger(t.ID())
	unused := 64 - t.(arrow.FixedWidthDataType).BitWidth()
	return func(i int) (int, error) {
		v := d.GetValueIndex(i)
		// GetValueIndex reads a signed index as unsigned, so an int8 of -1
		// arrives as 255, which a dictionary of 256 values has. The two shifts
		// bring the sign back.
		if signed {
			v = int(int64(v) << unused >> unused)
		}
		if v < 0 || v >= values {
			return 0, fmt.Errorf("dictionary index %d is outside the %d values", v, values)
		}
		return v, nil
	}
}

// castColumn converts a column to the type that targetType gives for it, which
// the caller passes as to. The caller releases the new column. A malformed
// column, and a value that the type cannot hold, are ErrInvalidRows, which
// names the row, counted from offset, the number of rows in the batches before
// this one.
func castColumn(col arrow.Array, to arrow.DataType, offset int64) (out arrow.Array, err error) {
	// The column is rebuilt cell by cell in the new type. A dictionary column
	// is read through its indices, so every other column is treated as one
	// whose cell i is value i.
	//
	// 1. We find the values and how a cell points at one.
	// 2. We append each cell and stop at the first one that does not fit. In a
	//    dictionary column a cell is null when its index is null or when the
	//    value it points at is.

	// 1. find the values
	values, index := col, func(i int) (int, error) { return i, nil }
	if d, ok := col.(*array.Dictionary); ok {
		if values, err = dictionaryValues(d, offset); err != nil {
			return nil, err
		}
		index = indexReader(d, values.Len())
	}

	// 2. append each cell
	b := array.NewBuilder(memory.DefaultAllocator, to)
	defer b.Release()
	appendValue := castAppender(values, b)
	appendCell := func(i int) error {
		if col.IsNull(i) {
			b.AppendNull()
			return nil
		}
		v, err := index(i)
		if err != nil {
			return err
		}
		if values.IsNull(v) {
			b.AppendNull()
			return nil
		}
		return appendValue(v)
	}
	row := 0
	// The client built the column, and arrow-go panics when an offset in it is
	// out of bounds, which is the body's fault. The recover comes after
	// castAppender, whose panic is a defect of this file and not of the body.
	defer recoverMalformed(&err, &row, offset)
	for row = range col.Len() {
		if err := appendCell(row); err != nil {
			return nil, fmt.Errorf("%w: row %d: %w", ErrInvalidRows, offset+int64(row)+1, err)
		}
	}
	return b.NewArray(), nil
}

// castBatch converts each column of a batch to the type that schema, the result
// of castSchema for the batch's own schema, gives it. The caller releases the
// new batch. A malformed column, and a value that its new type cannot hold, are
// ErrInvalidRows, which names the column and the row, counted from offset, the
// number of rows in the batches before this one.
func castBatch(rec arrow.RecordBatch, schema *arrow.Schema, offset int64) (arrow.RecordBatch, error) {
	cols := make([]arrow.Array, 0, rec.NumCols())
	// The new batch holds its own reference to every column, and a failure
	// releases the columns cast so far.
	defer func() {
		for _, c := range cols {
			c.Release()
		}
	}()
	for i, col := range rec.Columns() {
		f := schema.Field(i)
		// A column that needs no cast, or that has no target type, such as
		// uint64, is shared with the batch and not copied.
		if arrow.TypeEqual(col.DataType(), f.Type) {
			col.Retain()
			cols = append(cols, col)
			continue
		}
		out, err := castColumn(col, f.Type, offset)
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", f.Name, err)
		}
		cols = append(cols, out)
	}
	return array.NewRecordBatch(schema, cols, rec.NumRows()), nil
}
