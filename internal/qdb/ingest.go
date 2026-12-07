package qdb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	qdbapi "github.com/bureau14/qdb-api-go/v3"

	"github.com/bureau14/qdb-api-rest/internal/model"
)

// ErrInvalidPushOptions is the push error for options no writer can be
// built from: a mode word outside the vocabulary, deduplication columns
// without a mode, or a mode without columns. It is the caller's error
// and is found before any session is leased.
var ErrInvalidPushOptions = errors.New("qdb: invalid push options")

// PushOptions tune one batch push, in the words the HTTP surface uses.
// Mode is transactional, fast or async, the empty word meaning fast.
// DeduplicationMode is drop or upsert, the empty word meaning none. Either
// mode needs DeduplicationColumns, which say what a duplicate is, while
// the mode says what happens to one.
type PushOptions struct {
	Mode                 string
	DeduplicationMode    string
	DeduplicationColumns []string
}

// pushModes maps the mode vocabulary onto the binding's push modes.
var pushModes = map[string]qdbapi.WriterPushMode{
	"":              qdbapi.WriterPushModeFast,
	"fast":          qdbapi.WriterPushModeFast,
	"transactional": qdbapi.WriterPushModeTransactional,
	"async":         qdbapi.WriterPushModeAsync,
}

// deduplicationModes maps the deduplication vocabulary onto the binding's.
var deduplicationModes = map[string]qdbapi.WriterDeduplicationMode{
	"":       qdbapi.WriterDeduplicationModeDisabled,
	"drop":   qdbapi.WriterDeduplicationModeDrop,
	"upsert": qdbapi.WriterDeduplicationModeUpsert,
}

// writerOptions converts the options into the binding's writer options,
// or fails on the first invalid word. The columns and the mode come
// together, because the binding would deduplicate on every column for a
// bare drop, and this surface refuses that silent widening.
func (o PushOptions) writerOptions() (qdbapi.WriterOptions, error) {
	mode, ok := pushModes[o.Mode]
	if !ok {
		return qdbapi.WriterOptions{}, fmt.Errorf("%w: unknown push mode %q", ErrInvalidPushOptions, o.Mode)
	}
	dedup, ok := deduplicationModes[o.DeduplicationMode]
	switch {
	case !ok:
		return qdbapi.WriterOptions{}, fmt.Errorf("%w: unknown deduplication mode %q", ErrInvalidPushOptions, o.DeduplicationMode)
	case dedup != qdbapi.WriterDeduplicationModeDisabled && len(o.DeduplicationColumns) == 0:
		return qdbapi.WriterOptions{}, fmt.Errorf("%w: deduplication mode %s names no columns", ErrInvalidPushOptions, o.DeduplicationMode)
	case dedup == qdbapi.WriterDeduplicationModeDisabled && len(o.DeduplicationColumns) > 0:
		return qdbapi.WriterOptions{}, fmt.Errorf("%w: deduplication columns without a mode", ErrInvalidPushOptions)
	}
	opts := qdbapi.NewWriterOptions().WithPushMode(mode).WithDeduplicationMode(dedup)
	if dedup != qdbapi.WriterDeduplicationModeDisabled {
		opts = opts.EnableDropDuplicatesOn(o.DeduplicationColumns)
	}
	return opts, nil
}

// IngestResult is what one push wrote and how long its two halves took:
// Parse covers the first byte read to the end of the body, and Push
// covers the batch push call itself.
type IngestResult struct {
	Rows, Tables int
	Parse, Push  time.Duration
}

// Decode reads one body into one batch per table, typing each table
// through schemaOf the first time the body names it. The error it
// returns comes from the body or from the lookup, unchanged. On error
// there are no batches.
type Decode func(schemaOf model.SchemaOf) ([]model.TableBatch, error)

// schemaOf returns the schema the reader gives for the whole table. The
// held session looks up the table's columns, and they are shaped as for a
// read without a column list. The binding's error for an unknown table
// passes through unchanged, so IsTableNotFound classifies it.
func (s *Session) schemaOf(name string) (*arrow.Schema, error) {
	cols, err := s.columns(name)
	if err != nil {
		return nil, err
	}
	fields, byName := dataFields(cols)
	return schemaOf(fields, byName, ReadOptions{})
}

// ingest decodes the body with the session's schema lookup and pushes the
// batches in one push.
func (s *Session) ingest(decode Decode, opts qdbapi.WriterOptions) (IngestResult, error) {
	// The lease spans the decode and the push, because the lookups need a
	// session and the push needs the same one:
	//
	//  1. decode the body under the held session's lookup. Its error is
	//     returned as is, because nothing has been staged yet. Parse is
	//     the decode's duration;
	//  2. release every batch when the function returns, on every path,
	//     since the receiver of a decoded batch owns it;
	//  3. stage every batch in one writer. Rows sums the batches' rows,
	//     and Tables counts the batches with any, because the writer
	//     skips the rest and a header-only body answers zeros;
	//  4. answer without a push when there are no rows;
	//  5. push through the session. Push is the call's duration.
	var res IngestResult

	// 1. decode
	start := time.Now()
	batches, err := decode(s.schemaOf)
	if err != nil {
		return res, err
	}
	res.Parse = time.Since(start)

	// 2. the batches are ours to release
	defer func() {
		for _, b := range batches {
			b.Batch.Release()
		}
	}()

	// 3. stage
	w := qdbapi.NewArrowWriter(opts)
	for _, b := range batches {
		if err := w.SetTable(b.Table, b.Batch); err != nil {
			return res, err
		}
		if rows := int(b.Batch.NumRows()); rows > 0 {
			res.Rows += rows
			res.Tables++
		}
	}

	// 4. nothing to push
	if res.Rows == 0 {
		return res, nil
	}

	// 5. one push
	start = time.Now()
	err = s.PushArrow(&w)
	res.Push = time.Since(start)
	return res, err
}

// Ingest pushes the batches that decode reads, as the user and under the
// push options, in one push. The session is held for the whole body. The
// tables' schemas are looked up through it as the body names them, and the
// push runs through it. Invalid options fail before a session is leased. An
// invalid body or an unknown table fails the whole request before the push.
// An ingest is never retried, because a push is not a read.
func (c *Cluster) Ingest(ctx context.Context, u User, o PushOptions, decode Decode) (IngestResult, error) {
	opts, err := o.writerOptions()
	if err != nil {
		return IngestResult{}, err
	}
	var res IngestResult
	err = c.ObservedCall(ctx, u, OpIngest, func(s *Session) error {
		var err error
		res, err = s.ingest(decode, opts)
		return err
	})
	if err != nil {
		return IngestResult{}, err
	}
	return res, nil
}
