// This file holds the Flight listener's tests: the Handshake, the bearer
// edge, the anonymous rule, the statement query, GetSqlInfo and the
// catalog commands, driven through arrow-go's Flight SQL client on both
// clusters. The client side is the Flight client fixture,
// internal/qdbtest/flight, which the round trip in internal/httpapi
// shares.
package flightsql

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	pb "github.com/apache/arrow-go/v18/arrow/flight/gen/flight"
	"github.com/apache/arrow-go/v18/arrow/memory"
	qdbapi "github.com/bureau14/qdb-api-go/v3"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"pgregory.net/rapid"

	"github.com/bureau14/qdb-api-rest/internal/auth"
	"github.com/bureau14/qdb-api-rest/internal/config"
	"github.com/bureau14/qdb-api-rest/internal/model"
	"github.com/bureau14/qdb-api-rest/internal/observe"
	"github.com/bureau14/qdb-api-rest/internal/qdb"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/cluster"
	qdbflight "github.com/bureau14/qdb-api-rest/internal/qdbtest/flight"
	"github.com/bureau14/qdb-api-rest/internal/qdbtest/table"
	"github.com/bureau14/qdb-api-rest/internal/tlsconf"
)

func init() { qdbapi.SetLogger(&qdbapi.NilLogger{}) }

// observeContext is a context with a discarding logger and a fresh
// metrics registry, because callContext copies both onto every call.
func observeContext() context.Context {
	ctx := observe.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)))
	return observe.WithMetrics(ctx, observe.NewMetrics(config.Default().Observability.Metrics, false))
}

// tokensAt builds a keychain whose clock is fixed at now. It uses the
// default auth config, so the key is ephemeral and argon2id costs nothing.
func tokensAt(t *testing.T, now time.Time) *auth.Tokens {
	t.Helper()
	tk, err := auth.New(observeContext(), config.Default().Auth, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// mint seals a token of the given kind for the user, expiring at exp.
func mint(t *testing.T, tk *auth.Tokens, typ string, u qdb.User, exp time.Time) string {
	t.Helper()
	token, err := tk.Mint(auth.Claims{Username: u.Username, SecretKey: u.SecretKey, Typ: typ, SessionID: "sid-1", ExpiresAt: exp.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// server is the Flight server on a port of its own over the context main
// would give it, with an ephemeral certificate, plus the fixture's user
// and the keychain, so a test mints what a row needs.
type server struct {
	ctx  context.Context
	tk   *auth.Tokens
	srv  *Server
	user qdb.User
}

// newServerOn starts the server over the cluster on 127.0.0.1:0 under
// the keychain, acting as the user, and stops it when the test ends.
func newServerOn(t *testing.T, c *qdb.Cluster, u qdb.User, tk *auth.Tokens) server {
	t.Helper()
	ctx := auth.WithTokens(qdb.WithCluster(observeContext(), c), tk)
	// The ephemeral certificate, as a start with no tls block gets.
	tlsConfig, _, err := tlsconf.Load(config.TLS{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(ctx, "127.0.0.1:0", tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() {
		drain, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(drain)
	})
	return server{ctx: ctx, tk: tk, srv: srv, user: u}
}

// newServer starts the server for the fixture's cluster and acts as its
// user.
func newServer(t *testing.T, f cluster.Fixture) server {
	t.Helper()
	return newServerOn(t, f.Cluster, f.User, tokensAt(t, time.Now()))
}

// bearerOf reads the Bearer token the client will present from the
// context AuthenticateBasicToken answered.
func bearerOf(t *testing.T, ctx context.Context) string {
	t.Helper()
	md, _ := metadata.FromOutgoingContext(ctx)
	vals := md.Get("authorization")
	if len(vals) != 1 || len(vals[0]) < len("Bearer ") || vals[0][:len("Bearer ")] != "Bearer " {
		t.Fatalf("want one Bearer authorization header, got %q", vals)
	}
	return vals[0][len("Bearer "):]
}

// duck runs a query on the user's DuckDB instance directly, without the
// Flight server, and answers the batches joined into one batch the caller
// releases.
func duck(t table.T, c *qdb.Cluster, u qdb.User, q string) arrow.RecordBatch {
	t.Helper()
	var schema *arrow.Schema
	var recs []arrow.RecordBatch
	err := c.Duck(context.Background(), u, q, func(batches model.Batches) error {
		for rec, err := range batches {
			if err != nil {
				return err
			}
			// The batch owns its buffers, so a Retain keeps it past yield.
			rec.Retain()
			recs = append(recs, rec)
			schema = rec.Schema()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("duckdb %s: %v", q, err)
	}
	defer qdbflight.Release(recs)
	return table.Concat(t, schema, recs)
}

// engine adds the engine header to the context the client sends, as a
// driver adds a connection property.
func engine(ctx context.Context, v string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "engine", v)
}

// code answers an error's gRPC code, OK for nil.
func code(err error) codes.Code { return status.Code(err) }

// TestHandshake: a Handshake with the fixture's credentials answers an
// access token for that user, the token opens a call, no token is the
// anonymous user on the insecure cluster and refused on the secure one,
// and a wrong secret is refused where the cluster checks it.
func TestHandshake(t *testing.T) {
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		s := newServer(t, f)
		cl := qdbflight.Dial(t, s.srv.Addr().String())
		ctx := s.ctx

		// 1. The Handshake answers a Bearer the keychain verifies as an
		//    access token for the fixture's user.
		authCtx, err := cl.Client.AuthenticateBasicToken(ctx, s.user.Username, s.user.SecretKey)
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		c, err := s.tk.Verify(bearerOf(t, authCtx))
		if err != nil || c.Typ != "access" || c.Username != s.user.Username {
			t.Fatalf("want an access token for %q, got %+v, %v", s.user.Username, c, err)
		}

		// 2. The bearer passes the edge, so Execute answers an info. The
		//    statement itself is TestStatement's.
		if _, err := cl.Execute(authCtx, "select 1"); code(err) != codes.OK {
			t.Fatalf("with bearer: want OK, got %v", err)
		}

		// 3. No header: anonymous on the insecure cluster, refused on the
		//    secure one (ADR-0018, Decision 8).
		_, err = cl.Execute(ctx, "select 1")
		want := codes.OK
		if f.Cluster.Secured() {
			want = codes.Unauthenticated
		}
		if code(err) != want {
			t.Fatalf("no header: want %v, got %v", want, err)
		}

		// 4. A wrong secret is refused by the secure cluster only, because
		//    the insecure cluster checks no credential.
		if f.Cluster.Secured() {
			_, err = cl.Client.AuthenticateBasicToken(ctx, s.user.Username, "wrong")
			if code(err) != codes.Unauthenticated {
				t.Fatalf("wrong secret: want UNAUTHENTICATED, got %v", err)
			}
		}
	})
}

// TestBearerRows: every way a presented credential fails the edge answers
// UNAUTHENTICATED with the detail naming which. The rows run on the
// insecure cluster, because none of them reaches the cluster.
func TestBearerRows(t *testing.T) {
	f := cluster.Bind(t, qdbtest.Insecure(), nil)
	tk := tokensAt(t, epoch)
	s := newServerOn(t, f.Cluster, f.User, tk)
	cl := qdbflight.Dial(t, s.srv.Addr().String())
	expired := mint(t, tk, "access", f.User, epoch.Add(-time.Minute))
	refresh := mint(t, tk, "refresh", f.User, epoch.Add(time.Hour))
	valid := mint(t, tk, "access", f.User, epoch.Add(time.Hour))
	for _, row := range []struct{ name, header, want string }{
		{"expired", "Bearer " + expired, "token expired"},
		{"refresh token", "Bearer " + refresh, "not an access token"},
		{"tampered", "Bearer " + valid[:len(valid)-2] + "xx", "invalid token"},
		{"wrong scheme", "Token " + valid, "malformed bearer credentials"},
		{"empty value", "Bearer ", "malformed bearer credentials"},
		{"empty header", "", "malformed bearer credentials"},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, err := cl.Execute(metadata.AppendToOutgoingContext(s.ctx, "authorization", row.header), "select 1")
			if st := status.Convert(err); st.Code() != codes.Unauthenticated || st.Message() != row.want {
				t.Fatalf("want UNAUTHENTICATED %q, got %v", row.want, err)
			}
		})
	}
	// The same valid token passes, which proves the rows fail for their
	// own reason and not for the keychain's.
	if _, err := cl.Execute(qdbflight.Bearer(s.ctx, valid), "select 1"); code(err) != codes.OK {
		t.Fatalf("valid token: want OK, got %v", err)
	}
}

// epoch is the fixed clock the bearer rows are judged against.
var epoch = time.Unix(1_700_000_000, 0)

// stripped is the schema without field metadata, the form a native
// describe answers.
func stripped(sc *arrow.Schema) *arrow.Schema {
	fields := sc.Fields()
	for i := range fields {
		fields[i].Metadata = arrow.Metadata{}
	}
	return arrow.NewSchema(fields, nil)
}

// executeSchemaIs fails the test unless GetExecuteSchema answers want for
// the query.
func executeSchemaIs(t table.T, cl *flightsql.Client, ctx context.Context, q string, want *arrow.Schema) {
	t.Helper()
	res, err := cl.GetExecuteSchema(ctx, q)
	if err != nil {
		t.Fatalf("GetExecuteSchema %s: %v", q, err)
	}
	got, err := flight.DeserializeSchema(res.GetSchema(), memory.DefaultAllocator)
	if err != nil {
		t.Fatalf("GetExecuteSchema %s: %v", q, err)
	}
	if !got.Equal(want) {
		t.Fatalf("GetExecuteSchema %s:\n got  %v\n want %v", q, got, want)
	}
}

// TestStatement: for a generated table on each cluster, the native query
// read back over Flight equals the rows generated, column by column, and
// the #sql query read back over Flight equals the batches Cluster.Duck
// answers directly, decoded. Both read through a prepared statement
// answer the same rows, under the schema the prepare announced. Under
// engine=sql the SQL without the prefix answers the #sql batches. A
// statement without a result set streams one schema and no batch. The two
// engines are compared with their own oracles and not with each other.
func TestStatement(t *testing.T) {
	// Two engines, one oracle each, both clusters:
	//
	//  1. one server and client per cluster, a bearer from a Handshake,
	//     because the statement runs as the token's user;
	//  2. draw and create a table as the fixture's user;
	//  3. native: Execute(tbl.Select()), the batches joined, Check against
	//     the table;
	//  4. #sql: Execute("#sql " + tbl.SelectSQL()), compared decoded with
	//     Cluster.Duck's batches over the same SQL, because the bytes under
	//     a null slot are undefined;
	//  5. prepared: each query read through Prepare on both engines, the
	//     rows equal to the statement's and the prepare's schema equal to
	//     the stream's, and GetExecuteSchema equal to the prepare's;
	//  6. engine=sql: the SQL without the prefix, through Execute and
	//     through Prepare, compared with Cluster.Duck's batches;
	//  7. an empty result: a DROP TABLE streams one schema and no batch,
	//     and the reader reaches the end with no error.
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		// 1. the server and the bearer
		s := newServer(t, f)
		cl := qdbflight.Dial(t, s.srv.Addr().String())
		ctx, err := cl.Client.AuthenticateBasicToken(s.ctx, s.user.Username, s.user.SecretKey)
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		rapid.Check(t, func(rt *rapid.T) {
			// 2. the table. The ranged Select is not needed, because a query
			//    opens no bulk reader.
			tbl := table.Generate(rt)
			table.CreateAs(rt, f.Cluster, f.User, tbl)

			// 3. native, against the rows generated
			got := qdbflight.Execute(rt, cl, ctx, tbl.Select())
			table.Check(rt, tbl, got)
			got.Release()

			// 4. #sql, against DuckDB directly
			got = qdbflight.Execute(rt, cl, ctx, "#sql "+tbl.SelectSQL())
			want := duck(rt, f.Cluster, f.User, tbl.SelectSQL())
			if !qdbflight.Same(got, want) {
				rt.Fatalf("#sql over Flight differs from Cluster.Duck:\n%v\n%v", got, want)
			}
			got.Release()
			want.Release()

			// 5. prepared, native. The stream's field metadata is stripped,
			//    because the stream's string and blob fields carry a
			//    max_width key that validate has no data to compute.
			sc, got := qdbflight.Prepare(rt, cl, ctx, tbl.Select())
			table.Check(rt, tbl, got)
			if want := stripped(got.Schema()); !sc.Equal(want) {
				rt.Fatalf("native prepare schema:\n got  %v\n want %v", sc, want)
			}
			executeSchemaIs(rt, cl, ctx, tbl.Select(), sc)
			got.Release()

			// 5. prepared, #sql, with metadata, because DuckDB adds none to
			//    the types a generated table has
			sc, got = qdbflight.Prepare(rt, cl, ctx, "#sql "+tbl.SelectSQL())
			want = duck(rt, f.Cluster, f.User, tbl.SelectSQL())
			if !qdbflight.Same(got, want) {
				rt.Fatalf("prepared #sql differs from Cluster.Duck:\n%v\n%v", got, want)
			}
			if !sc.Equal(got.Schema()) {
				rt.Fatalf("#sql prepare schema:\n got  %v\n want %v", sc, got.Schema())
			}
			executeSchemaIs(rt, cl, ctx, "#sql "+tbl.SelectSQL(), sc)
			got.Release()
			want.Release()

			// 6. engine=sql, before the drop because both read the table
			sqlCtx := engine(ctx, "sql")
			want = duck(rt, f.Cluster, f.User, tbl.SelectSQL())
			got = qdbflight.Execute(rt, cl, sqlCtx, tbl.SelectSQL())
			if !qdbflight.Same(got, want) {
				rt.Fatalf("engine=sql over Flight differs from Cluster.Duck:\n%v\n%v", got, want)
			}
			got.Release()
			_, got = qdbflight.Prepare(rt, cl, sqlCtx, tbl.SelectSQL())
			if !qdbflight.Same(got, want) {
				rt.Fatalf("prepared engine=sql differs from Cluster.Duck:\n%v\n%v", got, want)
			}
			got.Release()
			want.Release()

			// 7. no result set: the schema has no fields and no batch follows
			schema, recs, err := qdbflight.ReadAll(rt, cl, ctx, qdbflight.TicketOf(rt, cl, ctx, "DROP TABLE "+tbl.Name))
			if err != nil || schema.NumFields() != 0 || len(recs) != 0 {
				rt.Fatalf("drop: want a schema of no fields and no batch, got %v, %d batches, %v", schema, len(recs), err)
			}
		})
	})
}

// TestStatementWideRowsFitDefaultReceiveLimit: a Flight client with
// gRPC's default 4 MiB receive limit reads a #sql result of 2048 rows of
// 4 KiB strings, and every row comes back intact.
func TestStatementWideRowsFitDefaultReceiveLimit(t *testing.T) {
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		s := newServer(t, f)
		// qdbflight.Dial sets no receive option, so the client keeps gRPC's
		// default limit of 4 MiB per message.
		cl := qdbflight.Dial(t, s.srv.Addr().String())
		ctx, err := cl.Client.AuthenticateBasicToken(s.ctx, s.user.Username, s.user.SecretKey)
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		// 2048 rows of 4096 bytes are 8 MiB in one DuckDB vector, twice the
		// default receive limit, so a server that sends a vector as one
		// message fails the read.
		got := qdbflight.Execute(t, cl, ctx, "#sql SELECT repeat('x', 4096) AS s FROM range(2048)")
		defer got.Release()
		if got.NumRows() != 2048 {
			t.Fatalf("want 2048 rows, got %d", got.NumRows())
		}
		want := strings.Repeat("x", 4096)
		for i := range got.Column(0).Len() {
			if got.Column(0).ValueStr(i) != want {
				t.Fatalf("row %d holds %d bytes, want the 4096 the query built", i, len(got.Column(0).ValueStr(i)))
			}
		}
	})
}

// TestStatementNullableBooleanListsFitDefaultReceiveLimit: a Flight
// client with gRPC's default 4 MiB receive limit reads a #sql result of
// 1024 lists of 20480 booleans with nulls, and every list comes back with
// its length and its nulls.
func TestStatementNullableBooleanListsFitDefaultReceiveLimit(t *testing.T) {
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		s := newServer(t, f)
		cl := qdbflight.Dial(t, s.srv.Addr().String())
		ctx, err := cl.Client.AuthenticateBasicToken(s.ctx, s.user.Username, s.user.SecretKey)
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		// The values are 2.5 MiB in one DuckDB vector, and the child
		// validity bitmap is another 2.5 MiB, so a server that weighs the
		// values without the bitmap sends a 5 MiB message.
		const rows, length = 1024, 20480
		got := qdbflight.Execute(t, cl, ctx, "#sql SELECT list_transform(range(20480), lambda x: CASE WHEN x % 7 = 0 THEN NULL ELSE x % 2 = 0 END) AS b FROM range(1024)")
		defer got.Release()
		if got.NumRows() != rows {
			t.Fatalf("want %d rows, got %d", rows, got.NumRows())
		}
		lists := got.Column(0).(*array.List)
		for i := range lists.Len() {
			if start, end := lists.ValueOffsets(i); end-start != length {
				t.Fatalf("row %d holds %d booleans, want %d", i, end-start, length)
			}
		}
		// Every seventh element is null, from the first: 2926 per list.
		if want := rows * (length/7 + 1); lists.ListValues().NullN() != want {
			t.Fatalf("want %d null booleans, got %d", want, lists.ListValues().NullN())
		}
	})
}

// TestStreamBatchHoldsSlicesUntilDrained: streamBatch keeps every slice
// alive until its channel is drained, answers every row in order, and
// leaks nothing.
func TestStreamBatchHoldsSlicesUntilDrained(t *testing.T) {
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	b := array.NewStringBuilder(mem)
	// Three cells of 2 MiB exceed clientLimitBytes together, so streamBatch
	// cuts the batch and must retain the slices that model.Rebatch lends.
	want := []string{strings.Repeat("a", 2<<20), strings.Repeat("b", 2<<20), strings.Repeat("c", 2<<20)}
	b.AppendValues(want, nil)
	col := b.NewArray()
	b.Release()
	sc := arrow.NewSchema([]arrow.Field{{Name: "s", Type: arrow.BinaryTypes.String}}, nil)
	rec := array.NewRecordBatch(sc, []arrow.Array{col}, int64(len(want)))
	col.Release()

	_, ch, err := streamBatch(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	// The catalog DoGets release their batch right after the call, before
	// the router drains the channel.
	rec.Release()
	var got []string
	chunks := 0
	for c := range ch {
		if c.Err != nil {
			t.Fatal(c.Err)
		}
		chunks++
		s := c.Data.Column(0).(*array.String)
		for i := range s.Len() {
			got = append(got, s.Value(i))
		}
		c.Data.Release()
	}
	if chunks < 2 || !slices.Equal(got, want) {
		t.Fatalf("want the 3 cells in order over more than one chunk, got %d cells over %d chunks", len(got), chunks)
	}
	// Every retain of streamBatch has its release once the drain ends.
	mem.AssertSize(t, 0)
}

// retryInfo answers the RetryInfo detail of an error's status, nil
// without one.
func retryInfo(err error) *errdetails.RetryInfo {
	for _, d := range status.Convert(err).Details() {
		if ri, ok := d.(*errdetails.RetryInfo); ok {
			return ri
		}
	}
	return nil
}

// statementErr runs a query as a statement, Execute then DoGet, and
// answers the error of whichever call failed, so a row passes whether the
// describe or the run refused the query.
func statementErr(t *testing.T, cl *flightsql.Client, ctx context.Context, q string) error {
	t.Helper()
	info, err := cl.Execute(ctx, q)
	if err != nil {
		return err
	}
	_, recs, err := qdbflight.ReadAll(t, cl, ctx, info.Endpoint[0].Ticket)
	qdbflight.Release(recs)
	return err
}

// prepareErr prepares a query and answers the prepare's error, closing a
// statement that prepared.
func prepareErr(cl *flightsql.Client, ctx context.Context, q string) error {
	ps, err := cl.Prepare(ctx, q)
	if err == nil {
		_ = ps.Close(ctx)
	}
	return err
}

// TestStatementRows: every way a statement fails before the stream
// answers its code with the engine's or the cluster's message, and an
// unreachable cluster answers UNAVAILABLE, with a RetryInfo detail once
// the breaker opens, for a statement and for a table listing alike. The
// rows run on the insecure cluster, because none reaches a secured check.
func TestStatementRows(t *testing.T) {
	// 1. the engine's rows: a native parse error and a #sql parse error
	//    are INVALID_ARGUMENT with the engine's message, a query naming an
	//    unknown table is INVALID_ARGUMENT, and a DoGet on a hand-built
	//    ticket of a bad query is the same, because the ticket is the text.
	//    The describe's refusals are INVALID_ARGUMENT too: a #sql text of
	//    two statements at Execute and at Prepare, a query with a ? marker
	//    on either engine at Prepare, and a native parse error at Prepare.
	//    An unknown engine header value is INVALID_ARGUMENT.
	f := cluster.Bind(t, qdbtest.Insecure(), nil)
	s := newServer(t, f)
	cl := qdbflight.Dial(t, s.srv.Addr().String())
	badTicket, err := flightsql.CreateStatementQueryTicket([]byte("selec 1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name string
		err  error
	}{
		{"native parse error", statementErr(t, cl, s.ctx, "selec 1")},
		{"#sql parse error", statementErr(t, cl, s.ctx, "#sql selec 1")},
		{"unknown table", statementErr(t, cl, s.ctx, "SELECT * FROM qdbtest_no_such_table")},
		{"hand-built ticket", func() error {
			_, recs, err := qdbflight.ReadAll(t, cl, s.ctx, &flight.Ticket{Ticket: badTicket})
			qdbflight.Release(recs)
			return err
		}()},
		{"#sql two statements", statementErr(t, cl, s.ctx, "#sql SELECT 1; SELECT 2")},
		{"#sql two statements, prepared", prepareErr(cl, s.ctx, "#sql SELECT 1; SELECT 2")},
		{"native marker, prepared", prepareErr(cl, s.ctx, "SELECT ?")},
		{"#sql marker, prepared", prepareErr(cl, s.ctx, "#sql SELECT ?")},
		{"native parse error, prepared", prepareErr(cl, s.ctx, "selec 1")},
		{"unknown engine", statementErr(t, cl, engine(s.ctx, "duckdb"), "SELECT 1")},
	} {
		if st := status.Convert(row.err); st.Code() != codes.InvalidArgument || st.Message() == "" {
			t.Fatalf("%s: want INVALID_ARGUMENT with a message, got %v", row.name, row.err)
		}
	}

	// 2. the cluster's rows: a server over a cluster that does not answer
	//    is UNAVAILABLE with no detail, and once the breaker opens,
	//    UNAVAILABLE with a RetryInfo detail whose delay is the breaker's.
	//    Two failures open the breaker, so the first statement answers the
	//    unreachable cluster itself whether or not the read retry ran, and
	//    the open breaker shows within two more statements.
	cfg := config.Default()
	cfg.Cluster.URI = "qdb://127.0.0.1:1" // the connection is refused at once
	cfg.Pool.Breaker.Failures = 2
	c := qdb.New(cfg, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = c.Close(ctx)
	})
	down := newServerOn(t, c, qdb.User{}, tokensAt(t, time.Now()))
	dcl := qdbflight.Dial(t, down.srv.Addr().String())
	err = statementErr(t, dcl, down.ctx, "select 1")
	if code(err) != codes.Unavailable || retryInfo(err) != nil {
		t.Fatalf("unreachable: want UNAVAILABLE with no detail, got %v", err)
	}
	var ri *errdetails.RetryInfo
	for range 2 {
		err = statementErr(t, dcl, down.ctx, "select 1")
		if code(err) != codes.Unavailable {
			t.Fatalf("want UNAVAILABLE, got %v", err)
		}
		if ri = retryInfo(err); ri != nil {
			break
		}
	}
	if ri == nil {
		t.Fatalf("open breaker: want a RetryInfo detail, got %v", err)
	}
	if d := ri.RetryDelay.AsDuration(); d <= 0 || d > cfg.Pool.Breaker.OpenFor {
		t.Fatalf("retry delay %s, want within (0, %s]", d, cfg.Pool.Breaker.OpenFor)
	}

	// 3. the table listing takes the same road: GetTables on the down
	//    server answers UNAVAILABLE at DoGet, through statusOf
	info, err := dcl.GetTables(down.ctx, &flightsql.GetTablesOpts{})
	if err != nil {
		t.Fatalf("GetTables: %v", err)
	}
	_, recs, err := qdbflight.ReadAll(t, dcl, down.ctx, info.Endpoint[0].Ticket)
	qdbflight.Release(recs)
	if code(err) != codes.Unavailable {
		t.Fatalf("GetTables unreachable: want UNAVAILABLE, got %v", err)
	}
}

// catalogRows answers a reader of catalog commands: given a GetFlightInfo
// call's two results, it presents the one ticket on DoGet and answers the
// stream concatenated into one batch the caller releases. It takes the
// call's results as its only parameters, so the call sits inside its
// parentheses.
func catalogRows(t *testing.T, cl *flightsql.Client, ctx context.Context) func(*flight.FlightInfo, error) arrow.RecordBatch {
	return func(info *flight.FlightInfo, err error) arrow.RecordBatch {
		t.Helper()
		if err != nil {
			t.Fatalf("GetFlightInfo: %v", err)
		}
		if len(info.Endpoint) != 1 {
			t.Fatalf("want one endpoint, got %d", len(info.Endpoint))
		}
		schema, recs, err := qdbflight.ReadAll(t, cl, ctx, info.Endpoint[0].Ticket)
		if err != nil {
			t.Fatalf("DoGet: %v", err)
		}
		defer qdbflight.Release(recs)
		return table.Concat(t, schema, recs)
	}
}

// column answers the batch's string column of that name as a slice.
func column(t *testing.T, rec arrow.RecordBatch, name string) []string {
	t.Helper()
	idx := rec.Schema().FieldIndices(name)
	if len(idx) != 1 {
		t.Fatalf("want one column %q in %v", name, rec.Schema())
	}
	col := rec.Column(idx[0]).(*array.String)
	out := make([]string, col.Len())
	for i := range out {
		out[i] = col.Value(i)
	}
	return out
}

// binaryColumn answers the batch's binary column of that name as a
// slice, for the table_schema column.
func binaryColumn(t *testing.T, rec arrow.RecordBatch, name string) [][]byte {
	t.Helper()
	idx := rec.Schema().FieldIndices(name)
	if len(idx) != 1 {
		t.Fatalf("want one column %q in %v", name, rec.Schema())
	}
	col := rec.Column(idx[0]).(*array.Binary)
	out := make([][]byte, col.Len())
	for i := range out {
		out[i] = col.Value(i)
	}
	return out
}

// checkSqlInfo reads every registered SqlInfo id back through the client
// and asserts one row per value type: the server name, read-only,
// transaction NONE and the quote char. An id the server does not register
// is NOT_FOUND.
func checkSqlInfo(t *testing.T, cl *flightsql.Client, ctx context.Context) {
	t.Helper()
	// The batch is read whole and not through catalogRows, because Arrow
	// does not concatenate a dense union and the base server answers one
	// batch.
	info, err := cl.GetSqlInfo(ctx, nil)
	if err != nil {
		t.Fatalf("GetSqlInfo: %v", err)
	}
	_, recs, err := qdbflight.ReadAll(t, cl, ctx, info.Endpoint[0].Ticket)
	if err != nil || len(recs) != 1 {
		t.Fatalf("want one batch, got %d, %v", len(recs), err)
	}
	defer qdbflight.Release(recs)
	rec := recs[0]

	// The value column is a dense union, so each row is read through its
	// type code and child. Rows are looked up by id and not by position,
	// because DoGetSqlInfo iterates a map when no id is requested.
	ids := rec.Column(0).(*array.Uint32)
	vals := rec.Column(1).(*array.DenseUnion)
	valueOf := func(id flightsql.SqlInfo) (arrow.Array, int) {
		for i := range ids.Len() {
			if ids.Value(i) == uint32(id) {
				return vals.Field(vals.ChildID(i)), int(vals.ValueOffset(i))
			}
		}
		t.Fatalf("id %d is not in %v", id, ids)
		return nil, 0
	}
	if a, i := valueOf(flightsql.SqlInfoFlightSqlServerName); a.(*array.String).Value(i) != "QuasarDB REST (native engine, DuckDB through #sql)" {
		t.Fatalf("server name: got %q", a.(*array.String).Value(i))
	}
	if a, i := valueOf(flightsql.SqlInfoFlightSqlServerReadOnly); !a.(*array.Boolean).Value(i) {
		t.Fatal("read-only: want true")
	}
	if a, i := valueOf(flightsql.SqlInfoFlightSqlServerTransaction); a.(*array.Int32).Value(i) != int32(flightsql.SqlTransactionNone) {
		t.Fatalf("transaction: got %d", a.(*array.Int32).Value(i))
	}
	if a, i := valueOf(flightsql.SqlInfoIdentifierQuoteChar); a.(*array.String).Value(i) != `"` {
		t.Fatalf("quote char: got %q", a.(*array.String).Value(i))
	}

	// An unregistered id: GetFlightInfo answers, because the base server
	// checks ids at DoGet, where the stream is NOT_FOUND.
	info, err = cl.GetSqlInfo(ctx, []flightsql.SqlInfo{flightsql.SqlInfoKeywords})
	if err != nil {
		t.Fatalf("GetSqlInfo keywords: %v", err)
	}
	_, missing, err := qdbflight.ReadAll(t, cl, ctx, info.Endpoint[0].Ticket)
	qdbflight.Release(missing)
	if code(err) != codes.NotFound {
		t.Fatalf("unregistered id: want NOT_FOUND, got %v", err)
	}
}

// TestCatalog: on both clusters, GetSqlInfo answers the registered values,
// GetCatalogs, GetDbSchemas and GetTableTypes answer their one row,
// GetTables lists a created table under qdb, main and TABLE, the table
// name pattern narrows the list to it, an excluding catalog answers no
// row, and under include_schema a generated table's table_schema
// deserializes to the fixture's schema with its keys.
func TestCatalog(t *testing.T) {
	// One server and one table serve the assertions, in the order of a
	// driver's connect sequence:
	//
	//  1. GetSqlInfo, every registered id and one unregistered;
	//  2. one table created as the fixture's user;
	//  3. the three fixed commands, each one row;
	//  4. GetTables without a pattern contains the table's name;
	//  5. GetTables with the table's name as the pattern is that one row,
	//     and a % pattern over its qdbtest_ prefix contains it;
	//  6. GetTables with catalog "other" is no row;
	//  7. include_schema: a generated table's row carries five columns and
	//     its bytes deserialize to the fixture's schema, and a ticket built
	//     by hand from CommandGetTables with the flag answers the five
	//     columns too.
	cluster.Each(t, func(t *testing.T, f cluster.Fixture) {
		s := newServer(t, f)
		cl := qdbflight.Dial(t, s.srv.Addr().String())
		ctx, err := cl.Client.AuthenticateBasicToken(s.ctx, s.user.Username, s.user.SecretKey)
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}

		// 1. the server describes itself
		checkSqlInfo(t, cl, ctx)

		// 2. one table with no rows, created through the fixture so it is
		//    removed on cleanup
		tbl := table.Table{Name: "qdbtest_catalog_" + f.Spec.Name, Columns: []table.Column{{Name: "v", Type: qdbapi.TsColumnDouble}}}
		table.CreateAs(t, f.Cluster, f.User, tbl)

		// 3. the fixed shape of one cluster
		rows := catalogRows(t, cl, ctx)
		rec := rows(cl.GetCatalogs(ctx))
		if got := column(t, rec, "catalog_name"); len(got) != 1 || got[0] != catalogName {
			t.Fatalf("catalogs: got %v", got)
		}
		rec.Release()
		rec = rows(cl.GetDBSchemas(ctx, &flightsql.GetDBSchemasOpts{}))
		if got := column(t, rec, "db_schema_name"); len(got) != 1 || got[0] != schemaName || column(t, rec, "catalog_name")[0] != catalogName {
			t.Fatalf("schemas: got %v", rec)
		}
		rec.Release()
		rec = rows(cl.GetTableTypes(ctx))
		if got := column(t, rec, "table_type"); len(got) != 1 || got[0] != tableType {
			t.Fatalf("table types: got %v", got)
		}
		rec.Release()

		// 4. the whole list holds the table under the fixed names
		rec = rows(cl.GetTables(ctx, &flightsql.GetTablesOpts{}))
		names := column(t, rec, "table_name")
		at := slices.Index(names, tbl.Name)
		if at < 0 {
			t.Fatalf("tables: want %s in %v", tbl.Name, names)
		}
		if c, sc, ty := column(t, rec, "catalog_name")[at], column(t, rec, "db_schema_name")[at], column(t, rec, "table_type")[at]; c != catalogName || sc != schemaName || ty != tableType {
			t.Fatalf("tables: row %d is %s.%s %s", at, c, sc, ty)
		}
		rec.Release()

		// 5. the exact name is one row, and the prefix pattern contains it
		rec = rows(cl.GetTables(ctx, &flightsql.GetTablesOpts{TableNameFilterPattern: &tbl.Name}))
		if got := column(t, rec, "table_name"); len(got) != 1 || got[0] != tbl.Name {
			t.Fatalf("tables by name: got %v", got)
		}
		rec.Release()
		prefix := "qdbtest_catalog_%"
		rec = rows(cl.GetTables(ctx, &flightsql.GetTablesOpts{TableNameFilterPattern: &prefix}))
		if got := column(t, rec, "table_name"); !slices.Contains(got, tbl.Name) {
			t.Fatalf("tables by prefix: want %s among %v", tbl.Name, got)
		}
		rec.Release()

		// 6. another catalog is no row and no error
		other := "other"
		rec = rows(cl.GetTables(ctx, &flightsql.GetTablesOpts{Catalog: &other}))
		if rec.NumRows() != 0 {
			t.Fatalf("tables of catalog other: got %v", rec)
		}
		rec.Release()

		// 7. include_schema. rapid draws the table, so symbol columns and
		//    their symtables are covered, and the fixture creates every table
		//    with a one-day shard and no TTL. Schema.Equal compares the
		//    fields with their metadata and ignores the schema's own, so the
		//    two schema keys are read by name.
		rapid.Check(t, func(rt *rapid.T) {
			// A table without rows, because the schema is all the listing
			// reads, created as the fixture's user so a secure cluster admits
			// it, and removed on cleanup.
			gen := table.GenerateSchema(rt)
			table.CreateAs(rt, f.Cluster, f.User, gen)
			// The name as the pattern narrows the listing to this table, so
			// the one row is its row whatever else the cluster holds.
			rec := rows(cl.GetTables(ctx, &flightsql.GetTablesOpts{TableNameFilterPattern: &gen.Name, IncludeSchema: true}))
			defer rec.Release()
			if rec.NumCols() != 5 || rec.NumRows() != 1 {
				rt.Fatalf("include_schema: want one row of five columns, got %v", rec)
			}
			// The fifth column holds the bytes the server wrote with
			// SerializeSchema, and the client hands them through undecoded,
			// so the test deserializes them as a driver would.
			got, err := flight.DeserializeSchema(binaryColumn(t, rec, "table_schema")[0], memory.DefaultAllocator)
			if err != nil {
				rt.Fatalf("table_schema: %v", err)
			}
			// The fields, their types and nullability, and the symtable key on
			// a symbol field; the shard and TTL are the fixture's create call.
			want := table.SchemaWithMeta(gen, 24*time.Hour, 0)
			if !got.Equal(want) {
				rt.Fatalf("table_schema:\n got %v\nwant %v", got, want)
			}
			// The two schema keys, which Equal does not compare.
			for _, k := range []string{qdb.MetaShardSize, qdb.MetaTTL} {
				g, _ := got.Metadata().GetValue(k)
				if w, _ := want.Metadata().GetValue(k); g != w {
					rt.Fatalf("%s: got %q, want %q", k, g, w)
				}
			}
		})
		// A ticket minted by hand with the flag answers the five columns
		// too, because a ticket is bytes a client can mint without
		// GetFlightInfo.
		cmd, err := anypb.New(&pb.CommandGetTables{IncludeSchema: true})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := proto.Marshal(cmd)
		if err != nil {
			t.Fatal(err)
		}
		schema, recs, err := qdbflight.ReadAll(t, cl, ctx, &flight.Ticket{Ticket: ticket})
		qdbflight.Release(recs)
		if err != nil || schema.NumFields() != 5 {
			t.Fatalf("DoGet include_schema: want five columns, got %v, %v", schema, err)
		}
	})
}
