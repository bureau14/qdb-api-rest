package flightsql

import (
	"context"
	"errors"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/bureau14/qdb-api-rest/internal/auth"
	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/observe"
	"github.com/bureau14/qdb-api-rest/internal/olap"
	"github.com/bureau14/qdb-api-rest/internal/qdb"
	"github.com/bureau14/qdb-api-rest/internal/query"
)

// userOf answers the call's user from the claims the auth edge placed.
// The anonymous user has zero claims. The HTTP handlers derive the user
// the same way.
func userOf(ctx context.Context) qdb.User {
	c := auth.ClaimsFrom(ctx)
	return qdb.User{Username: c.Username, SecretKey: c.SecretKey}
}

// countingStream counts the bytes of the IPC messages the writer sends.
type countingStream struct {
	flight.FlightService_DoGetServer
	n int64
}

func (s *countingStream) Send(d *flight.FlightData) error {
	s.n += int64(len(d.DataHeader) + len(d.DataBody))
	return s.FlightService_DoGetServer.Send(d)
}

// describe answers a query's schema, and whether it has one. A DuckDB
// column type without a mapping answers no schema and no error. Every
// other failure goes through statusOf, with INVALID_ARGUMENT for what an
// engine answered.
func describe(ctx context.Context, q string) (*arrow.Schema, bool, error) {
	sc, err := query.Describe(ctx, userOf(ctx), q)
	switch {
	// No schema, so a plain statement over such a type runs as it would
	// without a describe, and only the calls whose answer is the schema
	// fail (schemaOf). Failing every call was rejected, because it stops
	// a query that runs over ADBC.
	case errors.Is(err, olap.ErrUndescribable):
		return nil, false, nil
	// A text that is not one statement and a query with parameters fall to
	// INVALID_ARGUMENT, because the request is at fault.
	case err != nil:
		return nil, false, statusOf(ctx, err, codes.InvalidArgument)
	}
	return sc, true, nil
}

// schemaOf answers a query's schema for the calls that answer nothing
// else: the prepare and both schema calls. A DuckDB column type without a
// mapping is INVALID_ARGUMENT naming the column and the type.
func schemaOf(ctx context.Context, q string) (*arrow.Schema, error) {
	sc, err := query.Describe(ctx, userOf(ctx), q)
	if err != nil {
		return nil, statusOf(ctx, err, codes.InvalidArgument)
	}
	return sc, nil
}

// GetFlightInfoStatement is the first half of a Flight SQL query. Flight
// fetches a result in two calls: the client sends its query text here and
// gets a FlightInfo back, which lists the endpoints holding the result and
// a ticket per endpoint, and then presents each ticket on DoGet, which
// streams that endpoint's batches. A server that partitions a result or
// runs the query ahead of time does its work here. This server has one
// endpoint, keeps nothing between calls and runs the query at DoGet
// (ADR-0018, Decision 9). The info is one endpoint whose ticket is the
// query text with the prefix the engine header asks for, the described
// schema when there is one, no location, which means this server, and
// unknown totals. A query that fails to describe fails here, before any
// ticket.
func (s *Server) GetFlightInfoStatement(ctx context.Context, q flightsql.StatementQuery, desc *flight.FlightDescriptor) (*flight.FlightInfo, error) {
	text, err := withEngine(ctx, q.GetQuery())
	if err != nil {
		return nil, err
	}
	// The describe runs here and the query at DoGet, so the server stores
	// nothing between the calls.
	sc, ok, err := describe(ctx, text)
	if err != nil {
		return nil, err
	}
	// The ticket carries the text with the engine already in it, so DoGet
	// reads no header and any instance serves the ticket. A mint failure
	// is INTERNAL.
	ticket, err := flightsql.CreateStatementQueryTicket([]byte(text))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	info := &flight.FlightInfo{
		// The descriptor is echoed, as arrow-go's examples do.
		FlightDescriptor: desc,
		Endpoint:         []*flight.FlightEndpoint{{Ticket: &flight.Ticket{Ticket: ticket}}},
		// -1 means unknown, because nothing has run yet.
		TotalRecords: -1,
		TotalBytes:   -1,
	}
	// The schema is serialized as the base server serializes a prepare's
	// dataset schema.
	if ok {
		info.Schema = flight.SerializeSchema(sc, memory.DefaultAllocator)
	}
	return info, nil
}

// GetSchemaStatement answers the described schema of the statement's
// query, without running it.
func (s *Server) GetSchemaStatement(ctx context.Context, q flightsql.StatementQuery, _ *flight.FlightDescriptor) (*flight.SchemaResult, error) {
	text, err := withEngine(ctx, q.GetQuery())
	if err != nil {
		return nil, err
	}
	sc, err := schemaOf(ctx, text)
	if err != nil {
		return nil, err
	}
	return &flight.SchemaResult{Schema: flight.SerializeSchema(sc, memory.DefaultAllocator)}, nil
}

// clientLimitBytes is the largest message a grpc-go client accepts unless
// it raises its receive limit.
const clientLimitBytes = 4 << 20

// framingBytes is the room the cut leaves for what Flight and gRPC wrap
// around an IPC message: the FlightData field tags and lengths and the
// gRPC frame header, a few dozen bytes in all, because DoGet sends no
// descriptor and no app metadata. The value is an arbitrary margin far
// above that.
const framingBytes = 64 << 10

// wireBoundBits returns the most body bits that one Flight message of the
// schema may carry so that the whole message fits clientLimitBytes. A
// schema whose overhead alone fills the limit gets a bound of 1 bit, so
// every row goes out alone and the client must raise its limit. A
// dictionary column's values go out in a message of their own, which the
// bound does not reach, so a dictionary over the limit also needs a client
// with a raised limit.
func wireBoundBits(sc *arrow.Schema) int64 {
	room := clientLimitBytes - framingBytes - model.MessageOverheadBytes(sc)
	return max(8*room, 1)
}

// only returns a sequence of the one batch rec, lent as the caller lends
// it.
func only(rec arrow.RecordBatch) model.Batches {
	return func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }
}

// cutForWire returns the batches of b cut so that every Flight message
// fits clientLimitBytes, except a message of one row that alone does not
// fit. Each batch is cut under the bound of its own schema.
func cutForWire(b model.Batches) model.Batches {
	return func(yield func(arrow.RecordBatch, error) bool) {
		for rec, err := range b {
			if err != nil {
				yield(rec, err)
				return
			}
			for s, err := range model.Rebatch(only(rec), wireBoundBits(rec.Schema()), model.WeighBodyBits) {
				if !yield(s, err) {
					return
				}
			}
		}
	}
}

// service is the Flight RPC service the gRPC server registers: arrow-go's
// router from Flight RPCs to Flight SQL commands, with DoGet overridden
// for a statement ticket.
type service struct {
	flight.FlightServer
	s *Server
}

// DoGet streams the result of a statement ticket, and hands every other
// ticket to arrow-go's router.
func (v *service) DoGet(t *flight.Ticket, stream flight.FlightService_DoGetServer) error {
	// The query runs inside the sink, which writes each lent batch to the
	// stream as it comes, in one function and no goroutine, as the HTTP
	// handler does. arrow-go's DoGetStatement hook, which answers a channel
	// the router drains, was rejected. It needs a producer goroutine, a
	// schema handoff before the first chunk, and a channel that carries
	// whether an error came before the first byte.
	//
	// 1. We decode the ticket. A ticket that is not a statement carries
	//    another Flight SQL command, such as a catalog listing, which
	//    arrow-go's router dispatches.
	// 2. We find the user from the claims of the auth edge, because the
	//    statement runs as that user.
	// 3. We run the query with the Flight writer inside the sink. The sink
	//    cuts each batch by bytes, so a client with gRPC's default receive
	//    limit reads every message except one that holds a single oversized
	//    row.
	// 4. On a failed stream, we log the error and answer INTERNAL with its
	//    message, or the context's code when the client left.
	// 5. On a run that failed before the sink, we answer statusOf's code.
	start := time.Now()
	ctx := stream.Context()

	// 1. decode the ticket
	ticket, err := flightsql.GetStatementQueryTicket(t)
	if err != nil {
		return v.FlightServer.DoGet(t, stream)
	}

	// 2. find the user
	u := userOf(ctx)

	// 3. run the query
	m := observe.MetricsFrom(ctx)
	cs := &countingStream{FlightService_DoGetServer: stream}
	var streamErr error
	var rows int64
	// A Flight client cannot send a batch size, so a Flight result has the
	// default batch size. query.Run already retries the native engine once
	// before the sink, so this method retries nothing.
	err = query.Run(ctx, u, string(ticket.GetStatementHandle()), model.BatchSize, func(batches model.Batches) error {
		var w *flight.Writer
		sent := false
		// query.Run cuts the rows for the HTTP API and the Flight server
		// alike, and cutForWire cuts the bytes for the Flight server alone,
		// because HTTP has no limit on the size of a message.
		for rec, err := range cutForWire(batches) {
			if err != nil {
				streamErr = err
				return err
			}
			if w == nil {
				w = flight.NewRecordWriter(cs, ipc.WithSchema(rec.Schema()))
			}
			// A client that left is noticed at the next batch.
			if err := ctx.Err(); err != nil {
				streamErr = err
				return err
			}
			// A batch of no rows is skipped, as the Arrow encoder skips it,
			// so a statement without a result set streams a schema with no
			// fields and no batch.
			if rec.NumRows() == 0 {
				continue
			}
			if err := w.Write(rec); err != nil {
				streamErr = err
				return err
			}
			rows += rec.NumRows()
			if !sent {
				m.ObserveFirstByte(observe.PlaneFlight, observe.FormatArrow, time.Since(start))
				sent = true
			}
		}
		// The sequence is never empty (the Batches contract), so the writer
		// is open. If it were not, Close on a nil writer would panic, so an
		// empty schema is streamed and the client still reads a stream.
		if w == nil {
			w = flight.NewRecordWriter(cs, ipc.WithSchema(arrow.NewSchema(nil, nil)))
		}
		// Close writes the schema when no batch did, so an empty result
		// reaches the client too.
		if err := w.Close(); err != nil {
			streamErr = err
			return err
		}
		return nil
	})
	// The sink counts the rows it writes, and the counting stream counts
	// the bytes of every message.
	m.AddBytes(observe.PlaneFlight, observe.FormatArrow, cs.n)
	m.AddRows(observe.PlaneFlight, observe.FormatArrow, observe.DirectionOut, rows)
	switch {
	// 4. on a failed stream
	// INVALID_ARGUMENT for a DuckDB reader error mid-stream was rejected,
	// because the client cannot act on it after data arrived.
	case streamErr != nil:
		if ctx.Err() != nil {
			observe.Logger(ctx).DebugContext(ctx, "stream abandoned by the caller", observe.Err(streamErr))
			return status.FromContextError(ctx.Err()).Err()
		}
		observe.Logger(ctx).WarnContext(ctx, "stream cut", observe.Err(streamErr))
		return status.Error(codes.Internal, streamErr.Error())
	// 5. on a run that failed before the sink
	// What an engine answered is INVALID_ARGUMENT, and statusOf maps the
	// rest, as ADR-0018 Decision 13 says.
	case err != nil:
		return statusOf(ctx, err, codes.InvalidArgument)
	}
	return nil
}
