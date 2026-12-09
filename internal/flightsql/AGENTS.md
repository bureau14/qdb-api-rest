# internal/flightsql -- Agent Instructions

Scope: the Flight SQL server, the gRPC listener's interceptors and the
Handshake. The package-wide Go rules, the logging rules and the test
fixtures are in `internal/AGENTS.md`. ADR-0018 holds the wire contract.
Each rule below names the function whose comments carry its reason.

## Server

- The gRPC server is built by hand (`grpc.NewServer`) and not through
  arrow-go's `flight.Server` helper. `New` says why, and
  `Server.Shutdown` is the drain the helper could not give: a
  `GracefulStop` raced against the caller's deadline, then `Stop`.
- The interceptor chain is the access line outermost and the auth edge
  inside it, on the unary and the stream path alike. `New` says why,
  and the consequence is that the access line carries no user tag, as
  the HTTP access line does not.
- The access line is one `request` line per RPC with the method, the
  gRPC code and the duration, in the HTTP line's vocabulary, under a
  request id minted per call and never read from the metadata, and
  under `observe.PlaneFlight` (`accessContext`). `accessLine` records
  the same duration in the RPC histogram.
- The call context gets the process values (the logger, the metrics,
  the cluster and the keychain) through `callContext`, one explicit line per value,
  because grpc-go has no `BaseContext` as `net/http` has.
- The server embeds `flightsql.BaseServer`, so a command this package
  does not implement answers `UNIMPLEMENTED` without a line of code
  here.

## Auth

- Every call runs under `authenticate`'s one rule: no `authorization`
  metadata is the anonymous user on an insecure cluster and
  `UNAUTHENTICATED` on a secure one, and a present header must be a
  Bearer carrying a verifiable access token, with `typ != access`
  refused as the HTTP edge refuses it. Whether the anonymous user is
  admitted is the cluster's mode, read once in `New` and not per call.
  The rule is this package's own interceptor and not arrow-go's
  basic-auth middleware, because that middleware refuses every call
  without a header (ADR-0018, Decision 8; owner, 2026-10-20). The
  interceptor runs in both modes, because a presented token names the
  user whose pool, DuckDB instance and log lines the call uses.
- The edge enriches and handlers do not: the claims ride the ctx, zero
  claims for the anonymous user so `auth.ClaimsFrom` never panics, and
  the logger carries `observe.KeyUser` and `observe.KeySession`.
- The Handshake takes `authorization: Basic base64(user:secret)` and
  answers `authorization: Bearer <access token>` in the reply's headers,
  the form arrow-go's client and the ADBC and JDBC drivers send and
  read. `handshake` says why the token goes out through `SendHeader`.
  An empty username is the anonymous login, as the HTTP login treats
  it.
- A Handshake answers the access token only. Flight has no refresh
  path, and a client whose token expired reconnects (ADR-0018,
  Decision 6).
- A login's codes (ADR-0018, Decision 13) are `statusOf`'s, the one
  mapping the login and the statement share, with a refused credential
  as its answered code, `UNAUTHENTICATED`. A mint failure is `INTERNAL`,
  mapped in `login`.

## Statement

- A connection picks its engine with the `engine` call header, `sql` or
  `native`, matched case-insensitively. `withEngine` writes `#sql ` in
  front of a text without the prefix under `sql`, before the describe,
  the ticket and the prepared handle, so DoGet reads no header (ADR-0018,
  Decision 3). An unknown value is INVALID_ARGUMENT.
- GetFlightInfo for a statement describes the query and answers one
  endpoint whose ticket is the query text after `withEngine`, with the
  described schema, no location and unknown totals. It runs nothing and keeps
  nothing. `GetFlightInfoStatement` says why the text travels unchanged
  (ADR-0018, Decision 9; owner, 2026-10-21).
- A query describes through `query.Describe`. A DuckDB column type the
  describe does not map answers no schema in the info, and
  INVALID_ARGUMENT from the calls whose answer is the schema (`describe`,
  `schemaOf`). GetSchemaStatement answers the described schema.
- DoGet for a statement ticket is this package's own method on the
  registered service, and every other ticket goes to arrow-go's router.
  The query runs through `query.Run` inside the sink, and the sink writes
  each lent batch to the stream through arrow-go's Flight writer, as the
  HTTP handler encodes inside its sink. `DoGet` says why the hook with a
  channel was rejected. A statement is never retried once the stream has
  started. A ticket of several `#sql` statements streams the last
  statement's result, because the run does not describe (ADR-0018,
  Decision 12).
- A batch on the Flight wire has at most `model.BatchSize` rows, because
  `DoGet` passes the default batch size to `query.Run`. `cutForWire` also
  cuts it by `model.Rebatch` under `model.WeighBodyBits`, so a client
  with gRPC's default 4 MiB receive limit reads every message. The bound
  is the limit minus `framingBytes` and minus the
  `model.MessageOverheadBytes` of the batch's schema. A single row above
  the bound goes out alone, and the client must raise its limit to read
  it. `wireBoundBits` says which other results still pass the limit
  (ADR-0018, Decision 5).
- The codes of a running query (ADR-0018, Decision 13) are `statusOf`'s,
  which the login shares: the engine's error is INVALID_ARGUMENT with
  its message, an open breaker and a full instance cap are UNAVAILABLE
  with the error's message and a `RetryInfo` detail carrying the
  retry-after, an unreachable cluster and a failed attach are
  UNAVAILABLE with the message alone, a refused credential is
  UNAUTHENTICATED, the caller's own ctx ending is its code. A failure
  after the first message closes the stream with INTERNAL, or the ctx's
  code when the caller left, and one warning line (owner, 2026-10-21).

## Prepared

- The handle of a prepared statement is the query text after
  `withEngine`, so the server
  stores nothing and closing answers nothing (`CreatePreparedStatement`).
- GetFlightInfo of a prepared statement answers a statement ticket of
  the handle, and DoGet streams it as a statement
  (`GetFlightInfoPreparedStatement`).
- No parameters: a query with markers fails the describe, and the
  parameter upload is UNIMPLEMENTED (ADR-0018, Decision 12).
- The describe takes one statement, because the binding's prepare that
  runs nothing refuses several, so a `#sql` text of several statements
  fails Execute and Prepare and streams through a hand-built ticket. The
  rows of `TestStatementRows` pin the refusal, and no test pins the
  stream, which is the vendored driver's convention (ADR-0018,
  Decision 12).

## Catalog

- GetSqlInfo is arrow-go's: `New` registers the values through
  `registerSqlInfo`, and the base server serves them. The list is the
  server, its versions, what it does not do, and DuckDB's identifier
  rules, with no keyword list. `registerSqlInfo` says why DuckDB is the
  engine described (ADR-0018, Decision 10; owner, 2026-10-22).
- The one cluster is catalog `qdb`, schema `main`, table type `TABLE`,
  the names a `#sql` query takes, so a driver's tree view and the query
  agree (owner, 2026-10-22). The constants of `catalog.go` carry it,
  the schema name checked against qdb-duck's `information_schema`.
- GetTables answers `Cluster.Tables`, or with include_schema
  `Cluster.TableSchemas`, under the request's table name pattern. The
  pattern is applied in Go, because qdbd's `show tables` has no filtered
  form, and
  `DoGetTables` passes it to `TableSchemas` as a predicate, so metadata is
  fetched only for the tables that match. qdbd's own `$qdb.` tables are
  listed (owner, 2026-10-22). Each schema is serialized into
  table_schema as arrow-go's `SerializeSchema` writes it, under the
  five-column shape `GetFlightInfoTables` promises. `DoGetTables` says
  why the plain listing does not pay for the schemas and why ignoring the
  flag was rejected (owner, 2026-10-23).
- A failed listing goes through `statusOf` with INTERNAL as its
  answered code, because nothing in the request reaches the engine as
  text. `DoGetTables` says so at the call.
- Each catalog GetFlightInfo answers one endpoint whose ticket is the
  command and runs nothing, and `infoFor` builds it. The catalog DoGets
  are the base server's channel methods, because the router already
  dispatches them, and `streamBatch` cuts their one batch by bytes as
  `DoGet` cuts a result.

## Tests

- One test file, `flightsql_test.go`, drives arrow-go's Flight SQL
  client through the Flight client fixture (`internal/qdbtest/flight`)
  against the server on a port of its own with the ephemeral
  certificate and verification off, as the driver smoke steps connect.
  `TestHandshake` runs on both clusters through `cluster.Each`, and
  `TestBearerRows` on the insecure cluster alone with a fixed clock,
  because none of its rows reaches the cluster. Tokens are minted
  directly, as the HTTP handler tests mint them. `TestStatement` draws a
  table and reads it back over Flight on both engines, on both clusters.
  It reads each table through a prepared statement too, with the
  prepare's schema equal to the stream's, and the native stream's field
  metadata stripped. `TestStatementWideRowsFitDefaultReceiveLimit` reads
  8 MiB of 4 KiB strings through a client that keeps gRPC's default 4 MiB
  receive limit.
  `TestStatementRows` covers the describe's refusals at Execute and at
  Prepare.
  `TestStatementRows` is the error table, the unreachable cluster and
  the open breaker included, for a statement and for `GetTables`; its
  rows reach no secured check, so it runs on the insecure cluster.
  `TestCatalog` reads GetSqlInfo and every catalog command back on both
  clusters, over one table created through the fixture, and under
  include_schema deserializes a generated table's table_schema and
  compares it with the fixture's `SchemaWithMeta`.
  `TestStreamBatchHoldsSlicesUntilDrained` drains `streamBatch` over a
  batch of wide cells through a checked allocator, with no cluster.
