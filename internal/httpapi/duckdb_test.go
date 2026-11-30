// This file holds the DuckDB scalar test and builds the sandbox cases
// that TestErrorRows runs. The round trip covers other response formats.
package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bureau14/qdb-api-rest/internal/encoding"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/cluster"
)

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

type sandboxErrorRow struct {
	name    string
	request errorRow
	denial  *regexp.Regexp
}

// duckDBSandboxRows returns authenticated requests and the policy errors
// they must produce on the fixture cluster.
func duckDBSandboxRows(t *testing.T, f cluster.Fixture, bearer map[string]string) []sandboxErrorRow {
	// A bad request can also mean a SQL or fixture error. Each case names
	// the policy denial that proves the statement reached the restriction.
	//
	//  1. Prepare disposable paths so filesystem operations stay in the fixture.
	//  2. Use the fixture node and a fresh secret name for the additional catalog.
	//  3. Pair each request with the policy error it exercises.

	t.Helper()
	quoteLiteral := func(value string) string {
		return "'" + strings.ReplaceAll(value, "'", "''") + "'"
	}
	// 1. prepare disposable paths
	dir := t.TempDir()
	readPath := quoteLiteral(sandboxReadPath(t, dir))
	writePath := quoteLiteral(filepath.Join(dir, "sandbox-write.csv"))
	attachPath := quoteLiteral(filepath.Join(dir, "sandbox-attach.duckdb"))
	// A local extension path keeps both requests on the fixture filesystem.
	// A missing-file error fails the denial check.
	extensionPath := quoteLiteral(filepath.Join(dir, "sandbox_fixture.duckdb_extension"))

	// 2. use the fixture node and a fresh secret
	host, port, err := net.SplitHostPort(strings.TrimPrefix(f.Spec.URI, "qdb://"))
	if err != nil {
		t.Fatal(err)
	}
	secret := "sandbox_" + strings.ToLower(rand.Text())

	// 3. pair each request with its policy error
	deniedQuery := func(name, sql, reason string) sandboxErrorRow {
		return sandboxErrorRow{
			name:    "query: sandbox " + name,
			request: errorRow{http.MethodPost, "/api/v2/query", "#sql " + sql, bearer, http.StatusBadRequest, ""},
			denial:  regexp.MustCompile(reason),
		}
	}
	const fileDenied = "file system operations are disabled by configuration"
	const attachDenied = "Attaching Quasar databases is disabled through configuration"
	return []sandboxErrorRow{
		deniedQuery("file read", "SELECT * FROM read_text("+readPath+")", fileDenied),
		deniedQuery("file write", "COPY (SELECT 1) TO "+writePath, fileDenied),
		deniedQuery("file attach", "ATTACH "+attachPath+" AS sandbox_file", fileDenied),
		// DuckDB checks filesystem access when it installs a local extension.
		deniedQuery("extension install", "INSTALL "+extensionPath, fileDenied),
		deniedQuery("extension load", "LOAD "+extensionPath, "Loading external extensions is disabled through configuration"),
		// qdb_rest is the instance's secret for the initial attach.
		deniedQuery("attach with bootstrap secret", "ATTACH 'secret=qdb_rest' AS sandbox_bootstrap (TYPE quasar)", attachDenied),
		// A policy refusal at secret creation stops the batch. If the engine
		// accepts the secret, it must refuse the second catalog.
		deniedQuery("attach with client secret",
			"CREATE TEMPORARY SECRET "+secret+" (TYPE quasar, HOST "+quoteLiteral(host)+", PORT "+quoteLiteral(port)+"); "+
				"ATTACH "+quoteLiteral("secret="+secret)+" AS sandbox_client (TYPE quasar)",
			attachDenied+"|Creating Quasar secrets is disabled through configuration"),
		deniedQuery("memory limit", "SET memory_limit = '2 GiB'", `\bmemory_limit\b.*the configuration has been locked`),
		deniedQuery("Quasar pool limit", "SET GLOBAL quasar_max_pool_size = 200", `\bquasar_max_pool_size\b.*the configuration has been locked`),
	}
}

// TestDuckDBScalars: on each cluster, a #sql query of one row with
// every DuckDB scalar answers JSON that names each column by its Arrow
// type and writes each cell as the encoders write it. It proves that
// DuckDB answers types the encoders write, under the type names the
// encoders use.
func TestDuckDBScalars(t *testing.T) {
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		s := newServer(t, f)

		// 1. The query casts one literal to each type. NULL stands alone,
		// because DuckDB keeps a bare NULL in its NULL type, which arrives
		// as Arrow's null type.
		want := []struct{ expr, word, cell string }{
			{"1::TINYINT", "int8", "1"},
			{"1::SMALLINT", "int16", "1"},
			{"1", "int32", "1"},
			{"1::UTINYINT", "uint8", "1"},
			{"1::USMALLINT", "uint16", "1"},
			{"1::UINTEGER", "uint32", "1"},
			{"1::UBIGINT", "uint64", "1"},
			{"1.5::FLOAT", "float32", "1.5"},
			{"sum(1)", "decimal", "1"},
			{"1.50::DECIMAL(5,2)", "decimal", "1.50"},
			{"true", "bool", "true"},
			{"DATE '2026-06-11'", "date32", `"2026-06-11"`},
			{"TIME '24:00:00'", "time64", `"24:00:00.000000000"`},
			{"NULL", "null", "null"},
		}
		exprs := make([]string, len(want))
		for i, w := range want {
			exprs[i] = fmt.Sprintf("%s AS c%d", w.expr, i)
		}
		resp := s.post("/api/v2/query", "#sql SELECT "+strings.Join(exprs, ", "), map[string]string{"Authorization": "Bearer " + s.token})

		// 2. The answer is 200 in JSON.
		if resp.Code != http.StatusOK {
			t.Fatalf("status %d: %s", resp.Code, resp.Body.String())
		}
		if ct := resp.Header().Get("Content-Type"); ct != encoding.JSONContentType {
			t.Fatalf("Content-Type = %q", ct)
		}

		// 3. The query endpoint streams, so the body is an array of results,
		// here one result of one row.
		var body []struct {
			Columns []struct {
				Name string
				Type string
				Data []json.RawMessage
			}
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v", resp.Body.String(), err)
		}
		if len(body) != 1 || len(body[0].Columns) != len(want) {
			t.Fatalf("want one result of %d columns: %s", len(want), resp.Body.String())
		}

		// 4. Each column carries its Arrow word and its cell in the encoders'
		// text.
		for i, c := range body[0].Columns {
			if c.Type != want[i].word || len(c.Data) != 1 || string(c.Data[0]) != want[i].cell {
				t.Errorf("%s: type %q data %s, want type %q data [%s]", want[i].expr, c.Type, c.Data, want[i].word, want[i].cell)
			}
		}
	})
}
