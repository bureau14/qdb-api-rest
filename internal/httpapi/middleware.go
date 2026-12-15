package httpapi

import (
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/bureau14/qdb-api-rest/internal/observe"
)

// requestIDHeader is the id clients and load balancers propagate. The
// server honors it inbound and always echoes it back.
const requestIDHeader = "X-Request-Id"

// maxRequestIDLen bounds what an untrusted header may inject into logs.
const maxRequestIDLen = 128

// validRequestID accepts non-empty printable ASCII up to maxRequestIDLen.
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}
	return true
}

// newRequestID mints a time-ordered id when the client sent none.
func newRequestID() string {
	return uuid.NewV7().String()
}

// requestID returns the inbound id when acceptable, else a fresh one.
func requestID(r *http.Request) string {
	if id := r.Header.Get(requestIDHeader); validRequestID(id) {
		return id
	}
	return newRequestID()
}

// responseRecorder captures the status and the size for the access
// line. Unwrap keeps http.ResponseController (Flush, deadlines) working
// through it.
type responseRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (rec *responseRecorder) WriteHeader(code int) {
	rec.status = code
	rec.ResponseWriter.WriteHeader(code)
}

func (rec *responseRecorder) Write(p []byte) (int, error) {
	n, err := rec.ResponseWriter.Write(p)
	rec.bytes += int64(n)
	return n, err
}

func (rec *responseRecorder) Unwrap() http.ResponseWriter {
	return rec.ResponseWriter
}

// WithRequestLogging puts the request id on the request context and on
// the response, tags the context with the HTTP plane, and logs one access
// line when the handler ends, also when it aborts its response, so the
// log lines of one request can be joined on the id. The entry point wraps
// the composed router in it once.
func WithRequestLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := requestID(r)
		w.Header().Set(requestIDHeader, id)
		ctx := observe.WithPlane(observe.WithAttrs(r.Context(), observe.KeyRequestID, id), observe.PlaneHTTP)
		rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		// Go runs the deferred call also while the abort's panic unwinds,
		// and the panic then goes on to net/http, so an aborted response
		// gets its line under the status the handler wrote.
		defer func() {
			observe.Logger(ctx).InfoContext(ctx, "request",
				"method", r.Method, "path", r.URL.Path,
				"status", rec.status, "bytes", rec.bytes,
				"duration_ms", time.Since(start).Milliseconds())
		}()
		next.ServeHTTP(rec, r.WithContext(ctx))
	})
}

// withRequestMetrics records the duration of a data route under its
// method, its route and the status it answered, also when the handler
// aborts its response.
func withRequestMetrics(pattern string, next http.Handler) http.Handler {
	// The method and the route come from the registration's pattern, so
	// the label set is bounded where the raw path is not.
	method, route, _ := strings.Cut(pattern, " ")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		// The sample is taken in a defer, so an aborted response is recorded
		// under the status the handler wrote, as the access line is.
		defer func() {
			observe.MetricsFrom(r.Context()).ObserveRequest(method, route, rec.status, time.Since(start))
		}()
		next.ServeHTTP(rec, r)
	})
}

// handleData registers a data route on the mux under pattern, wrapped so
// its duration is recorded under the same pattern.
func handleData(mux *http.ServeMux, pattern string, h http.Handler) {
	mux.Handle(pattern, withRequestMetrics(pattern, h))
}
