// The DuckDB tests run against the live qdbd fixture. A generated table,
// read through qdb.<name> on an instance attached as the cluster's user,
// answers the rows that were written. This is an external test package,
// because the table fixture imports internal/qdb, which imports
// internal/olap.
package olap_test

import (
	"context"
	"errors"
	"iter"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	qdbapi "github.com/bureau14/qdb-api-go/v3"
	"github.com/duckdb/duckdb-go/v2"
	"pgregory.net/rapid"

	"github.com/bureau14/qdb-api-rest/internal/config"
	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/olap"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/cluster"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/table"
)

func init() { qdbapi.SetLogger(&qdbapi.NilLogger{}) }

// hostPort splits a single-node qdb:// URI into the host and the port
// an attach takes.
func hostPort(t *testing.T, uri string) (string, string) {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

// open opens an instance with the fixture's configuration and the
// credentials, and closes it when the test ends. The fixture's Config is
// the one copy of the test binding, so the olap tests open with the
// duckdb and cluster blocks every other test runs under.
func open(t *testing.T, f cluster.Fixture, c olap.Credentials) *olap.Instance {
	t.Helper()
	cfg := f.Spec.Config(t)
	in, err := olap.Open(context.Background(), cfg.DuckDB, cfg.Cluster, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := in.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return in
}

// credentialsOf is what an instance attaches with as the fixture's user:
// the host and port of the cluster URI, and on the secure cluster the
// user's credentials and the cluster public key.
func credentialsOf(t *testing.T, f cluster.Fixture) olap.Credentials {
	t.Helper()
	host, port := hostPort(t, f.Spec.URI)
	creds := olap.Credentials{Host: host, Port: port}
	if !f.Spec.Secured {
		return creds
	}
	pub, err := os.ReadFile(f.Spec.PublicKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	creds.Username, creds.SecretKey = f.User.Username, f.User.SecretKey
	creds.ClusterPublicKey = strings.TrimSpace(string(pub))
	return creds
}

// TestInstancePolicy checks the policy settings visible to a client query
// after the setup connection closes.
func TestInstancePolicy(t *testing.T) {
	// A client query opens a new connection after Open closes the setup
	// connection. The settings have to hold on that new connection.
	//
	//  1. Open the instance and project each policy setting in one query.
	//  2. Check the result shape and match each column with its setting.
	//  3. Require one row across the whole result to catch missing or duplicate batches.

	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		// 1. open the instance and project each setting
		in := open(t, f, credentialsOf(t, f))
		// INSTALL and LOAD can fail on external access alone. Check each
		// policy setting directly.
		settings := []struct {
			name string
			want bool
		}{
			{"enable_external_access", false},
			{"autoinstall_known_extensions", false},
			{"autoload_known_extensions", false},
			{"allow_community_extensions", false},
			{"lock_configuration", true},
		}
		exprs := make([]string, len(settings))
		for i, setting := range settings {
			exprs[i] = "current_setting('" + setting.name + "')"
		}
		// 2. check the result shape and match each column
		var rows int64
		err := in.Query(t.Context(), "SELECT "+strings.Join(exprs, ", "), func(seq iter.Seq2[arrow.RecordBatch, error]) error {
			for rec, err := range seq {
				if err != nil {
					return err
				}
				// SELECT has no FROM clause, so it produces one row with
				// one column per current_setting expression.
				if rec.NumRows() != 1 || rec.NumCols() != int64(len(settings)) {
					t.Fatalf("settings result has %d rows and %d columns", rec.NumRows(), rec.NumCols())
				}
				rows += rec.NumRows()
				for i, setting := range settings {
					// The projection follows settings order. A null or a
					// non-boolean value cannot confirm the configured flag.
					col, ok := rec.Column(i).(*array.Boolean)
					if !ok || col.IsNull(0) || col.Value(0) != setting.want {
						t.Errorf("%s = %v, want %t", setting.name, rec.Column(i), setting.want)
					}
				}
			}
			return nil
		})
		// 3. require one row across the whole result
		if err != nil || rows != 1 {
			t.Fatalf("settings query returned %d rows, want 1: %v", rows, err)
		}
	})
}

// ignore is a sink that reads no batch. DuckDB runs the whole query before the
// sink, so a failing query still returns its error.
func ignore(model.Batches) error { return nil }

// textOf runs a query that answers one value on the user's instance and
// returns the value as text.
func textOf(t *testing.T, f cluster.Fixture, q string) (string, error) {
	t.Helper()
	var text string
	err := f.Cluster.Duck(t.Context(), f.User, q, func(batches model.Batches) error {
		for rec, err := range batches {
			if err != nil {
				return err
			}
			// The text lies in the batch's memory, which is freed after the
			// loop.
			text = strings.Clone(rec.Column(0).ValueStr(0))
		}
		return nil
	})
	return text, err
}

// maxSpillSizeQuery reads the maximum spill size that an instance runs under.
const maxSpillSizeQuery = "SELECT current_setting('max_temp_directory_size')"

// spillingSort answers 4000000. The row numbers depend on the order, so
// DuckDB has to sort all rows to answer their maximum. The hash gives an order
// that differs from the one range produces. The query is fixed, because a
// generator would not draw one that exceeds the memory limit.
const spillingSort = "SELECT max(n) FROM (SELECT row_number() OVER (ORDER BY hash(r)) n FROM range(4000000) t(r))"

// limitMemory leaves an instance too little memory for spillingSort, which
// then runs only when DuckDB can spill.
func limitMemory(cfg *config.Config) {
	// The two values belong together. The sort was tried on one thread, where
	// it runs out of this much memory without a spill directory and completes
	// with one.
	cfg.DuckDB.MemoryLimit = 64_000_000
	cfg.DuckDB.Threads = 1
}

// TestSpillNeedsOnlyDirectory checks that an instance with a spill directory
// and a spill size of 0 spills under DuckDB's own cap, and that an instance
// without a spill directory does not spill.
func TestSpillNeedsOnlyDirectory(t *testing.T) {
	t.Run("directory, no size", func(t *testing.T) {
		edit := func(cfg *config.Config) {
			limitMemory(cfg)
			cfg.DuckDB.SpillDirectory = t.TempDir()
			cfg.DuckDB.MaxSpillSize = 0
		}
		cluster.EachWith(t, edit, func(t *testing.T, f cluster.Fixture) {
			// The size is read before the sort, because DuckDB answers its
			// default as a number of bytes after the first spill.
			if maxSpillSize, err := textOf(t, f, maxSpillSizeQuery); err != nil || maxSpillSize != "90% of available disk space" {
				t.Errorf("maximum spill size = %q (%v), want DuckDB's default", maxSpillSize, err)
			}
			if rows, err := textOf(t, f, spillingSort); err != nil || rows != "4000000" {
				t.Errorf("a query that spills = %q (%v), want 4000000", rows, err)
			}
		})
	})
	// This case also shows that the sort needs to spill.
	t.Run("no directory", func(t *testing.T) {
		cluster.EachWith(t, limitMemory, func(t *testing.T, f cluster.Fixture) {
			// The error has to be the memory limit, because a failed attach is
			// an error too.
			err := f.Cluster.Duck(t.Context(), f.User, spillingSort, ignore)
			var full *duckdb.Error
			if !errors.As(err, &full) || full.Type != duckdb.ErrorTypeOutOfMemory {
				t.Errorf("a query over the memory limit: %v, want an out of memory error", err)
			}
		})
	})
}

// TestSpillDirectoryIsolation checks that an instance spills under a spill
// directory that did not exist, under the configured maximum size, and that
// client SQL can neither read nor write there outside the subdirectory of its
// own user.
func TestSpillDirectoryIsolation(t *testing.T) {
	// EachWith calls edit for each cluster before it runs the test there, so
	// each cluster gets a directory of its own.
	var root string
	edit := func(cfg *config.Config) {
		limitMemory(cfg)
		root = filepath.Join(t.TempDir(), "spill")
		cfg.DuckDB.SpillDirectory = root
		// 1 GiB is ample room for the files of the sort below.
		cfg.DuckDB.MaxSpillSize = 1 << 30
	}
	cluster.EachWith(t, edit, func(t *testing.T, f cluster.Fixture) {
		// A size above 0 has to reach DuckDB, or the operator's limit would
		// have no effect.
		if maxSpillSize, err := textOf(t, f, maxSpillSizeQuery); err != nil || maxSpillSize != "1.0 GiB" {
			t.Errorf("maximum spill size = %q (%v), want the configured 1.0 GiB", maxSpillSize, err)
		}
		// The spill directory does not exist yet. The sort fails when the server
		// does not create it.
		if err := f.Cluster.Duck(t.Context(), f.User, spillingSort, ignore); err != nil {
			t.Fatalf("a query that spills: %v", err)
		}
		// DuckDB creates the user's subdirectory at the first spill, so without
		// it the query did not spill.
		if dirs, err := os.ReadDir(root); err != nil || len(dirs) != 1 {
			t.Fatalf("%s holds %v (%v), want one subdirectory", root, dirs, err)
		}
		// The spill files of another user would lie in such a subdirectory.
		other := filepath.Join(root, "other")
		if err := os.Mkdir(other, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(other, "planted"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		for name, q := range map[string]string{
			// A client does not know the hashed names, so it would search all
			// subdirectories.
			"read":  "SELECT content FROM read_blob('" + filepath.Join(root, "*", "*") + "')",
			"write": "COPY (SELECT 1) TO '" + filepath.Join(other, "written") + "'",
		} {
			// The error has to be the refusal, because a missing file is an
			// error too.
			err := f.Cluster.Duck(t.Context(), f.User, q, ignore)
			var denied *duckdb.Error
			if !errors.As(err, &denied) || denied.Type != duckdb.ErrorTypePermission {
				t.Errorf("%s outside the user's subdirectory: %v, want a permission error", name, err)
			}
		}
	})
}

// TestUnusableSpillDirectoryKeepsQueries checks that a query that does not
// spill still answers when the spill directory cannot be created.
func TestUnusableSpillDirectoryKeepsQueries(t *testing.T) {
	// A path below a regular file cannot be created on any platform or by any
	// user.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	edit := func(cfg *config.Config) {
		cfg.DuckDB.SpillDirectory = filepath.Join(file, "spill")
	}
	cluster.EachWith(t, edit, func(t *testing.T, f cluster.Fixture) {
		if err := f.Cluster.Duck(t.Context(), f.User, "SELECT 1", ignore); err != nil {
			t.Fatal(err)
		}
	})
}

// TestQueryReadsGeneratedTable: on each cluster, a generated table read
// through qdb.<name> on an instance attached as that cluster's user
// answers the rows written, and a statement DuckDB cannot parse fails
// before the sink runs.
func TestQueryReadsGeneratedTable(t *testing.T) {
	// 1. The insecure cluster runs as the anonymous user and the secure
	//    one as its test user, so the secure attach proves the secret's
	//    credentials.
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		// 2. One instance serves every iteration, because qdb-duck
		//    holds up to duckdb.quasar.max_pool_size qdbd sessions per attach
		//    and the test cluster punishes exhaustion.
		in := open(t, f, credentialsOf(t, f))
		rapid.Check(t, func(rt *rapid.T) {
			// 3. A generated table read back in $timestamp order. Its
			//    rows are few enough to fit in one DuckDB vector, so
			//    the result is one batch.
			tbl := table.Generate(rt)
			table.CreateAs(rt, f.Cluster, f.User, tbl)
			err := in.Query(context.Background(), tbl.SelectSQL(), func(seq iter.Seq2[arrow.RecordBatch, error]) error {
				for rec, err := range seq {
					if err != nil {
						return err
					}
					// 4. table.Check compares the batch with the rows
					//    written.
					table.Check(rt, tbl, rec)
				}
				return nil
			})
			if err != nil {
				rt.Fatal(err)
			}
		})
		// 5. A parse error arrives from Query, and the sink never
		//    runs.
		err := in.Query(context.Background(), "SELEC", func(iter.Seq2[arrow.RecordBatch, error]) error {
			return errors.New("sink ran")
		})
		if err == nil || !strings.Contains(err.Error(), "Parser Error") {
			t.Fatalf("parse error = %v", err)
		}
	})
}

// readerSchema answers the schema Query's reader answers for a query.
func readerSchema(t table.T, in *olap.Instance, q string) *arrow.Schema {
	t.Helper()
	var sc *arrow.Schema
	err := in.Query(context.Background(), q, func(seq iter.Seq2[arrow.RecordBatch, error]) error {
		for rec, err := range seq {
			if err != nil {
				return err
			}
			sc = rec.Schema()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	return sc
}

// enumOf is an ENUM type of n values, v0 to v<n-1>.
func enumOf(n int) string {
	vs := make([]string, n)
	for i := range vs {
		vs[i] = "'v" + strconv.Itoa(i) + "'"
	}
	return "ENUM(" + strings.Join(vs, ", ") + ")"
}

// TestDescribe: on each cluster, Describe answers the schema of Query's
// reader for one query per row of the conversion table and for a
// generated table. Two statements, a ? marker and a GEOMETRY column
// answer their errors.
func TestDescribe(t *testing.T) {
	// The map in describe.go copies DuckDB's Arrow conversion, and this test
	// keeps the two equal:
	//
	//  1. open one instance per cluster;
	//  2. describe one cast per row of the conversion table;
	//  3. describe a generated table;
	//  4. describe the texts the describe refuses.
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		// 1. one instance per cluster, opened as in
		//    TestQueryReadsGeneratedTable
		in := open(t, f, credentialsOf(t, f))
		// 2. one cast per row of the conversion table, nested types, a
		//    TIMESTAMPTZ and both ENUM index widths included. Schema.Equal
		//    compares the field metadata too.
		exprs := []string{
			"true", "1::TINYINT", "1::SMALLINT", "1::INTEGER", "1::BIGINT",
			"1::UTINYINT", "1::USMALLINT", "1::UINTEGER", "1::UBIGINT",
			"1::FLOAT", "1::DOUBLE", "1::HUGEINT", "1::UHUGEINT",
			"1::DECIMAL(4, 1)", "1::DECIMAL(18, 3)", "1::DECIMAL(38, 10)",
			"'a'::VARCHAR", "gen_random_uuid()", "'a'::BLOB", "'101'::BIT",
			"DATE '2026-01-01'", "TIME '01:02:03'", "'01:02:03+01'::TIMETZ",
			"TIMESTAMP '2026-01-01 01:02:03'", "'2026-01-01'::TIMESTAMP_S",
			"'2026-01-01'::TIMESTAMP_MS", "'2026-01-01'::TIMESTAMP_NS",
			"'2026-01-01 01:02:03+00'::TIMESTAMPTZ", "INTERVAL 1 DAY", "NULL",
			"[1, 2]", "[1, 2]::INTEGER[2]", "{'a': 1, 'b': 'x'}",
			"MAP {'k': 1}", "union_value(n := 1)::UNION(n INTEGER, s VARCHAR)",
			"'v1'::" + enumOf(3), "'v1'::" + enumOf(300),
			"[TIMESTAMPTZ '2026-01-01 00:00:00+00']",
		}
		for _, e := range exprs {
			q := "SELECT " + e + " AS c"
			got, err := in.Describe(context.Background(), q)
			if err != nil {
				t.Errorf("describe %q: %v", q, err)
				continue
			}
			if want := readerSchema(t, in, q); !got.Equal(want) {
				t.Errorf("describe %q:\n got  %v\n want %v", q, got, want)
			}
		}
		// 3. a generated table, whose columns carry the types qdb-duck reads
		//    from the cluster
		rapid.Check(t, func(rt *rapid.T) {
			tbl := table.Generate(rt)
			table.CreateAs(rt, f.Cluster, f.User, tbl)
			got, err := in.Describe(context.Background(), tbl.SelectSQL())
			if err != nil {
				rt.Fatal(err)
			}
			if want := readerSchema(rt, in, tbl.SelectSQL()); !got.Equal(want) {
				rt.Fatalf("describe:\n got  %v\n want %v", got, want)
			}
		})
		// 4. the refusals answer their errors
		refusals := []struct {
			q    string
			want error
		}{
			{"SELECT 1; SELECT 2", olap.ErrNotOneStatement},
			{"", olap.ErrNotOneStatement},
			{"SELECT ?", olap.ErrParameters},
			{"SELECT 'POINT (1 2)'::GEOMETRY AS g", olap.ErrUndescribable},
		}
		for _, r := range refusals {
			if _, err := in.Describe(context.Background(), r.q); !errors.Is(err, r.want) {
				t.Errorf("describe %q = %v, want %v", r.q, err, r.want)
			}
		}
	})
}
