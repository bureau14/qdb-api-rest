// The error rows of the v2 routes form one table. Each row is a request,
// the status it must answer, and the challenge where the status carries
// one. Every row answers a problem body whose status repeats the status
// line and whose title is its standard text. The good path is the round
// trip (roundtrip_test.go).
package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	qdbapi "github.com/bureau14/qdb-api-go/v3"

	"github.com/bureau14/qdb-api-rest/internal/config"
	"github.com/bureau14/qdb-api-rest/internal/encoding"
	"github.com/bureau14/qdb-api-rest/internal/qdb"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/cluster"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/table"
)

// errorRow is one request and what it must answer.
type errorRow struct {
	method, path, body string
	headers            map[string]string
	status             int
	challenge          string // WWW-Authenticate, where the status has one
}

// withHeader is headers plus one more.
func withHeader(headers map[string]string, name, value string) map[string]string {
	out := maps.Clone(headers)
	out[name] = value
	return out
}

// sandboxReadPath returns the path to a file with verified contents.
// It fails the test if the handler's process cannot write or read the file.
func sandboxReadPath(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "sandbox-read.txt")
	const contents = "DuckDB sandbox file fixture\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	// The handler runs in this process, so this read proves the file
	// would be available without DuckDB's filesystem policy.
	if got, err := os.ReadFile(path); err != nil || string(got) != contents {
		t.Fatalf("read sandbox fixture: got %q, want %q (%v)", got, contents, err)
	}
	return path
}

// TestErrorRows checks the status, challenge and problem body on both
// clusters. The DuckDB sandbox rows also check the policy denial in the
// problem detail.
func TestErrorRows(t *testing.T) {
	// The test exercises the v2 handler on both clusters. The secure
	// fixture adds the rows for anonymous clients.
	//
	//  1. Some reader and ingest requests need real tables to reach the error they exercise.
	//  2. The test prepares the requests and expected responses for the cluster.
	//     A sandbox row requires a DuckDB denial reason because unrelated failures can also return 400.
	//  3. One runner checks the HTTP problem shape for both groups of requests.

	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		// 1. create the fixture tables
		s := newServer(t, f)
		a := table.Table{Name: "qdbtest_errors_a", Columns: []table.Column{{Name: "c0", Type: qdbapi.TsColumnInt64}}}
		b := table.Table{Name: "qdbtest_errors_b", Columns: []table.Column{{Name: "c0", Type: qdbapi.TsColumnDouble}}}
		table.CreateAs(t, s.c, s.user, a)
		table.CreateAs(t, s.c, s.user, b)
		// 2. prepare requests and their expected responses
		bearer := map[string]string{"Authorization": "Bearer " + s.token}
		jsonBody := map[string]string{"Authorization": "Bearer " + s.token, "Content-Type": "application/json"}
		csvBody := map[string]string{"Authorization": "Bearer " + s.token, "Content-Type": encoding.CSVContentType}
		tagPath := func(name, tag string) string { return tablesPath + "/" + name + "/tags/" + tag }
		read := func(name, params string) string { return tablesPath + "/" + name + "/rows?" + params }
		ingest := func(params string) string { return rowsPath + "?" + params }
		csvHeader := "$table,$timestamp,c0\n"
		// The refresh rows need tokens the keychain mints: a refresh token
		// already expired, and the fixture's access token presented as one.
		expiredRefresh := mint(t, s.tk, "refresh", qdb.User{}, time.Now().Add(-time.Hour))
		refreshBearer := map[string]string{"Authorization": "Bearer " + mint(t, s.tk, "refresh", qdb.User{}, time.Now().Add(time.Hour))}
		refreshBody := func(token string) string { return `{"refresh_token":` + strconv.Quote(token) + `}` }
		rows := map[string]errorRow{
			// the refresh
			"refresh: text body":     {http.MethodPost, "/api/v2/auth/refresh", "x", map[string]string{"Content-Type": "text/plain"}, http.StatusUnsupportedMediaType, ""},
			"refresh: undecodable":   {http.MethodPost, "/api/v2/auth/refresh", `{"refresh_token":`, map[string]string{"Content-Type": "application/json"}, http.StatusBadRequest, ""},
			"refresh: garbage token": {http.MethodPost, "/api/v2/auth/refresh", refreshBody("nope"), map[string]string{"Content-Type": "application/json"}, http.StatusUnauthorized, `Bearer error="invalid_token"`},
			"refresh: expired":       {http.MethodPost, "/api/v2/auth/refresh", refreshBody(expiredRefresh), map[string]string{"Content-Type": "application/json"}, http.StatusUnauthorized, `Bearer error="invalid_token"`},
			"refresh: access token":  {http.MethodPost, "/api/v2/auth/refresh", refreshBody(s.token), map[string]string{"Content-Type": "application/json"}, http.StatusUnauthorized, `Bearer error="invalid_token"`},
			// the logout
			"logout: no token":      {http.MethodPost, "/api/v2/auth/logout", "", nil, http.StatusUnauthorized, "Bearer"},
			"logout: refresh token": {http.MethodPost, "/api/v2/auth/logout", "", refreshBearer, http.StatusUnauthorized, `Bearer error="invalid_token"`},
			// the session
			"session: no token":      {http.MethodGet, "/api/v2/session", "", nil, http.StatusUnauthorized, "Bearer"},
			"session: refresh token": {http.MethodGet, "/api/v2/session", "", refreshBearer, http.StatusUnauthorized, `Bearer error="invalid_token"`},
			// the query
			"query: invalid query": {http.MethodPost, "/api/v2/query", "NOT A QUERY", bearer, http.StatusBadRequest, ""},
			"query: json body":     {http.MethodPost, "/api/v2/query", `{"query":"SELECT 1"}`, jsonBody, http.StatusUnsupportedMediaType, ""},
			"query: no token":      {http.MethodPost, "/api/v2/query", "SELECT 1", nil, http.StatusUnauthorized, "Bearer"},
			"query: bad token":     {http.MethodPost, "/api/v2/query", "SELECT 1", map[string]string{"Authorization": "Bearer nope"}, http.StatusUnauthorized, `Bearer error="invalid_token"`},
			// the batch size, a whole number from model.BatchSize to
			// model.MaxBatchSize
			"query: batch_size empty":     {http.MethodPost, "/api/v2/query?batch_size=", "SELECT 1", bearer, http.StatusBadRequest, ""},
			"query: batch_size not whole": {http.MethodPost, "/api/v2/query?batch_size=4096.5", "SELECT 1", bearer, http.StatusBadRequest, ""},
			"query: batch_size too small": {http.MethodPost, "/api/v2/query?batch_size=2047", "SELECT 1", bearer, http.StatusBadRequest, ""},
			"query: batch_size too large": {http.MethodPost, "/api/v2/query?batch_size=65537", "SELECT 1", bearer, http.StatusBadRequest, ""},
			// the query on DuckDB. DuckDB's error arrives before the sink and is
			// 400. A list is a type no text encoder writes, so it is 500 before
			// the first byte. #sqlx is not the prefix, so the native engine
			// gets it whole and answers its parse error.
			"query: invalid #sql":          {http.MethodPost, "/api/v2/query", "#sql NOT A QUERY", bearer, http.StatusBadRequest, ""},
			"query: #sql unsupported type": {http.MethodPost, "/api/v2/query", "#sql SELECT [1]", bearer, http.StatusInternalServerError, ""},
			"query: #sqlx is native":       {http.MethodPost, "/api/v2/query", "#sqlx SELECT 1", bearer, http.StatusBadRequest, ""},
			// the tables
			"create: text body":               {http.MethodPost, tablesPath, `{}`, map[string]string{"Authorization": "Bearer " + s.token, "Content-Type": "text/plain"}, http.StatusUnsupportedMediaType, ""},
			"create: undecodable":             {http.MethodPost, tablesPath, `{"name":`, jsonBody, http.StatusBadRequest, ""},
			"create: no shard_size":           {http.MethodPost, tablesPath, `{"name":"qdbtest_err","columns":[{"name":"c","type":"int64"}]}`, jsonBody, http.StatusBadRequest, ""},
			"create: fractional shard_size":   {http.MethodPost, tablesPath, `{"name":"qdbtest_err","shard_size":1.5,"columns":[{"name":"c","type":"int64"}]}`, jsonBody, http.StatusBadRequest, ""},
			"create: shard_size out of range": {http.MethodPost, tablesPath, `{"name":"qdbtest_err","shard_size":9223372036854775807,"columns":[{"name":"c","type":"int64"}]}`, jsonBody, http.StatusBadRequest, ""},
			"create: unknown type":            {http.MethodPost, tablesPath, `{"name":"qdbtest_err","shard_size":1000,"columns":[{"name":"c","type":"count"}]}`, jsonBody, http.StatusBadRequest, ""},
			"create: symbol without symtable": {http.MethodPost, tablesPath, `{"name":"qdbtest_err","shard_size":1000,"columns":[{"name":"c","type":"symbol"}]}`, jsonBody, http.StatusBadRequest, ""},
			"create: symtable on a string":    {http.MethodPost, tablesPath, `{"name":"qdbtest_err","shard_size":1000,"columns":[{"name":"c","type":"string","symtable":"s"}]}`, jsonBody, http.StatusBadRequest, ""},
			"create: taken name":              {http.MethodPost, tablesPath, `{"name":"qdbtest_errors_a","shard_size":1000,"columns":[{"name":"c0","type":"int64"}]}`, jsonBody, http.StatusConflict, ""},
			"create: no token":                {http.MethodPost, tablesPath, `{}`, map[string]string{"Content-Type": "application/json"}, http.StatusUnauthorized, "Bearer"},
			"delete: no token":                {http.MethodDelete, tablesPath + "/qdbtest_err", "", nil, http.StatusUnauthorized, "Bearer"},
			"delete: no such table":           {http.MethodDelete, tablesPath + "/qdbtest_err", "", bearer, http.StatusNotFound, ""},
			// the table list and the table
			"list: no token":       {http.MethodGet, tablesPath, "", nil, http.StatusUnauthorized, "Bearer"},
			"table: no token":      {http.MethodGet, tablesPath + "/qdbtest_err", "", nil, http.StatusUnauthorized, "Bearer"},
			"table: no such table": {http.MethodGet, tablesPath + "/qdbtest_err", "", bearer, http.StatusNotFound, ""},
			// the tags
			"attach: no token":      {http.MethodPut, tagPath("qdbtest_err", "qdbtest_tag"), "", nil, http.StatusUnauthorized, "Bearer"},
			"attach: no such table": {http.MethodPut, tagPath("qdbtest_err", "qdbtest_tag"), "", bearer, http.StatusNotFound, ""},
			"detach: no such table": {http.MethodDelete, tagPath("qdbtest_err", "qdbtest_tag"), "", bearer, http.StatusNotFound, ""},
			"tagged: no token":      {http.MethodGet, tagsPath + "/qdbtest_tag", "", nil, http.StatusUnauthorized, "Bearer"},
			"tagged: no such tag":   {http.MethodGet, tagsPath + "/qdbtest_tag_none", "", bearer, http.StatusNotFound, ""},
			"tagged: quote in tag":  {http.MethodGet, tagsPath + "/qdbtest_a'b", "", bearer, http.StatusBadRequest, ""},
			// the find
			"find: no token":           {http.MethodPost, findPath, "find(tag='qdbtest_tag')", nil, http.StatusUnauthorized, "Bearer"},
			"find: json body":          {http.MethodPost, findPath, `{"query":"x"}`, jsonBody, http.StatusUnsupportedMediaType, ""},
			"find: invalid expression": {http.MethodPost, findPath, "find(", bearer, http.StatusBadRequest, ""},
			// the cluster. Port 1 is no endpoint of either test cluster, so the
			// node route refuses it before any connect.
			"cluster: no token":  {http.MethodGet, clusterPath, "", nil, http.StatusUnauthorized, "Bearer"},
			"node: no token":     {http.MethodGet, clusterPath + "/nodes/127.0.0.1:2836", "", nil, http.StatusUnauthorized, "Bearer"},
			"node: no such node": {http.MethodGet, clusterPath + "/nodes/127.0.0.1:1", "", bearer, http.StatusNotFound, ""},
			// the reader
			"read: no token":             {http.MethodGet, read(a.Name, ""), "", nil, http.StatusUnauthorized, "Bearer"},
			"read: no such table":        {http.MethodGet, read("qdbtest_read_none", ""), "", bearer, http.StatusNotFound, ""},
			"read: unparsable start":     {http.MethodGet, read(a.Name, "start=yesterday&end=2020-01-02T00:00:00Z"), "", bearer, http.StatusBadRequest, ""},
			"read: start alone":          {http.MethodGet, read(a.Name, "start=2020-01-01T00:00:00Z"), "", bearer, http.StatusBadRequest, ""},
			"read: end not after":        {http.MethodGet, read(a.Name, "start=2020-01-02T00:00:00Z&end=2020-01-01T00:00:00Z"), "", bearer, http.StatusBadRequest, ""},
			"read: unknown column":       {http.MethodGet, read(a.Name, "columns=nope"), "", bearer, http.StatusBadRequest, ""},
			"read: batch_size too small": {http.MethodGet, read(a.Name, "batch_size=2047"), "", bearer, http.StatusBadRequest, ""},
			"read: batch_size too large": {http.MethodGet, read(a.Name, "batch_size=65537"), "", bearer, http.StatusBadRequest, ""},
			// the ingest
			"ingest: no token":                 {http.MethodPost, ingest(""), csvHeader, map[string]string{"Content-Type": encoding.CSVContentType}, http.StatusUnauthorized, "Bearer"},
			"ingest: text body":                {http.MethodPost, ingest(""), csvHeader, withHeader(csvBody, "Content-Type", "text/plain"), http.StatusUnsupportedMediaType, ""},
			"ingest: unknown content-encoding": {http.MethodPost, ingest(""), csvHeader, withHeader(csvBody, "Content-Encoding", "br"), http.StatusUnsupportedMediaType, ""},
			"ingest: corrupt gzip":             {http.MethodPost, ingest(""), csvHeader, withHeader(csvBody, "Content-Encoding", "gzip"), http.StatusBadRequest, ""},
			"ingest: over the cap":             {http.MethodPost, ingest(""), csvHeader + strings.Repeat("qdbtest_errors_a,2020-01-01T00:00:00.000000000Z,1\n", maxIngestBytes/48+1), csvBody, http.StatusRequestEntityTooLarge, ""},
			"ingest: unknown push mode":        {http.MethodPost, ingest("push-mode=eventually"), csvHeader, csvBody, http.StatusBadRequest, ""},
			"ingest: unknown dedup mode":       {http.MethodPost, ingest("deduplication-mode=merge&deduplication-columns=c0"), csvHeader, csvBody, http.StatusBadRequest, ""},
			"ingest: dedup without columns":    {http.MethodPost, ingest("deduplication-mode=drop"), csvHeader, csvBody, http.StatusBadRequest, ""},
			"ingest: columns without a mode":   {http.MethodPost, ingest("deduplication-columns=c0"), csvHeader, csvBody, http.StatusBadRequest, ""},
			"ingest: no $table":                {http.MethodPost, ingest(""), "$timestamp,c0\n", csvBody, http.StatusBadRequest, ""},
			"ingest: no $timestamp":            {http.MethodPost, ingest(""), "$table,c0\n", csvBody, http.StatusBadRequest, ""},
			"ingest: unknown column":           {http.MethodPost, ingest(""), "$table,$timestamp,nope\nqdbtest_errors_a,2020-01-01T00:00:00Z,1\n", csvBody, http.StatusBadRequest, ""},
			"ingest: short record":             {http.MethodPost, ingest(""), csvHeader + "qdbtest_errors_a,2020-01-01T00:00:00Z\n", csvBody, http.StatusBadRequest, ""},
			"ingest: unparsable field":         {http.MethodPost, ingest(""), csvHeader + "qdbtest_errors_a,2020-01-01T00:00:00Z,one\n", csvBody, http.StatusBadRequest, ""},
			"ingest: empty $timestamp":         {http.MethodPost, ingest(""), csvHeader + "qdbtest_errors_a,,1\n", csvBody, http.StatusBadRequest, ""},
			"ingest: tables of differing type": {http.MethodPost, ingest(""), csvHeader + "qdbtest_errors_a,2020-01-01T00:00:00Z,1\nqdbtest_errors_b,2020-01-01T00:00:00Z,1\n", csvBody, http.StatusBadRequest, ""},
			"ingest: no such table":            {http.MethodPost, ingest(""), csvHeader + "qdbtest_errors_none,2020-01-01T00:00:00Z,1\n", csvBody, http.StatusNotFound, ""},
		}
		quoteSQLLiteral := func(value string) string {
			return "'" + strings.ReplaceAll(value, "'", "''") + "'"
		}
		sandboxDir := t.TempDir()
		readPath := quoteSQLLiteral(sandboxReadPath(t, sandboxDir))
		writePath := quoteSQLLiteral(filepath.Join(sandboxDir, "sandbox-write.csv"))
		attachPath := quoteSQLLiteral(filepath.Join(sandboxDir, "sandbox-attach.duckdb"))
		// The extension path keeps the operation local. A file-not-found error
		// fails the denial check, so the fixture needs no extension binary.
		extensionPath := quoteSQLLiteral(filepath.Join(sandboxDir, "sandbox_fixture.duckdb_extension"))
		// Each fixture URI names one local qdbd node.
		host, port, err := net.SplitHostPort(strings.TrimPrefix(f.Spec.URI, "qdb://"))
		if err != nil {
			t.Fatal(err)
		}
		// Each invocation gives the temporary secret its own name.
		secret := "sandbox_" + strings.ToLower(rand.Text())
		const fileDenied = "file system operations are disabled by configuration"
		const attachDenied = "Attaching Quasar databases is disabled through configuration"
		sandboxRows := []struct{ name, sql, reason string }{
			{"query: sandbox file read", "SELECT * FROM read_text(" + readPath + ")", fileDenied},
			{"query: sandbox file write", "COPY (SELECT 1) TO " + writePath, fileDenied},
			{"query: sandbox file attach", "ATTACH " + attachPath + " AS sandbox_file", fileDenied},
			// DuckDB checks filesystem access when it installs a local extension.
			{"query: sandbox extension install", "INSTALL " + extensionPath, fileDenied},
			{"query: sandbox extension load", "LOAD " + extensionPath, "Loading external extensions is disabled through configuration"},
			// qdb_rest belongs to the instance and names the secret used for the initial attach.
			{"query: sandbox attach with bootstrap secret", "ATTACH 'secret=qdb_rest' AS sandbox_bootstrap (TYPE quasar)", attachDenied},
			// A policy refusal at secret creation stops the batch. If the engine
			// accepts the secret, it must refuse the second catalog.
			{
				"query: sandbox attach with client secret",
				"CREATE TEMPORARY SECRET " + secret + " (TYPE quasar, HOST " + quoteSQLLiteral(host) + ", PORT " + quoteSQLLiteral(port) + "); " +
					"ATTACH " + quoteSQLLiteral("secret="+secret) + " AS sandbox_client (TYPE quasar)",
				attachDenied + "|Creating Quasar secrets is disabled through configuration",
			},
			{
				"query: sandbox memory limit", "SET memory_limit = '2 GiB'",
				`\bmemory_limit\b.*the configuration has been locked`,
			},
			{
				"query: sandbox Quasar pool limit", "SET GLOBAL quasar_max_pool_size = 200",
				`\bquasar_max_pool_size\b.*the configuration has been locked`,
			},
		}

		// The secure cluster refuses the anonymous user, and its login issues
		// no anonymous token, so the test mints one. Each data route answers
		// the refusal as an invalid token. These rows run on the secure
		// cluster only, because the insecure cluster accepts the anonymous
		// user.
		if f.Spec.Secured {
			anon := "Bearer " + mint(t, s.tk, "access", qdb.User{}, time.Now().Add(time.Hour))
			refused := `Bearer error="invalid_token"`
			anonCSV := map[string]string{"Authorization": anon, "Content-Type": encoding.CSVContentType}
			anonJSON := map[string]string{"Authorization": anon, "Content-Type": "application/json"}
			for name, row := range map[string]errorRow{
				"query: anonymous on the secure cluster":      {http.MethodPost, "/api/v2/query", "SELECT 1", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"query: #sql anonymous on the secure cluster": {http.MethodPost, "/api/v2/query", "#sql SELECT 1", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"read: anonymous on the secure cluster":       {http.MethodGet, read(a.Name, ""), "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"ingest: anonymous on the secure cluster":     {http.MethodPost, ingest(""), csvHeader + "qdbtest_errors_a,2020-01-01T00:00:00Z,1\n", anonCSV, http.StatusUnauthorized, refused},
				"create: anonymous on the secure cluster":     {http.MethodPost, tablesPath, `{"name":"qdbtest_err","shard_size":1000,"columns":[{"name":"c","type":"int64"}]}`, anonJSON, http.StatusUnauthorized, refused},
				"delete: anonymous on the secure cluster":     {http.MethodDelete, tablesPath + "/" + a.Name, "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"list: anonymous on the secure cluster":       {http.MethodGet, tablesPath, "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"table: anonymous on the secure cluster":      {http.MethodGet, tablesPath + "/" + a.Name, "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"attach: anonymous on the secure cluster":     {http.MethodPut, tagPath(a.Name, "qdbtest_tag"), "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"detach: anonymous on the secure cluster":     {http.MethodDelete, tagPath(a.Name, "qdbtest_tag"), "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"tagged: anonymous on the secure cluster":     {http.MethodGet, tagsPath + "/qdbtest_tag", "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"find: anonymous on the secure cluster":       {http.MethodPost, findPath, "find(tag='qdbtest_tag')", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"cluster: anonymous on the secure cluster":    {http.MethodGet, clusterPath, "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
				"node: anonymous on the secure cluster":       {http.MethodGet, clusterPath + "/nodes/127.0.0.1:2838", "", map[string]string{"Authorization": anon}, http.StatusUnauthorized, refused},
			} {
				rows[name] = row
			}
		}
		// 3. run each request and check its problem body
		checkRow := func(name string, tc errorRow, policyDenial *regexp.Regexp) {
			resp := s.send(tc.method, tc.path, tc.body, tc.headers)
			if resp.Code != tc.status {
				t.Errorf("%s: status %d, want %d: %s", name, resp.Code, tc.status, resp.Body.String())
			}
			if got := resp.Header().Get("WWW-Authenticate"); got != tc.challenge {
				t.Errorf("%s: WWW-Authenticate = %q, want %q", name, got, tc.challenge)
			}
			var p problem
			if err := json.Unmarshal(resp.Body.Bytes(), &p); err != nil || p.Status != tc.status || p.Title != http.StatusText(tc.status) {
				t.Errorf("%s: problem body %s (%v)", name, resp.Body.String(), err)
			}
			if policyDenial != nil && !policyDenial.MatchString(p.Detail) {
				t.Errorf("%s: problem detail %q, want pattern %q", name, p.Detail, policyDenial)
			}
		}
		for name, tc := range rows {
			checkRow(name, tc, nil)
		}
		for _, tc := range sandboxRows {
			row := errorRow{http.MethodPost, "/api/v2/query", "#sql " + tc.sql, bearer, http.StatusBadRequest, ""}
			checkRow(tc.name, row, regexp.MustCompile(tc.reason))
		}
	})
}

// TestDuckDBInstanceLimit: on each cluster, with duckdb.max_instances at
// one, a DuckDB call as the cluster's user opens the only instance, and
// a call as a second user answers 503 with the eviction tick as its
// Retry-After. It needs a cluster with its own limit, so it is not a
// row of TestErrorRows.
func TestDuckDBInstanceLimit(t *testing.T) {
	cluster.EachWith(t, func(cfg *config.Config) { cfg.DuckDB.MaxInstances = 1 }, func(t *testing.T, f cluster.Fixture) {
		s := newServer(t, f)
		// 1. The cluster's user opens the only instance. The query selects a
		//    string, because the encoders write strings.
		if resp := s.post("/api/v2/query", "#sql SELECT 'a' AS s", map[string]string{"Authorization": "Bearer " + s.token}); resp.Code != http.StatusOK {
			t.Fatalf("first user: status %d: %s", resp.Code, resp.Body.String())
		}
		// 2. The cap is checked before the second user's instance opens, so
		//    the second user needs no credential the cluster accepts, and the
		//    call hits the cap on either cluster.
		other := mint(t, s.tk, "access", qdb.User{Username: "qdbtest_other"}, time.Now().Add(time.Hour))
		resp := s.post("/api/v2/query", "#sql SELECT 'a' AS s", map[string]string{"Authorization": "Bearer " + other})
		if resp.Code != http.StatusServiceUnavailable || resp.Header().Get("Retry-After") != "10" {
			t.Fatalf("second user: status %d, Retry-After %q: %s", resp.Code, resp.Header().Get("Retry-After"), resp.Body.String())
		}
	})
}
