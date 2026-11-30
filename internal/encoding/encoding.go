// Package encoding turns Arrow record batches into bytes in one wire
// format, and turns a body in one wire format back into batches. An
// encoder or a decoder knows only its media type and its bytes.
package encoding

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"iter"
	"strconv"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/bureau14/qdb-api-rest/internal/model"
)

// Encoder writes a sequence of record batches to a writer in one wire
// format. It does not release a batch. It returns the first error it
// meets: a write error, the error of an error element, or the ctx ending
// between batches.
type Encoder interface {
	// ContentType is the media type the handler answers with.
	ContentType() string
	// EncodeStream writes a sequence of batches as one body. Every batch
	// shares the first batch's schema. A batch is valid only until yield
	// returns. The sequence is never empty, because every producer stands
	// in an empty batch of its schema for a result of no rows.
	EncodeStream(ctx context.Context, w io.Writer, batches iter.Seq2[arrow.RecordBatch, error]) error
}

// Decoder reads a body in one wire format into one batch per table. It
// is the reverse of the format's Encoder. schemaOf supplies the column
// types and is called once for each table the body names. On error the
// decoder returns no batches.
type Decoder interface {
	Decode(ctx context.Context, r io.Reader, schemaOf model.SchemaOf) ([]model.TableBatch, error)
}

// checkChunk returns the ctx's error once every model.MaxBatchSize rows
// of a body, so a decoder notices a client that left within one batch of
// rows. The encoders check the ctx once per batch instead, because a
// batch they are handed has at most that many rows.
func checkChunk(ctx context.Context, row int64) error {
	if row%model.MaxBatchSize == 0 {
		return ctx.Err()
	}
	return nil
}

// timestampLayout is how every text format writes a timestamp: RFC 3339
// in UTC with nine fixed fractional digits. It is lossless to the
// nanosecond, every reader parses it, and a fixed width writes faster
// than a trimmed one. The binding's timestamp carries no zone, and
// QuasarDB stores every timestamp in UTC.
const timestampLayout = "2006-01-02T15:04:05.000000000Z"

// dateLayout is how every text format writes a date32: the ISO 8601
// calendar date. A date has no zone and no instant, so it carries no
// time and no Z.
const dateLayout = "2006-01-02"

// nanosReader returns a function that reads the array's values as
// nanoseconds since the epoch, whatever unit the field declares.
func nanosReader(a *array.Timestamp) func(i int) int64 {
	unit := int64(a.DataType().(*arrow.TimestampType).Unit.Multiplier())
	return func(i int) int64 { return int64(a.Value(i)) * unit }
}

// appendTimeOfDay appends nanos since midnight as hh:mm:ss with nine
// fixed fractional digits, the width of timestampLayout's fraction. The
// hour runs to 24, because DuckDB answers TIME '24:00:00'.
func appendTimeOfDay(dst []byte, nanos int64) []byte {
	// time.Format was rejected, because it wraps 24:00:00 to 00:00:00.
	h, m, s, ns := nanos/3600e9, nanos/60e9%60, nanos/1e9%60, nanos%1e9
	return fmt.Appendf(dst, "%02d:%02d:%02d.%09d", h, m, s, ns)
}

// timeNanosReader returns a function that reads the array's values as
// nanoseconds since midnight, whatever unit the field declares.
func timeNanosReader(a *array.Time64) func(i int) int64 {
	unit := int64(a.DataType().(*arrow.Time64Type).Unit.Multiplier())
	return func(i int) int64 { return int64(a.Value(i)) * unit }
}

// signed is the part of an arrow-go signed integer array that a cell
// writer reads. arrow-go gives each width its own struct, so the type
// switch keeps a case per width and passes that width's array here. One
// writer per format serves every width, int64 included. A case body per
// width was rejected, because the copies would differ only in the type.
type signed[T int8 | int16 | int32 | int64] interface {
	IsNull(i int) bool
	Value(i int) T
}

// unsigned is the same interface as signed, for the unsigned widths.
type unsigned[T uint8 | uint16 | uint32 | uint64] interface {
	IsNull(i int) bool
	Value(i int) T
}

// floating is the same interface as signed, for the two float widths.
type floating[T float32 | float64] interface {
	IsNull(i int) bool
	Value(i int) T
}

// floatBits returns the bit size of T, which strconv and jsontext take
// to write the shortest text that round-trips at that width.
func floatBits[T float32 | float64]() int {
	if _, ok := any(T(0)).(float32); ok {
		return 32
	}
	return 64
}

// textAppender returns a function that parses the text of one cell and
// appends the value to the builder. It reverses the text the encoders
// write: an integer and a float through strconv, a timestamp in RFC
// 3339, a string as its own bytes, a blob through standard base64. The
// CSV and NDJSON wires write the same cell text, so both decoders call
// it. The function returns the strconv, time or base64 error as is, and
// the caller adds the row and the column.
func textAppender(f arrow.Field, b array.Builder) (func(string) error, error) {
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
		}, nil
	case *array.Float64Builder:
		return func(s string) error {
			v, err := strconv.ParseFloat(s, 64)
			b.Append(v)
			return err
		}, nil
	case *array.TimestampBuilder:
		return func(s string) error {
			t, err := time.Parse(time.RFC3339Nano, s)
			b.Append(arrow.Timestamp(t.UnixNano()))
			return err
		}, nil
	case *array.StringBuilder:
		return func(s string) error {
			b.Append(s)
			return nil
		}, nil
	case *array.BinaryBuilder:
		return func(s string) error {
			v, err := base64.StdEncoding.DecodeString(s)
			b.Append(v)
			return err
		}, nil
	}
	return nil, unsupportedType(f)
}
