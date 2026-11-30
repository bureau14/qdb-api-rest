package httpapi

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/observe"
	"github.com/bureau14/qdb-api-rest/internal/qdb"
	"github.com/bureau14/qdb-api-rest/internal/query"
)

// parseTime reads one URL parameter as RFC 3339 with any fraction, which
// accepts the timestamp text the encoders write. An absent parameter is
// the zero time.
func parseTime(params url.Values, key string) (time.Time, error) {
	s := params.Get(key)
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s: %w", key, err)
	}
	return t, nil
}

// parseBatchSize reads the batch_size parameter, the rows per batch of a
// result. An absent parameter means model.BatchSize. A value that is not
// a whole number from model.BatchSize to model.MaxBatchSize is an error
// that names the value.
func parseBatchSize(params url.Values) (int, error) {
	// Only an absent parameter means the default, so an empty value is an
	// error.
	if !params.Has("batch_size") {
		return model.BatchSize, nil
	}
	s := params.Get("batch_size")
	n, err := strconv.Atoi(s)
	if err != nil || n < model.BatchSize || n > model.MaxBatchSize {
		return 0, fmt.Errorf("batch_size %q: want a whole number from %d to %d", s, model.BatchSize, model.MaxBatchSize)
	}
	return n, nil
}

// readOptions reads the URL parameters of a table read. It reads start
// and end as times, columns as a comma-separated list and the batch size.
// An absent columns parameter means every column. A bad time or a bad
// batch size is an error that names the parameter. The cluster call
// decides whether start and end form a range.
func readOptions(params url.Values) (qdb.ReadOptions, error) {
	var o qdb.ReadOptions
	var err error
	if o.Start, err = parseTime(params, "start"); err != nil {
		return o, err
	}
	if o.End, err = parseTime(params, "end"); err != nil {
		return o, err
	}
	if cols := params.Get("columns"); cols != "" {
		o.Columns = strings.Split(cols, ",")
	}
	if o.BatchSize, err = parseBatchSize(params); err != nil {
		return o, err
	}
	return o, nil
}

// readAttrs are the table and, when set, the range of a table read's
// query line.
func readAttrs(name string, o qdb.ReadOptions) []slog.Attr {
	attrs := []slog.Attr{slog.String(observe.KeyTable, name)}
	if !o.Start.IsZero() {
		attrs = append(attrs, slog.String(observe.KeyStart, o.Start.UTC().Format(time.RFC3339Nano)))
	}
	if !o.End.IsZero() {
		attrs = append(attrs, slog.String(observe.KeyEnd, o.End.UTC().Format(time.RFC3339Nano)))
	}
	return attrs
}

// handleReadTable streams the table the path names, batch by batch, in
// the negotiated format and at the request's batch size, as the bearer's
// user.
func handleReadTable(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctx := r.Context()
	// The read runs inside the cluster call's sink, which holds a session
	// for as long as the client reads.
	//
	// 1. It reads the parameters, and a bad time or a bad batch size is
	//    the caller's 400.
	// 2. It reads the table through query.Stream, which cuts the batches
	//    to the batch size, and the encoder streams them inside the sink
	//    through counters of bytes and rows that feed the metrics.
	// 3. A stream failure is 500 while no byte has gone out. After the
	//    first byte the stream is cut and the failure is only logged.
	// 4. A call failure arrives before the sink runs. An unknown table is
	//    404, and writeClusterError answers the rest by ADR-0010's table.

	// 1. the parameters
	o, err := readOptions(r.URL.Query())
	if err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	enc := negotiate(r.Header.Get("Accept"))
	cw := newCountingWriter(ctx, w, enc, start)
	// 2. the read
	name := r.PathValue("name")
	var streamErr error
	var rows int64
	u := caller(r)
	// The bulk reader fetches o.BatchSize rows at a time, so most batches
	// are a slice of one fetch, and a read holds the current fetch and at
	// most the tail of the one before it. The reader promises at most that
	// many rows per fetch, so query.Stream still cuts the batches.
	err = query.Stream(ctx, observe.EngineBulkReader, u, o.BatchSize, func(sink func(model.Batches) error) error {
		return qdb.ClusterFrom(ctx).Read(ctx, u, name, o, sink)
	}, func(batches model.Batches) error {
		w.Header().Set("Content-Type", enc.ContentType())
		// query.Stream keeps its own row count for the query line, so the
		// sink counts the rows again for the row total.
		streamErr = enc.EncodeStream(ctx, cw, query.CountRows(batches, &rows))
		// The sink keeps its own error and also returns it, so the breaker
		// and the pool hear of a fetch that found the cluster gone.
		return streamErr
	}, readAttrs(name, o)...)
	m := observe.MetricsFrom(ctx)
	m.AddBytes(observe.PlaneHTTP, formatOf(enc.ContentType()), cw.n)
	m.AddRows(observe.PlaneHTTP, formatOf(enc.ContentType()), observe.DirectionOut, rows)
	switch {
	// 3. the stream failed
	case streamErr != nil:
		switch {
		case ctx.Err() != nil:
			observe.Logger(ctx).DebugContext(ctx, "response abandoned by the caller", slog.Int64("bytes", cw.n), observe.Err(streamErr))
		case cw.n == 0:
			writeProblem(w, http.StatusInternalServerError, streamErr.Error())
		default:
			observe.Logger(ctx).WarnContext(ctx, "response cut mid-stream", slog.Int64("bytes", cw.n), observe.Err(streamErr))
		}
	// 4. the call failed
	case qdb.IsTableNotFound(err):
		writeProblem(w, http.StatusNotFound, err.Error())
	case err != nil:
		writeClusterError(ctx, w, err, http.StatusBadRequest)
	}
}

// registerReadRoutes serves the table reader behind the bearer
// middleware. The mux pattern fixes method and path.
func registerReadRoutes(mux *http.ServeMux) {
	handleData(mux, "GET "+tablesPath+"/{name}/rows", WithCompression(requireBearer(http.HandlerFunc(handleReadTable))))
}
