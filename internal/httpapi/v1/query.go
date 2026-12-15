package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/bureau14/qdb-api-rest/internal/encoding"
	"github.com/bureau14/qdb-api-rest/internal/httpapi"
	"github.com/bureau14/qdb-api-rest/internal/observe"
)

// v1Query is the old server's query body.
type v1Query struct {
	Query string `json:"query"`
}

// v2QueryPath, v2FindPath and v2SessionPath are the v2 endpoints the v1
// query calls.
const (
	v2QueryPath   = "/api/v2/query"
	v2FindPath    = "/api/v2/find"
	v2SessionPath = "/api/v2/session"
)

// callV2 sends the text body to the v2 path with the method, under the
// token, asking for the media type, and answers the recorded response. A
// v2 handler that aborts its response answers as a recorded 500 without a
// body.
func callV2(ctx context.Context, v2 http.Handler, method, path, token, accept string, body []byte) (rec *httptest.ResponseRecorder) {
	// The v2 query aborts with http.ErrAbortHandler when its stream fails
	// after the first byte. v1 has written nothing to its own client yet,
	// so it answers the abort as a 500, which writeV2Failure turns into
	// 500 {"message"}.
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		// Any other panic is a defect, and net/http logs it.
		if v != http.ErrAbortHandler {
			panic(v)
		}
		rec = httptest.NewRecorder()
		rec.WriteHeader(http.StatusInternalServerError)
	}()
	rec = httptest.NewRecorder()
	// The inner request carries the outer context, because the v2 handler
	// reads the logger, the cluster and the keychain from it.
	in, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		// Unreachable, because the method and the paths are constants.
		rec.WriteHeader(http.StatusInternalServerError)
		return rec
	}
	// No Accept-Encoding, because the v1 route decodes the v2 answer and
	// compresses only the body it writes itself.
	in.Header.Set("Content-Type", "text/plain")
	in.Header.Set("Accept", accept)
	in.Header.Set("Authorization", "Bearer "+token)
	v2.ServeHTTP(rec, in)
	return rec
}

// callAuthorized calls the v2 path with the method under each token in
// turn and answers the first response that is not 401, or the last 401.
func callAuthorized(ctx context.Context, v2 http.Handler, tokens []string, method, path, accept string, body []byte) *httptest.ResponseRecorder {
	var rec *httptest.ResponseRecorder
	for _, t := range tokens {
		rec = callV2(ctx, v2, method, path, t, accept, body)
		// A 401 answers before the cluster runs anything, so the next token
		// runs the query once.
		if rec.Code != http.StatusUnauthorized {
			return rec
		}
	}
	return rec
}

// writeV2Failure answers a v2 failure in the old server's shape: 401 as
// {"code","message"}, 400 and 413 as 400 {"message"}, and anything else
// as 500 {"message"}. The message is the problem's detail. It answers the
// status written.
func writeV2Failure(w http.ResponseWriter, rec *httptest.ResponseRecorder) int {
	var problem struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &problem) != nil || problem.Detail == "" {
		problem.Detail = http.StatusText(rec.Code)
	}
	switch rec.Code {
	case http.StatusUnauthorized:
		writeV1JSON(w, rec.Code, v1AuthError{Code: rec.Code, Message: problem.Detail})
		return rec.Code
	// A v2 413 means the decoded query text grew past the v2 cap, as
	// invalid UTF-8 does, because each invalid byte decodes to the 3 bytes
	// of U+FFFD. That is the caller's error, so v1 answers it as a v2 400.
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		writeV1JSON(w, http.StatusBadRequest, v1Error{Message: problem.Detail})
		return http.StatusBadRequest
	default:
		// 503 is 500, because the old server answered 500 when it could not
		// lease a session.
		writeV1JSON(w, http.StatusInternalServerError, v1Error{Message: problem.Detail})
		return http.StatusInternalServerError
	}
}

// readFindTables reads the v2 find's {"entries"} into the old find's
// body: one table per name, with columns null.
func readFindTables(r io.Reader) (v1Tables, error) {
	var found struct {
		Entries []string `json:"entries"`
	}
	if err := json.NewDecoder(r).Decode(&found); err != nil {
		return v1Tables{}, err
	}
	tables := make([]v1Table, len(found.Entries))
	for i, name := range found.Entries {
		tables[i] = v1Table{Name: name}
	}
	return v1Tables{Tables: tables}, nil
}

// v1BodyError is the old server's answer to a query body it refused.
type v1BodyError struct {
	status int
	body   v1AuthError
}

// readQuery reads and decodes the v1 query body. It answers the old
// server's error for a body over the cap, an unreadable, empty or
// undecodable body, and writes nothing.
func readQuery(w http.ResponseWriter, r *http.Request) (v1Query, *v1BodyError) {
	// The body is read under any Content-Type, as the v1 login reads it.
	// The cap bounds the raw body. A query text that decodes past it meets
	// the v2 cap, and writeV2Failure answers the v2 413 with 400
	// {"message"}.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpapi.MaxBodyBytes))
	// The read fails on a body over the cap as on any unreadable body.
	// Both answer 400 with code 400, which the old server answered for a
	// body it could not read.
	if err != nil {
		return v1Query{}, &v1BodyError{http.StatusBadRequest, v1AuthError{Code: http.StatusBadRequest, Message: err.Error()}}
	}
	// 422 with code 602 is the old server's required-body error.
	if len(body) == 0 {
		return v1Query{}, &v1BodyError{http.StatusUnprocessableEntity, v1AuthError{Code: 602, Message: "query in body is required"}}
	}
	// 400 with code 400 is the old server's parse error, and a bare string
	// is one.
	var q v1Query
	if err := json.Unmarshal(body, &q); err != nil {
		return v1Query{}, &v1BodyError{http.StatusBadRequest, v1AuthError{Code: http.StatusBadRequest, Message: err.Error()}}
	}
	return q, nil
}

// answerQuery runs the v1 request, writes its answer, and answers the
// status written.
func answerQuery(w http.ResponseWriter, r *http.Request, v2 http.Handler) int {
	// The handler answers in the old server's order of checks. The old
	// server authenticated before it bound the body, so a refused token
	// outranks a refused body.
	//
	// 1. We take the tokens, and answer 401 when there are none.
	// 2. We read the body and decode {"query"}. A refused body waits for
	//    the token's verdict, which v1 asks of the v2 session route,
	//    because that route verifies the token and calls no cluster. A 401
	//    there answers 401, and anything else answers the body's error.
	// 3. We call the v2 find for a find query, or the v2 query for Arrow,
	//    and answer a v2 failure in the old shapes.
	// 4. We convert the answer into the old body.
	ctx := r.Context()

	// 1. take the tokens
	tokens := v1Tokens(r)
	if len(tokens) == 0 {
		writeV1JSON(w, http.StatusUnauthorized, v1AuthError{Code: http.StatusUnauthorized, Message: unauthenticated})
		return http.StatusUnauthorized
	}

	// 2. read the body
	q, refused := readQuery(w, r)
	if refused != nil {
		if rec := callAuthorized(ctx, v2, tokens, http.MethodGet, v2SessionPath, encoding.JSONContentType, nil); rec.Code == http.StatusUnauthorized {
			return writeV2Failure(w, rec)
		}
		writeV1JSON(w, refused.status, refused.body)
		return refused.status
	}

	// 3. call v2
	// The prefix is raw and case-sensitive, as the old server matched it,
	// so leading whitespace or FIND reaches the native engine.
	path, accept, convert := v2QueryPath, encoding.ArrowContentType, readV1Tables
	if strings.HasPrefix(q.Query, "find") {
		path, accept, convert = v2FindPath, encoding.JSONContentType, readFindTables
	}
	rec := callAuthorized(ctx, v2, tokens, http.MethodPost, path, accept, []byte(q.Query))
	if rec.Code != http.StatusOK {
		return writeV2Failure(w, rec)
	}

	// 4. convert the answer
	tables, err := convert(rec.Body)
	if err != nil {
		// convert fails on a column type readV1Tables cannot write or on a
		// find answer it cannot decode. Both are failures of this process,
		// which v2 also answers 500.
		writeV1JSON(w, http.StatusInternalServerError, v1Error{Message: err.Error()})
		return http.StatusInternalServerError
	}
	writeV1JSON(w, http.StatusOK, tables)
	return http.StatusOK
}

// queryHandler answers the old server's query through the v2 query, or
// through the v2 find for a query that begins with find. It answers the
// old {"tables"} body, and every failure in the old server's shapes.
// route is the path the request duration is recorded under.
func queryHandler(v2 http.Handler, route string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		status := answerQuery(w, r, v2)
		// The v2 route records under its own path, so one v1 request counts
		// once under each.
		observe.MetricsFrom(r.Context()).ObserveRequest(http.MethodPost, route, status, time.Since(start))
	})
}
