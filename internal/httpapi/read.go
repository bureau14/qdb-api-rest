package httpapi

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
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

// parseBatchSize reads the batch_size parameter, the most rows per batch
// of a result. An absent parameter means model.BatchSize. A value that is not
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

// parseWhere reads the where.<column> parameters as equality pairs,
// sorted by column, so the clause and the query line do not depend on
// the order of a map. A column given more than once is an error that
// names the parameter.
func parseWhere(params url.Values) ([]qdb.ColumnEquals, error) {
	var where []qdb.ColumnEquals
	for key, values := range params {
		col, ok := strings.CutPrefix(key, "where.")
		if !ok {
			continue
		}
		// A repeated column is refused, which keeps the repeated form free to
		// mean OR.
		if len(values) > 1 {
			return nil, fmt.Errorf("%s: given %d times, want once", key, len(values))
		}
		where = append(where, qdb.ColumnEquals{Column: col, Value: values[0]})
	}
	slices.SortFunc(where, func(a, b qdb.ColumnEquals) int { return strings.Compare(a.Column, b.Column) })
	return where, nil
}

// readOptions parses the raw query of a table read. It reads start and
// end as times, columns as a comma-separated list, the where.<column>
// pairs and the batch size. An absent columns parameter means every
// column. A query string that does not parse, a bad time, a repeated
// filter column or a bad batch size is an error that names its cause.
// The cluster call judges the range, the columns and the filter.
func readOptions(rawQuery string) (qdb.ReadOptions, error) {
	var o qdb.ReadOptions
	// r.URL.Query() drops a pair it cannot parse, which would read a
	// malformed filter as no filter and answer every row.
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		return o, fmt.Errorf("query string: %w", err)
	}
	if o.Start, err = parseTime(params, "start"); err != nil {
		return o, err
	}
	if o.End, err = parseTime(params, "end"); err != nil {
		return o, err
	}
	if cols := params.Get("columns"); cols != "" {
		o.Columns = strings.Split(cols, ",")
	}
	if o.Where, err = parseWhere(params); err != nil {
		return o, err
	}
	if o.BatchSize, err = parseBatchSize(params); err != nil {
		return o, err
	}
	return o, nil
}

// readAttrs returns the table and, when set, the range, as the attributes
// of a table read's query line.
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

// whereText returns the pairs as URL query text, such as sym=abc&v=10.
func whereText(where []qdb.ColumnEquals) string {
	v := url.Values{}
	for _, p := range where {
		v.Set(p.Column, p.Value)
	}
	// Encode escapes the pairs, so a value that holds & or = reads back
	// unambiguously.
	return v.Encode()
}

// handleReadTable streams the table the path names in the negotiated
// format, in batches of at most the request's batch size, as the bearer's
// user.
func handleReadTable(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctx := r.Context()
	// The read runs inside the cluster call's sink, which holds a session
	// for as long as the client reads.
	//
	// 1. It reads the parameters, and any error there is the caller's 400.
	// 2. It reads the table through query.Stream, which bounds the batches
	//    at the batch size, and the encoder streams them inside the sink
	//    through counters of bytes and rows that feed the metrics.
	// 3. A stream failure is 500 while no byte has gone out. After the
	//    first byte the stream is cut and the failure is only logged.
	// 4. A call failure arrives before the sink runs. An unknown table is
	//    404, and writeClusterError answers the rest by the table in
	//    ADR-0010. writeClusterError classifies neither a filter value that
	//    does not parse nor a filter that qdbd refuses as an unavailable
	//    cluster, so both get the 400 that the handler passes.

	// 1. the parameters
	o, err := readOptions(r.URL.RawQuery)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	// The filter's values are data, so they go on a debug line, as the query
	// route's statement does, and stay off the info query line.
	if len(o.Where) > 0 {
		observe.Logger(ctx).DebugContext(ctx, "read filter", slog.String(observe.KeyWhere, whereText(o.Where)))
	}
	enc := negotiate(r.Header.Get("Accept"))
	cw := newCountingWriter(ctx, w, enc, start)
	// 2. the read
	name := r.PathValue("name")
	var streamErr error
	var rows int64
	u := caller(r)
	// The bulk reader fetches at most o.BatchSize rows at a time, so every
	// fetch passes query.Stream's bound as it is.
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
