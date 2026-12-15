package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/bureau14/qdb-api-rest/internal/encoding"
	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/observe"
	"github.com/bureau14/qdb-api-rest/internal/qdb"
	"github.com/bureau14/qdb-api-rest/internal/query"
)

// MaxBodyBytes caps every body that readBody reads, and the v1 query
// body, which the v1 handler reads itself. A QuasarDB query is a line of
// text and a login is two fields, so a cap sized for one line bounds what
// a request can make the server read. The value is an arbitrary pick, not
// a measurement.
const MaxBodyBytes = 1 << 20

// readBody reads a capped request body whole. It answers 413 over the
// cap and 400 when the body cannot be read. A false result means the
// response has been written.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeProblem(w, http.StatusRequestEntityTooLarge, err.Error())
		return nil, false
	case err != nil:
		writeProblem(w, http.StatusBadRequest, "unreadable body: "+err.Error())
		return nil, false
	}
	return body, true
}

// isQueryText reports whether a Content-Type names query text, which is
// text/plain or application/sql. An absent header counts as text/plain.
// A charset parameter is neither honored nor checked. The body bytes
// reach the C API unchanged.
func isQueryText(contentType string) bool {
	if contentType == "" {
		return true
	}
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && (mt == "text/plain" || mt == "application/sql")
}

// formatOf names the wire format of a media type for the metrics.
func formatOf(mediaType string) observe.Format {
	switch mediaType {
	case encoding.NDJSONContentType:
		return observe.FormatNDJSON
	case encoding.CSVContentType:
		return observe.FormatCSV
	case encoding.ArrowContentType:
		return observe.FormatArrow
	default:
		// JSON, because the encoders and the decoders know only the four
		// media types.
		return observe.FormatJSON
	}
}

// countingWriter counts the bytes that reached the response, so the
// handler knows whether a problem body may still be written, and
// records the time to the first of them.
type countingWriter struct {
	w     io.Writer
	n     int64
	start time.Time
	first func(time.Duration)
}

// newCountingWriter counts what the handler writes to w and records the
// time from start to the first byte under the encoder's format.
func newCountingWriter(ctx context.Context, w io.Writer, enc encoding.Encoder, start time.Time) *countingWriter {
	m := observe.MetricsFrom(ctx)
	return &countingWriter{w: w, start: start, first: func(d time.Duration) {
		m.ObserveFirstByte(observe.PlaneHTTP, formatOf(enc.ContentType()), d)
	}}
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if c.n == 0 && n > 0 {
		c.first(time.Since(c.start))
	}
	c.n += int64(n)
	return n, err
}

// retryAfter formats a duration as Retry-After seconds, rounded up so a
// client does not come back early.
func retryAfter(d time.Duration) string {
	return strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)
}

// writeClusterError answers a failed cluster call by who failed. A
// credential the secure cluster refused is 401 with the invalid_token
// challenge, so the client logs in again. An open breaker or a full
// DuckDB instance cap is 503 with Retry-After, and an unreachable
// cluster is 503 without it. Any other cluster error is the caller's
// fault and gets the status the handler passes (400 for a query, 401
// for a login). A caller whose context has ended gets no response.
func writeClusterError(ctx context.Context, w http.ResponseWriter, err error, answered int) {
	var open *qdb.BreakerOpenError
	var full *qdb.InstanceLimitError
	switch {
	case ctx.Err() != nil:
		observe.Logger(ctx).DebugContext(ctx, "request abandoned by the caller", observe.Err(err))
	// The token's credentials failed, so the answer is the bearer edge's
	// answer to an invalid token (ADR-0010 lists the rejected
	// alternatives). This case comes before the unreachable one, because a
	// refused attach would otherwise count as an unreachable cluster.
	case errors.Is(err, qdb.ErrCredentialsRefused):
		unauthorized(w, true, err.Error())
	case errors.As(err, &open):
		w.Header().Set("Retry-After", retryAfter(open.RetryAfter))
		writeProblem(w, http.StatusServiceUnavailable, err.Error())
	// The instance cap answers like the open breaker, because both say
	// that the server is full for now.
	case errors.As(err, &full):
		w.Header().Set("Retry-After", retryAfter(full.RetryAfter))
		writeProblem(w, http.StatusServiceUnavailable, err.Error())
	case qdb.IsClusterUnavailable(err):
		writeProblem(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeProblem(w, answered, err.Error())
	}
}

// endStream adds a stream's bytes and rows to the totals of its format and
// ends the response when the stream failed. A false result means the
// response has been ended, and a true result leaves the answer to a call
// failure to the caller. After the first byte of a failed stream it
// aborts the connection, so it does not return then.
func endStream(ctx context.Context, w http.ResponseWriter, format observe.Format, written, rows int64, err error) bool {
	// endStream records the totals before it looks at the error, because
	// the abort does not return. The byte count decides before the
	// caller's context does, because a client whose context ended may
	// still be reading.

	m := observe.MetricsFrom(ctx)
	m.AddBytes(observe.PlaneHTTP, format, written)
	m.AddRows(observe.PlaneHTTP, format, observe.DirectionOut, rows)
	switch {
	case err == nil:
		return true
	// The caller's context ended before any byte went out, so nothing is
	// written and the line is at debug.
	case written == 0 && ctx.Err() != nil:
		observe.Logger(ctx).DebugContext(ctx, "response abandoned by the caller", slog.Int64("bytes", written), observe.Err(err))
	// No byte has gone out, so the status can still say that the server
	// failed, as for a column type that no encoder writes.
	case written == 0:
		writeProblem(w, http.StatusInternalServerError, err.Error())
	default:
		// An HTTP/1.1 client that half-closes its connection cancels the
		// context and can still read the body, so a stream that the
		// caller's context ended aborts as well, with a debug line.
		if ctx.Err() != nil {
			observe.Logger(ctx).DebugContext(ctx, "response abandoned by the caller", slog.Int64("bytes", written), observe.Err(err))
		} else {
			observe.Logger(ctx).WarnContext(ctx, "response aborted mid-stream", slog.Int64("bytes", written), observe.Err(err))
		}
		// The status line may already be out, so only a broken connection
		// tells the client that the body is incomplete.
		// net/http closes an HTTP/1.1 connection without the response's
		// unflushed bytes and its last chunk, or resets an HTTP/2 stream,
		// and logs no stack trace for this value.
		panic(http.ErrAbortHandler)
	}
	return false
}

// handleQuery runs the body through query.Run as the bearer's user and
// streams the result in the negotiated format, in batches of at most the
// request's batch size. A #sql body runs on DuckDB, and any other body
// runs on the native engine. The status is decided before the first byte.
func handleQuery(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctx := r.Context()
	// The encoder streams inside the sink, and every error of the run
	// arrives before the sink runs, so the status is decided before the
	// first byte.
	//
	// 1. It reads the request: the Content-Type, the batch size and the
	//    body as query text.
	// 2. It runs the query through query.Run with the batch size, and the
	//    encoder streams inside the sink through counters of bytes and rows
	//    that feed the metrics.
	// 3. It records the stream's totals and ends a failed stream, before
	//    any byte with a 500 and after it with an abort.
	// 4. A run failure arrives before any byte, because query.Run fails
	//    after the sink has run only with the sink's own error. An engine
	//    error is the caller's 400, and writeClusterError maps the rest.

	// 1. the request
	// A non-text body gets a clear 415 instead of an engine's parse error.
	if !isQueryText(r.Header.Get("Content-Type")) {
		writeProblem(w, http.StatusUnsupportedMediaType, "Content-Type must be text/plain or application/sql")
		return
	}
	// The batch size is read before the body, so a bad parameter costs no
	// body read.
	n, err := parseBatchSize(r.URL.Query())
	if err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	// The body is capped and read whole.
	q, ok := readBody(w, r)
	if !ok {
		return
	}
	enc := negotiate(r.Header.Get("Accept"))
	cw := newCountingWriter(ctx, w, enc, start)
	// 2. the query
	// query.Run retries a native query once and never retries a DuckDB
	// query, so the handler retries nothing itself.
	var streamErr error
	var rows int64
	err = query.Run(ctx, caller(r), string(q), n, func(batches model.Batches) error {
		w.Header().Set("Content-Type", enc.ContentType())
		streamErr = enc.EncodeStream(ctx, cw, query.CountRows(batches, &rows))
		return streamErr
	})
	// 3. the stream's end
	// A failed stream fails the call with the same error, so the call
	// failure is answered only when the stream did not fail.
	if !endStream(ctx, w, formatOf(enc.ContentType()), cw.n, rows, streamErr) {
		return
	}
	// 4. the run failed
	// writeClusterError maps the instance cap, a refused credential, an
	// open breaker and an unreachable cluster, and any other engine error
	// is 400.
	if err != nil {
		writeClusterError(ctx, w, err, http.StatusBadRequest)
	}
}

// registerQueryRoutes serves the v2 query endpoint behind the bearer
// middleware. The mux pattern fixes method and path.
func registerQueryRoutes(mux *http.ServeMux) {
	handleData(mux, "POST /api/v2/query", WithCompression(requireBearer(http.HandlerFunc(handleQuery))))
}
