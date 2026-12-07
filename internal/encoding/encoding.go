// Package encoding turns Arrow record batches into bytes in one wire
// format, and turns a body in one wire format back into batches. An
// encoder or a decoder knows only its media type and its bytes.
package encoding

import (
	"context"
	"fmt"
	"io"
	"iter"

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
// rows.
func checkChunk(ctx context.Context, row int64) error {
	if row%model.MaxBatchSize == 0 {
		return ctx.Err()
	}
	return nil
}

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
// fixed fractional digits, as many as celltext.TimestampLayout writes.
// The hour runs to 24, because DuckDB answers TIME '24:00:00'.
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
