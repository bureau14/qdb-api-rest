// Package celltext parses the text of one table cell as the CSV and
// NDJSON formats write it, and holds the timestamp layout of those
// formats. The decoders of internal/encoding and the table reader's
// filter in internal/qdb both parse a cell through it.
package celltext

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// TimestampLayout is how every text format writes a timestamp: RFC 3339
// in UTC with nine fixed fractional digits. It is lossless to the
// nanosecond, every reader parses it, and a fixed width writes faster
// than a trimmed one. The binding's timestamp carries no zone, and
// QuasarDB stores every timestamp in UTC. The table reader writes the
// timestamp of a filter in this layout too, because qdbd accepts it
// without quotes.
const TimestampLayout = "2006-01-02T15:04:05.000000000Z"

// Appender returns a function that parses the text of one cell and
// appends the value to the builder, and false for a builder whose type
// has no text form. It reverses the text the encoders write: an integer
// and a float through strconv, a timestamp in RFC 3339, a string as its
// own bytes, a blob through standard base64. The function returns the
// strconv, time or base64 error as is, and the caller adds where the
// text came from, such as the row and the column. A text that fails to
// parse still appends a value, so the caller discards the builder on any
// error, as a decoder that returns no batches does.
func Appender(b array.Builder) (func(string) error, bool) {
	// The Builder interface has no typed Append, so the switch on the
	// concrete builder runs once per column and each cell costs one typed
	// call. arrow-go's own CSV reader has the same shape. arrow-go's
	// AppendValueFromString was rejected, because it refuses the Z our
	// timestamps carry, accepts a bare integer as a timestamp, and reads
	// the text "(null)" as null.
	switch b := b.(type) {
	case *array.Int64Builder:
		return func(s string) error {
			v, err := strconv.ParseInt(s, 10, 64)
			b.Append(v)
			return err
		}, true
	case *array.Float64Builder:
		return func(s string) error {
			v, err := strconv.ParseFloat(s, 64)
			b.Append(v)
			return err
		}, true
	// The binding types every timestamp column in nanoseconds, so the
	// closure appends nanoseconds without reading the builder's unit.
	case *array.TimestampBuilder:
		return func(s string) error {
			t, err := time.Parse(time.RFC3339Nano, s)
			ns := t.UnixNano()
			b.Append(arrow.Timestamp(ns))
			// UnixNano wraps without an error outside the years 1678 to 2262,
			// so a time that does not read back the same is out of range.
			if err == nil && !time.Unix(0, ns).Equal(t) {
				err = fmt.Errorf("%s: outside the nanosecond range of int64", s)
			}
			return err
		}, true
	case *array.StringBuilder:
		return func(s string) error {
			b.Append(s)
			return nil
		}, true
	case *array.BinaryBuilder:
		return func(s string) error {
			v, err := base64.StdEncoding.DecodeString(s)
			b.Append(v)
			return err
		}, true
	}
	return nil, false
}

// Parse parses the text of one cell of the field and returns a one-cell
// array of the field's type, which the caller releases. A text the type
// cannot hold returns the strconv, time or base64 error, and a type with
// no text form returns an error that names the field.
func Parse(f arrow.Field, s string) (arrow.Array, error) {
	b := array.NewBuilder(memory.DefaultAllocator, f.Type)
	defer b.Release()
	app, ok := Appender(b)
	if !ok {
		return nil, fmt.Errorf("celltext: column %q has type %s, which has no text form", f.Name, f.Type)
	}
	if err := app(s); err != nil {
		return nil, err
	}
	return b.NewArray(), nil
}
