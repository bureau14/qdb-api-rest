// Package flight is the Flight client fixture: a client on a server of
// the tests with verification off, a statement and a prepared statement
// read into one batch, an Arrow IPC body read the same way, and batch
// equality. It is a subpackage of qdbtest for the reason table and
// cluster are, and it holds no server start, because a fixture that imported
// internal/flightsql would be a test import cycle for that package's own
// tests. The rules are in internal/AGENTS.md, Tests.
package flight

import (
	"context"
	"crypto/tls"
	"io"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/table"
)

// Dial opens arrow-go's Flight SQL client on the address with certificate
// verification off, because every test server runs on the ephemeral
// certificate, as the driver smoke steps connect. The client closes when
// the test ends.
func Dial(t table.T, addr string) *flightsql.Client {
	t.Helper()
	creds := credentials.NewTLS(&tls.Config{InsecureSkipVerify: true}) //nolint:gosec // the test certificate is ephemeral
	cl, err := flightsql.NewClient(addr, nil, nil, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

// Bearer adds one authorization header carrying the token to the
// context, the form every RPC presents.
func Bearer(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

// TicketOf runs Execute for the query and answers its endpoint's ticket.
// GetFlightInfo describes the query, so a query that fails to describe
// fails the test here. The tests of a failing statement call Execute
// directly.
func TicketOf(t table.T, cl *flightsql.Client, ctx context.Context, q string) *flight.Ticket {
	t.Helper()
	info, err := cl.Execute(ctx, q)
	if err != nil {
		t.Fatalf("Execute %s: %v", q, err)
	}
	if len(info.Endpoint) != 1 {
		t.Fatalf("want one endpoint, got %d", len(info.Endpoint))
	}
	return info.Endpoint[0].Ticket
}

// ReadAll presents ticket on DoGet and reads the stream to its end: its
// schema, its batches retained for the caller to release, and the error
// that ended it.
func ReadAll(t table.T, cl *flightsql.Client, ctx context.Context, ticket *flight.Ticket) (*arrow.Schema, []arrow.RecordBatch, error) {
	t.Helper()
	rdr, err := cl.DoGet(ctx, ticket)
	if err != nil {
		return nil, nil, err
	}
	defer rdr.Release()
	var recs []arrow.RecordBatch
	for rdr.Next() {
		rec := rdr.RecordBatch()
		rec.Retain()
		recs = append(recs, rec)
	}
	return rdr.Schema(), recs, rdr.Err()
}

// Release releases every batch.
func Release(recs []arrow.RecordBatch) {
	for _, r := range recs {
		r.Release()
	}
}

// Execute runs a query over Flight, Execute then DoGet, and answers the
// result joined into one batch the caller releases. A comparison then does
// not depend on how the server cut the stream: the native engine sends
// model.MaxBatchSize rows per message and DuckDB one vector.
func Execute(t table.T, cl *flightsql.Client, ctx context.Context, q string) arrow.RecordBatch {
	t.Helper()
	schema, recs, err := ReadAll(t, cl, ctx, TicketOf(t, cl, ctx, q))
	if err != nil {
		t.Fatalf("DoGet %s: %v", q, err)
	}
	defer Release(recs)
	out, err := model.ConcatBatches(memory.DefaultAllocator, schema, recs)
	if err != nil {
		t.Fatalf("join the batches of %s: %v", q, err)
	}
	return out
}

// Prepare prepares a query, answers the prepare's dataset schema and the
// result read through the prepared statement joined into one batch the
// caller releases, and closes the statement.
func Prepare(t table.T, cl *flightsql.Client, ctx context.Context, q string) (*arrow.Schema, arrow.RecordBatch) {
	t.Helper()
	// The calls come in the order Arrow's JDBC driver makes them:
	//
	//  1. prepare, whose result carries the dataset schema;
	//  2. execute the prepared statement, one endpoint;
	//  3. read the endpoint and join its batches, as Execute reads a
	//     statement;
	//  4. close, as the driver closes every statement.

	// 1. prepare
	ps, err := cl.Prepare(ctx, q)
	if err != nil {
		t.Fatalf("Prepare %s: %v", q, err)
	}
	// 4. close, whatever happened
	defer func() {
		if err := ps.Close(ctx); err != nil {
			t.Errorf("Close %s: %v", q, err)
		}
	}()
	// 2. execute
	info, err := ps.Execute(ctx)
	if err != nil {
		t.Fatalf("Execute prepared %s: %v", q, err)
	}
	if len(info.Endpoint) != 1 {
		t.Fatalf("want one endpoint, got %d", len(info.Endpoint))
	}
	// 3. read and join
	schema, recs, err := ReadAll(t, cl, ctx, info.Endpoint[0].Ticket)
	if err != nil {
		t.Fatalf("DoGet prepared %s: %v", q, err)
	}
	defer Release(recs)
	out, err := model.ConcatBatches(memory.DefaultAllocator, schema, recs)
	if err != nil {
		t.Fatalf("join the batches of prepared %s: %v", q, err)
	}
	return ps.DatasetSchema(), out
}

// FromIPC reads an Arrow IPC stream into one batch the caller releases,
// the shape Execute answers, so a Flight result and an HTTP Arrow body
// compare through Same.
func FromIPC(t table.T, r io.Reader) arrow.RecordBatch {
	t.Helper()
	rdr, err := ipc.NewReader(r)
	if err != nil {
		t.Fatalf("arrow stream: %v", err)
	}
	defer rdr.Release()
	var recs []arrow.RecordBatch
	for rdr.Next() {
		// The reader releases a batch on its next call, so each one is
		// retained until the join below has read it.
		rec := rdr.RecordBatch()
		rec.Retain()
		recs = append(recs, rec)
	}
	// Next answers false at the end of the stream and on an error alike,
	// so the error is read after the loop.
	if rdr.Err() != nil {
		t.Fatalf("arrow stream: %v", rdr.Err())
	}
	// One batch, as Execute answers, joined before the retained ones go.
	defer Release(recs)
	out, err := model.ConcatBatches(memory.DefaultAllocator, rdr.Schema(), recs)
	if err != nil {
		t.Fatalf("join the arrow stream: %v", err)
	}
	return out
}

// Same reports whether got and want carry equal schemas and equal
// columns by array equality, which reads no byte under a null slot,
// because DuckDB leaves those bytes undefined.
func Same(got, want arrow.RecordBatch) bool {
	// A schema or row-count mismatch decides the answer before any column
	// is compared.
	if !got.Schema().Equal(want.Schema()) || got.NumRows() != want.NumRows() {
		return false
	}
	for i := range int(got.NumCols()) {
		if !array.Equal(got.Column(i), want.Column(i)) {
			return false
		}
	}
	return true
}
