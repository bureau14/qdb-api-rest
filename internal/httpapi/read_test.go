// This file holds the table reader's test helpers, its range test and
// the test of its where parameters.
// Its good path in every format is the round trip (roundtrip_test.go),
// and its error rows live in errors_test.go.
package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/bureau14/qdb-api-rest/internal/encoding"
	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/qdb"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/cluster"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/table"
)

// readTable gets the rows of the named table with the URL parameters
// and the headers.
func (s server) readTable(name, params string, headers map[string]string) *httptest.ResponseRecorder {
	return s.send(http.MethodGet, tablesPath+"/"+name+"/rows?"+params, "", headers)
}

// rangeParams renders the span of the table's rows as the start and end
// URL parameters, in RFC 3339 with nanoseconds as parseTime reads it.
func rangeParams(tbl table.Table) string {
	start, end := tbl.Range()
	return "start=" + url.QueryEscape(start.Format(time.RFC3339Nano)) + "&end=" + url.QueryEscape(end.Format(time.RFC3339Nano))
}

// directRead reads the named table over the cluster and encodes it with
// the encoder's stream path. The endpoint must answer the same bytes.
func (s server) directRead(t *rapid.T, e encoding.Encoder, name string, o qdb.ReadOptions) []byte {
	t.Helper()
	var buf bytes.Buffer
	err := s.c.Read(context.Background(), s.user, name, o, func(batches model.Batches) error {
		return e.EncodeStream(context.Background(), &buf, batches)
	})
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return buf.Bytes()
}

// TestReadTableRange checks on each cluster that a range that covers the
// table answers what the whole read answers, and that a range before the rows
// answers the schema alone. The reads rule JSON out, and the test checks that
// they get CSV.
func TestReadTableRange(t *testing.T) {
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		s := newServer(t, f)
		rapid.Check(t, func(rt *rapid.T) {
			tbl := table.Generate(rt)
			table.CreateAs(rt, s.c, s.user, tbl)
			// The test needs CSV for its header line, so it also checks here that
			// the route honours a zero weight. A server that ignores the weight
			// answers JSON.
			accept := encoding.JSONContentType + ";q=0, " + encoding.CSVContentType
			bearer := map[string]string{"Authorization": "Bearer " + s.token, "Accept": accept}
			whole := s.readTable(tbl.Name, "", bearer)
			if ct := whole.Header().Get("Content-Type"); ct != encoding.CSVContentType {
				rt.Fatalf("Content-Type %q for Accept %q, want %q", ct, accept, encoding.CSVContentType)
			}
			covering := s.readTable(tbl.Name, "start=2020-01-01T00:00:00Z&end=2100-01-01T00:00:00Z", bearer)
			if covering.Code != http.StatusOK || !bytes.Equal(covering.Body.Bytes(), whole.Body.Bytes()) {
				rt.Fatalf("covering range: status %d: %s", covering.Code, covering.Body.String())
			}
			before := s.readTable(tbl.Name, "start=2000-01-01T00:00:00Z&end=2000-01-02T00:00:00Z", bearer)
			header := whole.Body.Bytes()[:bytes.IndexByte(whole.Body.Bytes(), '\n')+1]
			if before.Code != http.StatusOK || !bytes.Equal(before.Body.Bytes(), header) {
				rt.Fatalf("range before the rows: status %d: %q, want the header alone", before.Code, before.Body.String())
			}
		})
	})
}

// TestReadOptionsWhereAnswersSortedPairs checks that drawn where pairs in
// a raw query, in a drawn order and beside the other parameters, come back
// as ReadOptions.Where sorted by column, with their values unescaped.
func TestReadOptionsWhereAnswersSortedPairs(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// The pattern takes `$`, so a drawn column can look like $table,
		// which parseWhere passes on like any other name.
		cols := rapid.SliceOfNDistinct(rapid.StringMatching(`[a-z0-9_$]{1,8}`), 1, 6, rapid.ID).Draw(rt, "columns")
		want := make([]qdb.ColumnEquals, len(cols))
		for i, c := range cols {
			// A value may hold & and =, so a pairing that split on either
			// would pair a column with the wrong value.
			want[i] = qdb.ColumnEquals{Column: c, Value: rapid.String().Draw(rt, "value")}
		}
		params := []string{"batch_size=4096", "columns=c0"}
		for _, p := range want {
			params = append(params, "where."+url.QueryEscape(p.Column)+"="+url.QueryEscape(p.Value))
		}
		params = rapid.Permutation(params).Draw(rt, "order")
		o, err := readOptions(strings.Join(params, "&"))
		if err != nil {
			rt.Fatalf("readOptions: %v", err)
		}
		slices.SortFunc(want, func(a, b qdb.ColumnEquals) int { return strings.Compare(a.Column, b.Column) })
		if !slices.Equal(o.Where, want) {
			rt.Fatalf("where %v, want %v", o.Where, want)
		}
	})
}
