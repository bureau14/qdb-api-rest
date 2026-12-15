package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bureau14/qdb-api-rest/internal/observe"
)

// serve runs one request through WithRequestLogging over handler and
// returns the response plus every JSON log record written.
func serve(t *testing.T, handler http.HandlerFunc, header string) (*httptest.ResponseRecorder, []map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	ctx := observe.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&buf, nil)))
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/x", nil)
	if header != "" {
		req.Header.Set(requestIDHeader, header)
	}
	resp := httptest.NewRecorder()
	WithRequestLogging(handler).ServeHTTP(resp, req)
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		records = append(records, rec)
	}
	return resp, records
}

func TestRequestIDEchoedAndLogged(t *testing.T) {
	resp, records := serve(t, func(w http.ResponseWriter, r *http.Request) {
		observe.Logger(r.Context()).InfoContext(r.Context(), "inside")
		w.WriteHeader(http.StatusTeapot)
	}, "abc")
	if got := resp.Header().Get(requestIDHeader); got != "abc" {
		t.Errorf("echoed id = %q, want abc", got)
	}
	if len(records) != 2 {
		t.Fatalf("want handler line + access line, got %v", records)
	}
	for _, rec := range records {
		if rec[observe.KeyRequestID] != "abc" {
			t.Errorf("line lacks request id: %v", rec)
		}
	}
	if access := records[1]; access["msg"] != "request" || access["status"] != float64(http.StatusTeapot) {
		t.Errorf("access line wrong: %v", access)
	}
}

func TestRequestIDMintedWhenAbsentOrInvalid(t *testing.T) {
	noop := func(http.ResponseWriter, *http.Request) {}
	for _, header := range []string{"", strings.Repeat("x", maxRequestIDLen+1), "tab\there"} {
		resp, _ := serve(t, noop, header)
		if got := resp.Header().Get(requestIDHeader); got == "" || got == header {
			t.Errorf("header %q: minted id = %q", header, got)
		}
	}
}

func TestRecorderPreservesFlush(t *testing.T) {
	serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush through recorder: %v", err)
		}
	}, "")
}

// TestAbortedResponseBreaksReadAndKeepsAccessLine checks what a client
// and the access log see of a response that endStream aborts after its
// first byte, for a stream that failed on its own and for one whose
// caller's context ended.
func TestAbortedResponseBreaksReadAndKeepsAccessLine(t *testing.T) {
	// A payload larger than net/http's 2048-byte response buffer puts the
	// status line on the wire, so the client's failure comes from the body.
	payload := bytes.Repeat([]byte("x"), 1<<16)
	cases := map[string]func(context.Context) context.Context{
		"stream failed": func(ctx context.Context) context.Context { return ctx },
		// A cancelled context stands in for a client that half-closed its
		// connection and still reads the body.
		"caller's context ended": func(ctx context.Context) context.Context {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx
		},
	}
	for name, streamCtx := range cases {
		t.Run(name, func(t *testing.T) {
			h := WithRequestLogging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(payload)
				endStream(streamCtx(r.Context()), w, observe.FormatJSON, int64(len(payload)), 0, errors.New("stream failed"))
			}))
			srv := httptest.NewUnstartedServer(h)
			// The base context carries the logger and the metrics, because
			// WithRequestLogging and endStream read them from the request
			// context.
			var buf bytes.Buffer
			ctx := observe.WithLogger(observeContext(), slog.New(slog.NewJSONHandler(&buf, nil)))
			srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
			srv.Start()

			resp, err := http.Get(srv.URL)
			if err != nil {
				t.Fatalf("the status line did not reach the client: %v", err)
			}
			if _, err := io.ReadAll(resp.Body); err == nil {
				t.Error("the client read the aborted response as complete")
			}
			_ = resp.Body.Close()
			// Close waits for the handler to end, so the access line is in
			// the buffer before the test reads it.
			srv.Close()
			var access map[string]any
			for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
				var rec map[string]any
				if json.Unmarshal(line, &rec) == nil && rec["msg"] == "request" {
					access = rec
				}
			}
			// The handler wrote no status, so the line carries the 200 that
			// responseRecorder starts at, which is also the status net/http
			// sent.
			if access == nil || access["status"] != float64(http.StatusOK) {
				t.Errorf("access line of the aborted request: %v", access)
			}
		})
	}
}
