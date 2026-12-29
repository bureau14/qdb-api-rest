# QuasarDB REST API -- Rewrite Project Brief

Status: approved. This document is the source of truth for the scope and
direction of the qdb-api-rest rewrite. Hard design decisions made during
development are recorded as ADRs under `docs/adr/`. This brief records the
decisions made before development started. Progress against the milestones
below is tracked only in `docs/log.md`. The documentation conventions and
the recommended reading order are in `docs/AGENTS.md`.

## Tracking

The rewrite is Shortcut epic 19567, "REST API Rewrite"
(`https://app.shortcut.com/quasardb/epic/19567`). The server lives on
`master` and `3.14.x`, and story 20139 tracks it. No pull request
carried the server onto `master`, so 20139 is completed by hand. Each
later unit of work is a story of the epic, and its branch is the
story's, `sc-<id>/<kebab-title>`. The epic holds these stories:

| Story | Work                                                   |
| ----- | ------------------------------------------------------ |
| 20139 | `[rest]` server implementation                         |
| 20140 | `[rest]` Windows service wrapper in `qdb-pkg-windows`  |
| 20141 | `[rest]` deb and rpm packaging with systemd unit       |
| 20142 | `[rest]` Docker image                                  |
| 20143 | `[rest]` `VERSION` registration with `qdb-release`     |
| 20144 | `[rest]` documentation rewrite                         |
| 20145 | `[rest]` `duckdb-go-bindings` bump                     |
| 20146 | `[rest]` Grafana plugin verification against v1 (Igor) |
| 20147 | `[duck]` flaky `Catalog Error` in CI, relates to 20139 |

## Vision

The product is a single, dependency-vendored Go binary that is QuasarDB's
HTTP front door at customer sites. It serves three things:

1. A versioned, streaming-first REST API (`/api/v2/*`) for query, ingestion,
   and database exploration. (The old server's unversioned API is retroactively
   "v1". See Compatibility contract.)
2. An Arrow Flight SQL endpoint (gRPC) for Arrow-native clients (ADBC,
   JDBC), minimal by design.
3. An embedded DuckDB OLAP engine (via qdb-duck) exposing full SQL over
   QuasarDB data through a dedicated query endpoint.

Performance is the headline requirement. The server streams everything,
so response memory is bounded regardless of result size, and the time
to first byte is independent of result size wherever the underlying
client API allows it.

Operational and SRE concerns are first-class. The binary is cloud-native
by default (12-factor configuration, stdout logging, Prometheus metrics,
health probes, graceful shutdown). It fails fast and honestly under
overload, and it treats QuasarDB connection reuse as non-optional.

The project replaces the go-swagger-generated server, which lives on as
`archive/go-swagger`. A server-side rendered dashboard replacing the
(unused) ClojureScript SPA is a future direction and not part of the
initial scope. The project is developed entirely by LLM agents over
roughly 3 months. This document and the ADRs exist so that an agent
working on any milestone can recover the intent and constraints without
re-deriving them.

## Strategic context: the gateway direction

This section says why performance is existential rather than cosmetic.
The design described here is QuasarDB's, and it is the context this
project exists in.

Terminology: the product is, and remains, the **QuasarDB REST API**
(`qdb_rest`, the `qdb-rest` packages) in all company and customer
communication. "Gateway" in this document names the architectural _role_
the REST API plays in this direction, a query gateway or coordinator in
front of the cluster. It is not a new product name. If the gateway path
ever becomes the default interface for deployments, renaming becomes a
product and marketing decision to take then.

QuasarDB's protocol offloads a large part of query processing to the
client. The model is map/reduce-style, and the reduce phase runs inside
`libqdb_api` in the client process. This has two consequences. Direct
cluster connections require a heavyweight native library plus client-side
compute and memory. And the qdbd protocol is peer-to-peer with the
client, so it does not work behind NAT.

A fast, low-latency, high-memory REST gateway co-located with the cluster
inverts this. Consider
`select user_id, count(user_id) from table in range (today(), -7d) group by user_id order by count(user_id) desc limit 10`.
A remote native client pulls per-shard partial aggregates across the WAN
and reduces locally, only to discard everything but ten rows. The gateway
reduces next to the data and ships ten rows of Arrow. This is the
coordinator-node pattern of Trino, ClickHouse and Elasticsearch, applied
to QuasarDB's client-offload design. A single HTTPS or gRPC port is also
load-balanceable and NAT-traversable in a way the native protocol cannot
be.

The intended client story is this. Client APIs accept either
`qdb://<ip:port>` (native link) or `http(s)://<uri>` (gateway link) and
switch transports on the URI scheme. On the gateway path clients become
thin. `quasardb.pandas`, for example, speaks Flight SQL through pyarrow or
ADBC, receives Arrow and converts it to DataFrames, with no cgo, no
bundled native library and trivial packaging. Upgrades centralize the
same way. Updating the client engine embedded in the gateway upgrades
every gateway-path user at once, which matters because QuasarDB offloads
so much to the client. Migrating the individual client APIs is out of
scope here (separate projects, `qdb-api-python` first). This project
designs the protocol surface with those clients in the loop.

The concrete goal is to make this interface, the embedded DuckDB engine
included, good enough that the gateway is a reasonable choice for
high-volume, high-intensity workloads, and, depending on how well it
performs, perhaps the default choice for all deployments. That prospect
sets the performance bar, the SRE machinery (the gateway absorbs the
reduce phase for all its clients), and the stateless, horizontally
scalable design.

## Ecosystem

| Project                         | Relationship                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| ------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `quasardb`                      | The database server. REST API package version is pinned 1:1 to server releases.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `qdb-api-go`                    | The cgo client binding; the primary path to the cluster. Vendored, never forked. Improvements are merged upstream first, and then the vendored copy is updated.                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `qdb-duck`                      | Native DuckDB extension that attaches QuasarDB clusters (catalog integration, handle pool). Its CI packages DuckDB with the extension linked in, and this binary links that package through go-duckdb. Same DuckDB release on both sides.                                                                                                                                                                                                                                                                                                                                                                     |
| `qdb-grafana-plugin`            | External consumer of `/api/v1/login` and `/api/v1/query` through their unversioned aliases. Defines the backwards-compatibility surface together with customer code.                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `qdb-api-python` (and siblings) | Future gateway consumers: client APIs gain an `http(s)://` transport (Flight SQL / HTTP) next to the native `qdb://` link. Migrations are separate projects. This project designs the protocol with them in the loop.                                                                                                                                                                                                                                                                                                                                                                                         |
| `qdb-dashboard`                 | The old ClojureScript SPA, unused by customers. Retired, with no feature-parity obligation.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `qdb-pkg-archives`              | Republishes the archive this repository's pipeline uploads (`bin/qdb_rest`, `etc/qdb_rest.yaml`) for the packaging repositories and the download site.                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `qdb-pkg-debian`, `qdb-pkg-rpm` | Package the binary as `qdb-rest` with a systemd unit. The archive's `etc/qdb_rest.yaml` becomes `/etc/qdb/qdb_rest.yaml`, a conffile in the deb and `%config(noreplace)` in the rpm. No certificate is generated at install (ADR-0001). Their unit, `qdb_rest.service`, makes the system read-only for the server with systemd's sandbox options. It creates `/var/cache/qdb_rest`, which the server can write, and DuckDB spills there once the configuration enables spilling (`examples/qdb_rest.yaml`, `spill_directory`). systemd appends the server's stdout and stderr to `/var/log/qdb/qdb_rest.log`. |
| `qdb-pkg-windows`               | The Inno Setup installer. Registers `qdb_rest` as a Windows service through a wrapper (ADR-0020) and drops the SPA assets.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `qdb-docker`                    | Today bundles the REST binary into the `qdb-dashboard` component image. This project adds a first-class standalone image.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `qdb-release`                   | Central version manager. The rewrite must register its version-string location(s) there.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `qdb-documentation`             | Public docs; `user-guide/tools/qdb_rest.rst` and `user-guide/api/rest.rst` must be rewritten at the end of the project.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |

Deployment reality: customers run `qdb_rest` as a systemd service from
deb/rpm packages, with HTTPS on 40443 and HTTP on 40080 where a site
enabled it, often behind a load balancer whose health checks hit the
status endpoints. The rewrite serves HTTP only where it is configured
(ADR-0001). Docker images
exist, but package-based deployment dominates today. The rewrite should
make container deployment first-class without breaking the package path.

## Vocabulary

These are QuasarDB's words, used unchanged in configuration keys, flags,
code and prose:

- **Cluster**: one or more qdbd nodes behind one `qdb://` URI. A secured
  cluster has a _cluster public key_ (`cluster_public.key`, which clients
  hold inline or as a file) and a _cluster private key file_ (server side,
  never seen by this project).
- **User**: a QuasarDB identity with a _username_ and a _secret key_ (the
  user's private key). Both travel together in the _user security file_,
  the JSON file QuasarDB's tooling generates
  (`{"username": ..., "secret_key": ...}`), or inline. The cluster keeps
  the users' public keys in its user list. The REST API's _own user_ is
  the one it authenticates as on its own behalf (the readiness probe).
  Every other user is a caller.
- **Session**, at three layers, qualified whenever the layer is not
  obvious from the context. A _qdbd session_ is the backend's resources
  reserved for one connection (`--total-sessions`). A _client session_
  (bare "session" inside `internal/qdb`) is one authenticated connection a
  client API hands back, the unit the pool leases. A _REST session_ is a
  login, the token that carries a user's credentials back to the REST
  API.
- **Handle**: the C API's `qdb_handle_t` (`qdb-api-go`'s `HandleType`),
  the object underneath a client session. The word is used only when the
  cgo layer itself is meant.

## Goals

1. **Protocol performance.** The response path streams end to end, with
   no full-response buffering, content-negotiated wire formats, and
   HTTP/1.1 and HTTP/2. Compression (zstd, gzip) is client-negotiated
   through `Accept-Encoding`. Identity is the default and the server does
   not force compression, so datacenter clients pay nothing and WAN
   clients opt in. Correctness is gated in CI.
2. **Backwards compatibility** for the endpoints customers and the Grafana
   plugin actually use: `/api/v1/login` and `/api/v1/query`. The two are
   byte-shape compatible, warts included (see Compatibility contract).
3. **A proper versioned API** (`/api/v2/*`) with a real resource model:
   query, table listing and schema inspection, table creation, ingestion
   (multi-table), tags, cluster and node status, health.
4. **Arrow Flight SQL**, minimal implementation, for the Arrow-native
   client ecosystem (ADBC, JDBC).
5. **Embedded DuckDB** (qdb-duck) offers SQL such as joins and window
   functions over QuasarDB data from the same binary. Client SQL runs
   under the external access policy in ADR-0017.
6. **Security hygiene**: no default cryptographic keys baked into the
   binary, authenticated encryption for tokens, rolling key support,
   short-lived access tokens.
7. **Cloud-native by default**: YAML/env/flag configuration, structured
   logs to stdout, Prometheus `/metrics`, k8s-compatible liveness and
   readiness probes, graceful shutdown draining in-flight streams, and a
   statically linked Linux binary (new static `libqdb_api.a`) so
   deployment is copy-one-file.
8. **SRE-first resilience**: elaborate QuasarDB connection pooling
   (connection reuse is non-optional), a session budget that bounds
   load, circuit breakers, honest fast failure when the cluster is
   down. See Architecture.
9. **Useful statistics**: a Prometheus exposition endpoint with request
   and query latencies, rows/bytes streamed per format, time-to-first-byte,
   pool and breaker state, qdb call durations, Go runtime and build info.

## Non-goals

- **No SPA, no frontend framework, no node/npm anywhere.**
- **No Docker image.** The standalone Docker image and the `qdb-docker`
  integration are out of scope until deployment becomes a concern.
- **No dashboard in the initial scope.** The SSR dashboard is a future
  direction (see Architecture: Dashboard). The routing seam and
  cookie-compatible auth are preserved for it.
- **No Prometheus remote read/write, no CSV table export, no
  `/api/option/*`.** The old server's endpoints that v1 does not carry are
  listed under Compatibility contract, "Explicitly dropped". (The
  `/metrics` exposition endpoint is unrelated to the Prometheus
  remote-storage integration.)
- **No config-file compatibility.** The config format is redesigned. Only
  the wire protocol is compatibility-constrained. Customers' pain is their
  custom client code, not their install scripts.
- **No user management.** Users are managed through QuasarDB itself.
- **No changes to `qdb-api-go` inside this repo.** Where the binding is
  the bottleneck (Architecture: Data plane, the materialization
  constraint), upstream changes are filed and merged separately.
- **No truncate push mode.** The C API's batch-push truncate/backfill mode
  is deliberately not exposed through the REST ingestion API.
- **No multi-tenancy / public-internet hardening** beyond standard TLS and
  auth. This product runs inside customer networks.

## Why this rewrite exists

Two real drivers:

1. **Protocol performance.** The old server materializes entire query
   results as per-cell boxed `interface{}` values, then performs a single
   reflective `json.Encode` over the whole structure, and runs without
   HTTP timeouts, so a large result blows memory and hangs rather than
   failing fast. The time to first byte of a large query is the full
   materialization time.
   Escaping go-swagger matters only because it stands in the way of
   high-performance protocols.
2. **Token and credential hygiene.** The old JWT embeds the user's raw
   `secret_key`, encrypted with an RSA key that defaults to a keypair
   hardcoded in the binary. A token leak is a credential leak, and every
   insecure-mode deployment shares one key.

Additionally, the old codebase accumulated a class of bugs (shared mutable
globals for cluster status, a user's connection pool torn down and
replaced on every re-login, racing in-flight requests) that the new
architecture excludes by construction. The old dashboard is unused, so
the rewrite sheds it.

The rewrite also modernizes the product's posture: proper RESTful resource
modeling where pragmatic, and a binary that feels native in cloud
ecosystems and is trivial to deploy.

## Compatibility contract

The versioning stance: the old server's unversioned API is retroactively
**v1**, frozen, warts and all, and served forever. New endpoints are
minted under `/api/v2/*` only. The canonical spelling of every v1
endpoint is `/api/v1/<path>`. The historical unversioned path is an
alias served by the same handler, never a redirect (ADR-0008).

v1 routes carry no parallel implementation. A v1 route calls its v2
endpoint and converts the answer into the v1 wire shape, and v1 code
lives in its own package (ADR-0007).

The contract covers three endpoints, the login, the query and the tag
listing. The status probes are outside it (Observability and logging).
The three endpoints answer as the old server's code does, except for the
deliberate deviations listed at the end of this section. Where this
section and that code disagree, the code wins (owner, 2026-11-05). A
script run by hand compares the old server and the new one side by side,
and no case of it exercises a deviation. This section is the
specification.

### POST /api/v1/login

- Request: `{"username": "...", "secret_key": "..."}`, the content of a
  QuasarDB user private-key file. An empty or absent username means an
  anonymous login (insecure clusters). The Grafana plugin relies on this.
- Response 200: `{"token": "<opaque string>"}`. Clients treat the token
  as opaque. Its format is this server's alone (ADR-0005). The token is
  the v2 login's access token, which lives `auth.access_ttl`, and the
  refresh token is not returned. The owner requires the v1 login to
  accept the old request data, and lets the token's format and lifetime
  differ.
- Response 401: `{"message": "..."}`, for every failure, a malformed
  body and an unreachable cluster included, because the old server
  answered 401 for every login it could not complete.
- Tokens minted by the old server are rejected. Clients log in again on
  401 (the Grafana plugin clears its token and retries on 401).
- The answer compresses as the query's does (POST /api/v1/query, below).

### POST /api/v1/query

- Auth: `Authorization: Bearer <token>` or the `?token=<token>` query
  parameter. The parameter exists in v1 only, as v2 does not accept
  tokens in URLs.
- Request: `{"query": "..."}`, the object form the Grafana plugin sends.
  A bare JSON string is not accepted.
- A body over 1 MiB, the v2 body cap, is 400 `{"code":400,"message"}`.
  A smaller body whose query text grows past 1 MiB when decoded is 400
  `{"message"}`, because v2 refuses the text. Invalid UTF-8 grows, because
  each invalid byte decodes to the 3 bytes of U+FFFD. The old server
  read a body of any size.
- Response 200: `{"tables": [{"name": "...", "columns": [{"data": [...],
"name": "...", "type": "..."}]}]}`. A column's keys come in the order
  `data`, `name`, `type`, and an empty table name is omitted.
- A query whose text begins with `#sql` runs on DuckDB as it does on v2
  (owner, 2026-11-05).
- Both endpoints compress as the v2 routes do. `Accept-Encoding` is read
  in the client's order and without regard to case. The first of `gzip`,
  `zstd` and `identity` that the client lists and does not rule out with
  `q=0` wins, and nothing is forced (ADR-0012). The
  old server gzipped when the header contained the bytes `gzip` anywhere
  and knew no zstd (owner, 2026-11-07).
- Column types: `blob | double | int64 | string | timestamp | none`. A
  `COUNT(...)` column is an `int64`. The old server's `count` type
  named the same number, and no client told the two apart.
- Timestamps are written in UTC, whatever zone the process runs in
  (owner, 2026-11-06).
- NaN and the infinities are written as `null`, because `encoding/json`
  cannot write them.
- Null cells of every type are JSON `null`, and the column type is taken
  from the last non-null row (`"none"` if every row is null). The old
  server's `"(void)"` and `"(undefined)"` sentinel strings are not
  reproduced. The C API types every null cell `qdb_query_result_none`,
  so no query could produce them.
- Warts preserved verbatim on this v1 endpoint (and only here):
  - A query whose text begins with the literal prefix `find` is routed to
    the tag-find API and returns tables with names only and no columns.
    The match is a raw, case-sensitive, untrimmed prefix test
    (`strings.HasPrefix(query, "find")`). Leading whitespace defeats it,
    and any query starting with those four bytes (`finder ...`, for
    example) is routed too. A find answers each table with
    `"columns":null`.
- Errors: a token failure is 401 `{"code":401,"message":"..."}`, an empty
  body 422 `{"code":602,"message":"..."}`, and a body that does not
  decode or exceeds the cap 400 `{"code":400,"message":"..."}`. Every
  other 400 and every 500 is `{"message": "..."}`.

### GET /api/v1/tags

- Auth: as POST /api/v1/query.
- Request: the optional `?regex=<re>` query parameter, a Go regular
  expression. The Grafana plugin sends it for a template variable query
  `show tags where tag ~ <re>`, and calls the route without it for
  `show tags`.
- Response 200: `{"tables": [{"columns": [{"data": ["tag_01", ...],
"name": "name", "type": "string"}]}]}`. The server lists the entries
  that carry the tag `$qdb.tagroot`, in the cluster's order, and keeps
  the names the regex matches. `data` is empty when no name matches.
- Errors: a regex that does not compile is 500 `{"message": "..."}`, a
  failed find is 400 `{"message": "..."}`, and a token failure is 401
  `{"code":401,"message":"..."}`.
- The answer compresses as the query's does.

### Deliberate deviations

This table lists every place where v1 answers differently from the old
server. No case of the side-by-side comparison exercises an entry of
this list.

| Deviation                                                                                                       | Specified in              |
| --------------------------------------------------------------------------------------------------------------- | ------------------------- |
| a `COUNT(...)` column is typed `int64`, where the old server said `count`                                       | POST /api/v1/query, above |
| the `"(void)"` and `"(undefined)"` sentinel strings are not reproduced                                          | POST /api/v1/query, above |
| timestamps are in UTC, where the old server wrote the process's zone                                            | POST /api/v1/query, above |
| NaN and the infinities are `null`, where the old server's encoder failed                                        | POST /api/v1/query, above |
| tokens minted by the old server are rejected                                                                    | POST /api/v1/login, above |
| the v1 token lives `auth.access_ttl`, where the old server's lived 12 hours                                     | POST /api/v1/login, above |
| bad credentials on a secured cluster are `401` at login, not a blind `200`                                      | ADR-0011                  |
| `Accept-Encoding` is negotiated as v2 does, zstd included, where the old server gzipped on the substring `gzip` | POST /api/v1/query, above |
| a query body, or the query text it decodes to, over 1 MiB is `400`, where the old server read any size          | POST /api/v1/query, above |
| the dropped endpoints answer `404`                                                                              | Explicitly dropped, below |

### Explicitly dropped

`/api/prometheus/read`, `/api/prometheus/write`, `/api/tables/{name}.csv`,
`/api/option/parallelism`, `/api/option/max-in-buffer-size`,
`/api/cluster`, `/api/cluster/nodes/{id}`. None has a known consumer
(the Grafana plugin calls none of them). The cluster endpoints and the
Prometheus remote-storage integration are publicly documented, so the
release milestone's migration notes and the `qdb-documentation` rewrite
cover their removal. v2 provides
cluster-status equivalents.

## Architecture

### Data plane: streaming HTTP + Arrow Flight SQL

One binary, two listeners:

- **HTTP listener** (existing ports): REST control plane, v1 compat
  endpoints, `/api/v2` data plane. HTTP/1.1 and HTTP/2.
- **gRPC listener** (`listen.flight`, default `:40493`): Arrow Flight
  SQL. It always starts, and the port is the configurable part (owner,
  2026-10-13). It serves the certificates of
  `listen.tls.certificate_file` and `listen.tls.private_key_file`, with
  the HTTPS listener's ephemeral self-signed fallback, and has no
  plaintext form (ADR-0018). It is not multiplexed
  onto the HTTP port. gRPC and plain HTTP/2 are indistinguishable at
  accept time (same `h2` ALPN), so sharing a port means either grpc-go's
  shared-port path (`Server.ServeHTTP` through `net/http`, officially
  experimental and slower than its native transport, which defeats the
  purpose) or fragile byte-sniffing. REST-appropriate write timeouts and
  LB idle rules would also kill long-lived gRPC streams.

`POST /api/v2/query` is a streamed response in a content-negotiated format
(ClickHouse-HTTP-style):

| Accept                                | Encoding                                                                   |
| ------------------------------------- | -------------------------------------------------------------------------- |
| `application/json` (default)          | Columnar, one object per column, v2's own shape, streamed as it serializes |
| `application/x-ndjson`                | One JSON object per row                                                    |
| `text/csv`                            | RFC 4180                                                                   |
| `application/vnd.apache.arrow.stream` | Arrow IPC stream, columnar batches                                         |

All formats are produced by one query-execution core with N encoders. v2
uses proper nulls per format instead of the old server's sentinel strings.

Compression, spelled out once. Response compression is negotiated
through `Accept-Encoding` (zstd, gzip), with identity as the default,
and it is not forced. Ingestion symmetrically accepts
`Content-Encoding: zstd|gzip` request bodies. Arrow IPC additionally
supports its own in-format record-batch buffer compression (lz4 or
zstd, part of the IPC spec), which is independent of HTTP-level
compression and also request-negotiable.

A known constraint: the query path is the C API's unwrapped Arrow path,
`qdb_query_arrow`. It builds the result as Arrow columns without a
row-major intermediate and hands them to Go zero-copy, but it is
one-shot. The whole result is materialized before the first byte, and
the C API has no incremental-delivery mode (`qdb_query_continuous` is a
live-query subscription that re-delivers results on a refresh interval,
not a cursor). Streaming therefore overlaps serialization and
transmission with iteration over the materialized batch. That bounds
REST-server memory and gives an early first byte, but it does not
remove the binding-side materialization. Relieving that for queries
requires upstream work (a cursor-style query API), which is out of scope
here. Whole tables take another door. `GET /api/v2/tables/{name}/rows`
reads through the bulk reader's batched Arrow fetch, one fetch of the
batch size at a time, and each batch is encoded and sent before the
next is fetched, so a table read is bounded on both sides. A `SELECT *` of a
whole table is not canonical QuasarDB. The gateway direction raises the
stakes. Large raw `SELECT`s from thin clients materialize in the
gateway, so the session budget is the short-term backstop and upstream
streaming is the long-term relief valve.

### Arrow Flight SQL (minimal)

Decision: Flight SQL rather than plain Flight RPC, implemented minimally.

The rationale: QuasarDB is not a full SQL database. It has no
client-driven transactions (individual queries are atomic), no prepared
statements, and its own query dialect. But Flight SQL treats query text
as an opaque, dialect-agnostic string, and transactions and prepared
statements are optional capabilities advertised through `GetSqlInfo`.
The value of Flight SQL over plain Flight is the existing client
ecosystem: stock ADBC and JDBC drivers work without custom client code.
QuasarDB already maintains an ODBC driver and generally ships
compatibility layers. Having this ecosystem available is a selling point
worth the constraint. The server answers prepared statements without
storing them, with the query text as the handle, because Arrow's JDBC
driver runs every statement as one.

The minimal implementation scope (ADR-0018): `Handshake` (username and
secret, checked against the cluster as the v2 login checks them, answering
the access token) and bearer-token metadata auth, `CommandStatementQuery`
-> `GetFlightInfo` -> `DoGet` streaming Arrow record batches, `GetSqlInfo`
describing the server fully and honestly, and the catalog commands
(`GetTables` from the cluster's table list, `GetCatalogs`, `GetDbSchemas`
and `GetTableTypes` answering the fixed shape of one cluster), and
prepared statements without parameters. Transactions and everything
else return UNIMPLEMENTED.
Ingestion through `DoPut` is a possible later addition and not part of
the minimal scope.

**One query string, two engines** (owner, 2026-10-13). Flight SQL
carries a query as one string with no path and no dialect field, so the
string chooses the engine. A query whose first non-whitespace bytes are
`#sql`, matched case-insensitively and followed by one whitespace
character, runs on DuckDB with the prefix removed, in the style of
BigQuery's `#standardSQL`. Every other query runs on the native engine.
On the Flight port, a connection's `engine` header can make DuckDB the
default for text without the prefix (ADR-0018, Decision 3).
`POST /api/v2/query` honors the same prefix and is the one query route
of the HTTP plane (owner, 2026-10-19). One dispatcher above `internal/qdb` and
`internal/olap` recognizes the prefix and answers the batch iterator the
encoders take, so the HTTP handlers and the Flight server share it and
`internal/flightsql` holds no query code.

**The server stores nothing between calls** (owner, 2026-10-13). The
ticket `GetFlightInfo` answers is the query text, and `DoGet` runs it,
so the two calls of one client may reach different instances behind a
load balancer. `FlightInfo` and `GetSchemaStatement` carry the schema
the engine describes without running the query (ADR-0018, Decision 9).
On a cluster without security a call with no token runs as the
anonymous user. A Flight client whose access token has expired
reconnects, as stock drivers do, and Flight has no refresh path until
that proves to be a problem.

The layering, so nobody re-litigates "Flight SQL vs gRPC". gRPC is the
RPC framework. Arrow Flight is a specific standardized gRPC service
(`FlightService`) whose `FlightData` messages envelope raw Arrow IPC
buffers and whose implementations bypass protobuf serialization on the
hot path, because protobuf itself is a poor container for bulk columnar
data. Flight SQL adds no RPCs, only a standardized command vocabulary
inside Flight's opaque descriptors and tickets, so stock drivers can
operate any conforming server. A custom gRPC service would re-derive
Flight minus the ecosystem and minus the protobuf bypass, so it is
dominated for data transport. QuasarDB-specific control semantics live
on the HTTP plane, and Flight's `DoAction` (application-defined actions,
tolerated alongside Flight SQL) is the escape hatch if a qdb-specific
RPC is ever needed on this port.

There are no hand-authored `.proto` files, because Flight and Flight SQL
protos ship pre-compiled in `arrow-go`. There are no custom gRPC
services. The control plane is HTTP-only.

A gateway note: under the gateway direction (see Strategic context), the
primary Flight SQL client is expected to become QuasarDB's own Python
API. This partially de-risks the minimal-subset bet, because we control
both ends of the connection that matters most, and it means the subset
is chosen with `qdb-api-python`'s needs in the loop. Arrow's official
Flight SQL drivers for ADBC and JDBC are supported clients, because
customers are likely to connect through both, DataFrame frameworks
such as pandas and polars through ADBC. A smoke test per driver in the
e2e harness gates them (ADR-0018).

### Embedded DuckDB (qdb-duck)

QuasarDB's own query language is deliberately limited. `qdb-duck` is the
native C++ DuckDB extension that attaches QuasarDB clusters into DuckDB
(catalog integration, so schemas and tables are visible and queryable).
This project embeds DuckDB into the REST binary through go-duckdb (cgo)
with the quasar extension linked in, behind the `#sql` prefix of
`POST /api/v2/query` (owner, 2026-10-19). DuckDB queries use the endpoint's
streaming, content-negotiated response path. Client SQL cannot access
host files, install or load external extensions, attach another external
database or raise the server's resource limits (ADR-0017, Decision 6).
Tables appear as `qdb.<name>`, and the
`qdb_query('qdb', '<native query>')` table function runs a QuasarDB
query inside DuckDB. go-duckdb's Arrow reader yields the result one
DuckDB vector at a time, so this path streams on both sides, which the
native query path does not (Data plane). ADR-0017 fixes the decisions
below.

**The dependency.** qdb-duck's CI packages the DuckDB libraries with the
quasar extension statically linked inside, in the layout of the C API
package: on Linux and FreeBSD one `lib/libduckdb_bundle.a` without the
qdb_api objects, so this binary links `libqdb_api` itself behind it,
and a dynamic `libduckdb` on macOS and Windows that ships next to the
binary as `libqdb_api` does there. go-duckdb links it through its
`duckdb_use_static_lib` tag on Linux and FreeBSD and `duckdb_use_lib`
on macOS and Windows, with `duckdb_arrow` everywhere (ADR-0017). The
qdb-duck DuckDB submodule and the go-duckdb tag name the same DuckDB
release, and one is bumped only together with the other (owner,
2026-10-13).

**FreeBSD is coverage, not a release target** (owner, 2026-10-15). The
binary is the same on every platform, FreeBSD included, and the
platform is in the matrix for the obscure edge cases it surfaces. No
FreeBSD release is expected.

**One DuckDB instance per user** (owner, 2026-10-13). qdb-duck binds
credentials at `ATTACH` time, and DuckDB gives every connection of an
instance the same view of every attached catalog, so users cannot
share one instance. The instance is a field of the user's pool state
in `internal/qdb`, opened lazily on the user's first DuckDB call, attached
with the user's credentials from the token and the cluster public key
from the config, and closed when the user pool is evicted. Anonymous is
one user. Each request opens one DuckDB connection on the instance and
closes it. User queries never run under a shared service credential.

**Governance is a `duckdb` config block** (owner, 2026-10-13): the
instance's memory limit, worker thread count and spill directory with
its size cap, applied to every instance, plus a cap on live instances.
The defaults are conservative, because DuckDB's own defaults (most of
the RAM, every core) suit a workstation and not a gateway next to
qdbd. The values are the handler's.

**qdb-duck pools its own qdbd sessions** (owner, 2026-10-13).

- Each attached catalog holds up to `duckdb.quasar.max_pool_size`
  lazily opened `qdb_handle_t`, one hundred by default, one per
  operation in flight.
- A table scan leases one handle when it binds and reads every shard
  through it.
- A DuckDB call holds one unit of `pool.max_sessions` while it runs
  (owner, 2026-11-17, ADR-0017, Decision 7).
- Idle handles stay open until detach and are not counted (ADR-0017,
  Decision 7).

**Isolation is logical.** DuckDB is C++ in this process, so a crash
there is a crash of the binary. What the design offers is its own
instances, its own memory limit and no state shared with the native
pool. DuckDB errors arrive as messages through the C API, so the
breaker is not fed from this path.

**Writes.** qdb-duck refuses `INSERT`, `UPDATE`, `DELETE` and
`CREATE TABLE AS`. `CREATE VIEW` and `CREATE SEQUENCE` persist their
metadata as blobs in QuasarDB under the user's credentials, and qdbd
rejects them when the user lacks write permission, which is the
authorization this endpoint relies on (owner, 2026-10-13).

**Errors.** A DuckDB parse, bind or execution error answers `400` with
DuckDB's message as the problem detail, the instance cap answers `503`
with `Retry-After`, and content type, body cap and auth reuse the rows
of ADR-0010.

### /api/v2 endpoint sketch

**This is a very early sketch.** Endpoint shapes, names, and payloads are
decided in ADRs during the v2 milestones. The sketch fixes intent, not
contract. Multi-table ingestion is a hard requirement. `qdb-api-go`'s
`Writer` pushes multiple tables in a single batch-push call
(`qdb_exp_batch_push_with_options`), and the ingest API is designed around
that call. Schema endpoints use the full server-side column-type
vocabulary (`blob`, `double`, `int64`, `string`, `symbol`, `timestamp`).
`symbol` is a distinct schema-level type even though query results
surface it as `string`.

```
POST   /api/v2/auth/login          {username?, secret_key?} -> {access_token, refresh_token, expires_in}
POST   /api/v2/auth/refresh        refresh token -> new token pair
POST   /api/v2/auth/logout         invalidates client state; server-side revocation is a future layer
GET    /api/v2/session             "who am i": session/user/instance introspection (see below)
POST   /api/v2/query               native qdb query, or DuckDB behind a `#sql` prefix (ADR-0018); streamed, content-negotiated; JSON is the array of results, one per batch (ADR-0010);
                                   ?batch_size= sets the most rows per batch (ADR-0010)
POST   /api/v2/rows                multi-table ingest, a $table column routes each row; body content-negotiated
                                   (CSV, NDJSON, Arrow IPC, and the columnar JSON the query answers;
                                   Content-Encoding); push and deduplication modes
                                   via parameters; M2, the contract is the handler's
GET    /api/v2/tables              table names in the cluster's order, qdbd's own $qdb. tables included,
                                   under an optional ?prefix= applied in Go; no pagination; M8
POST   /api/v2/tables              create table (name, shard size, columns); M2, see Tables below
GET    /api/v2/tables/{name}       the table in the create body's vocabulary, $timestamp as the first column,
                                   plus its shard size, TTL and tags; M8
DELETE /api/v2/tables/{name}       remove table; M2, see Tables below
GET    /api/v2/tables/{name}/rows  the table reader: the bulk reader streamed batch by batch;
                                   content-negotiated; optional time range and column selection; M2, the contract is the handler's;
                                   ?where.<column>=<value> keeps the rows whose column holds the value, and pairs join by AND;
                                   ?batch_size= sets the most rows per batch (ADR-0010)
PUT    /api/v2/tables/{name}/tags/{tag}    attach the tag to the table; M8
DELETE /api/v2/tables/{name}/tags/{tag}    detach the tag from the table; M8
GET    /api/v2/tags/{tag}          names of the entries carrying the tag; M8
POST   /api/v2/find                find expression -> {"entries":[...]}, the names it matches; M9
GET    /api/v2/cluster             {"nodes":[...]}: each node's statistics as the binding reads them, its
                                   <ip>:<port> as id, sorted by id; uncached; 503 when a node cannot be read; M8
GET    /api/v2/cluster/nodes/{id}  one node's object, {id} its <ip>:<port>; 404 outside the cluster's endpoints; M8
GET    /api/v2/status/liveness     unauthenticated probe
GET    /api/v2/status/readiness    unauthenticated probe (dials as the REST API's own user)
GET    /metrics                    Prometheus exposition (config-gatable)
```

The exploration routes (M8) take a bearer token like every data route
and read the cluster as the caller's user on a pooled session. The find
core (`Cluster.Find`, a find expression answering entry names) lives in
`internal/qdb` and serves the tag routes and `POST /api/v2/find`, which
the v1 `find` wart wraps (owner, 2026-11-06). qdbd has no tag
enumeration, so no route lists every tag (owner, 2026-11-04).

`GET /api/v2/session` ("who am i") returns the authenticated caller's view
of their session, assembled without any cluster round-trip, so it is
cheap enough to poll. It carries the username (or anonymous), the
cluster URI this server fronts and whether cluster security is enabled,
token introspection (type, issued-at, expires-at, `jti`, logged-in-since
via the `auth_time` claim, which survives refreshes), and the server
version. Whatever user metadata QuasarDB exposes (permissions, for
example) can be added later behind the same endpoint. Secret material is
never echoed back. The primary audience is debugging "who am I logged in
as" and "why am I unauthorized", the most common support questions an
API like this gets.

### Tables: create and delete

Both routes take a bearer access token and answer errors as ADR-0010's
problems. Its status table applies, with the two rows named here.

`POST /api/v2/tables`, `Content-Type: application/json`:

```json
{
  "name": "trades",
  "shard_size": 86400000,
  "columns": [
    { "name": "price", "type": "double" },
    { "name": "venue", "type": "symbol", "symtable": "venues" }
  ]
}
```

`shard_size` is required and is a whole number of milliseconds. The C API
takes that unit, and the REST API adds no duration syntax of its own next
to qdbsh's. A size below 1 or above 9223372036854, the most milliseconds
that fit in a signed 64-bit number of nanoseconds, is `400`. `type` is a word of the schema vocabulary above.
`symtable` is required on a `symbol` column, as the C API requires it,
and refused on any other. `$timestamp` is implied. The route answers
`201` with `Location: /api/v2/tables/<name>` and an empty body, and
`409` when the name is taken.

`DELETE /api/v2/tables/{name}` answers `204` with an empty body, and
`404` when the cluster knows no such name. It removes the table only. A
symtable is its own entry, which other tables may share.

### Resilience and connection management

Operational and SRE concerns are primary. QuasarDB connection reuse is
non-optional. The pool is an explicit, elaborate mechanism, not a
convenience wrapper. The decisions:

- **Session budget**: one configured `max_sessions` for the whole server,
  a predictable ceiling on what this binary imposes on the cluster,
  partitioned into per-user sub-pools with caps. The budget is also the
  overload mechanism. A request past it waits for a session until one
  is free or its caller leaves. Sessions are pooled per user, keyed by (cluster,
  username). A QuasarDB user has one secret key, so every REST session
  of that user dials identically and shares the pool (anonymous is one
  user). Login finds the existing pool or creates one. It does not
  replace or drain one, so in-flight requests are not raced. Idle user
  pools are LRU-evicted. The session id claim (Authentication) is a
  security handle, not a pool key.
- **Circuit breaker, fail fast**: a breaker per cluster opens on
  consecutive connect or timeout failures. While it is open, each new
  call to the cluster fails immediately, and the request answers 503 with
  `Retry-After`. Half-open probes test recovery. There is no hanging, no
  queueing onto a dead cluster and no goodput collapse.
- **Bounds**: a QuasarDB call is bounded by the C API's own socket
  timeout (`cluster.timeout`), because `qdb-api-go` exposes no
  `context.Context` plumbing and a blocking cgo call cannot be cancelled
  from Go. The server adds no deadline of its own to a request, to the
  wait for a session or to a stream write (owner, 2026-10-26). A
  deadline on the Go side could fire only between C calls, so it would
  bound nothing that a client cannot bound by hanging up. Graceful
  shutdown drains in-flight streams on both planes under a configured
  grace, and the listeners close their ports first, so a load
  balancer's next connection is refused and the instance leaves
  rotation.
- All of it (pool occupancy, breaker state, retry counts) is exported
  through `/metrics`.

### Authentication

Authentication is stateless by requirement. Sessions must be long-lived
and freely balanced across multiple REST servers with no shared state.
Because each server must open cluster connections _as the logged-in
user_, the token necessarily carries reconnect material. The design
makes that safe:

- Tokens are JWE (authenticated encryption with modern primitives, not
  RSA-OAEP + A128CBC). A token contains the username and secret, a
  `jti`, a session id claim (stable across refreshes, a security handle
  for features such as logging out a user's other sessions, and never a
  pool key), a session generation claim (minted as zero and read by
  nothing, reserved for the revocation layer below), a `typ` (`access`
  or `refresh`) claim, and an `auth_time` claim (the original login
  time, preserved across refreshes and surfaced as "logged in since" by
  `GET /api/v2/session`).
- **Access tokens** open the data plane and live `auth.access_ttl`,
  15 minutes by default. The default is conservative because the token
  embeds the user's secret, and an operator whose jobs run many queries
  over hours raises it. **Refresh tokens** live `auth.refresh_ttl`,
  14 days by default, and open the refresh endpoint and nothing else.
  An access token is minted by login and by refresh and by nothing
  else, so its lifetime bounds a leaked token.
- **Refresh is cheap and multi-use.** `/api/v2/auth/refresh` takes a
  refresh token, verifies it (the decryption, `typ` and expiry), and
  returns a fresh pair with the same `sid` and `auth_time` under the
  current key. It does not dial the cluster, because the credentials in
  the token were proven at login and re-proving them is a usability
  question rather than a security one, so clients may refresh as often
  as they like. The refresh token is multi-use and slides: the new one
  expires `auth.refresh_ttl` from now, and the old one stays valid until
  its own expiry. A refresh token that is exercised at least once per
  lifetime therefore lives until the keys rotate, which is the remedy
  for a leak (below) and is accepted for a stateless server.
- **Logout is client-side.** `/api/v2/auth/logout` answers success and
  the server forgets nothing, because it holds nothing. The
  administrator's response to a compromised token is a key rotation.
- The v1 token (`/api/v1/login`) is the v2 access token, which lives
  `auth.access_ttl`, without its refresh token. One verifier serves
  every token.
- **Keys from passphrases**: the config holds human-friendly passphrases.
  The actual keys are derived once at startup through argon2id
  (memory-hard, so an attacker brute-forcing a captured token pays
  ~100ms per passphrase guess) and HKDF for fixed-length key material
  and domain separation (the encryption key and the `kid` are derived
  independently). Derivation adds no entropy, so the passphrase still
  needs to be decent. It multiplies the attacker's cost per guess and
  satisfies the AEAD's key requirements.
- **Rolling keys** fall out of the config shape: a list of passphrases,
  where the first is current (minting) and the rest are accepted for
  verification. Tokens carry `kid`. A refresh re-mints under the current
  key, so rotation propagates within one refresh cycle and old entries
  can then be removed.

  ```yaml
  auth:
    token_secrets:
      - "current passphrase" # minting + verification
      - "previous passphrase" # verification only, during rotation
  ```

- **Ease of use over ceremony**: env-var interpolation in the YAML covers
  cloud secret injection. If no secret is configured, the server generates
  an ephemeral key at startup and logs a warning. Dev setups and
  anonymous clusters thus work with zero config, at the documented cost
  that tokens do not survive a restart and do not validate across
  multiple instances behind a load balancer (each instance derives its
  own ephemeral key). Secured clusters require an explicit secret. There
  are no default keys.
- The REST API has its **own QuasarDB user** (`cluster.user_security_file`),
  which it authenticates as on its own behalf, for readiness checks and
  future central coordination.
- **Revocation is deliberately deferred.** The `jti` and generation
  claims make a later revocation layer backed by QuasarDB's key-value
  store (bump the generation on logout, verify with a ~30s in-memory
  cache) purely additive.
- The same token works everywhere: `Authorization: Bearer` on HTTP and
  `authorization` metadata on gRPC (ADBC and JDBC support this natively).
  The Flight `Handshake` RPC accepts username and secret and returns a
  token, so DSN-based clients work.

### Cluster binding: one gateway, one cluster

The cluster URI and the cluster public key are server configuration,
never per-session client input. QuasarDB authentication needs the
username, the user secret and the cluster public key. With the cluster
fixed per process, the public key is fixed with it. This was decided
deliberately, for three reasons:

1. **The public key is a trust anchor**, not a connection parameter. If
   clients supplied the URI and the key at login, the server would
   connect outbound to any endpoint any authenticated caller names (an
   open proxy with SSRF characteristics inside the customer network),
   the trust decision would be delegated to arbitrary clients, and
   tokens, which embed reconnect material by design, would become
   portable cross-cluster credentials. If clients supplied only a URI,
   the server would need a preconfigured key registry anyway, which is
   multi-cluster configuration rather than per-session freedom.
2. **The version pin.** This binary links `libqdb_api` pinned 1:1 to a
   server release. Which cluster it can correctly front is a
   deployment-time property, not a session-time one.
3. **The gateway thesis is locality.** The performance argument is the
   reduce phase running co-located with the cluster. N clusters mean N
   co-located gateways, not one gateway dialing N clusters. Per-session
   clusters would also add a cluster dimension to every piece of the
   resilience machinery (budgets, pools, breakers, readiness, metrics).

The escape hatch, if multi-cluster demand ever materializes, is a
**named cluster registry** in the server config (name -> URI, public key
and own user), selected by name at login, with the name carried as a
token claim and pools, breakers and budgets per named cluster. It is
deferred until someone asks. The door stays open at near-zero cost: an
optional cluster-name claim is reserved in the token, and pools are
internally keyed by (cluster, username) even while the cluster count is
one.

### Configuration

The configuration is a YAML file (which plays well with helm and
cloud-init), overridable by environment variables and flags, with
env-var interpolation inside the YAML for secret injection. There is no
compatibility with the old JSON config.
`examples/qdb_rest.yaml` is the reference config. It lists every key
commented out at its default.

### Observability and logging

- Structured logging goes through the stdlib `slog`, with the JSON
  handler by default and the text handler (key=value) for interactive use.
  The application logs to stdout and does not manage its own log files.
  On a Linux host, systemd captures stdout and stderr, into the journal or
  into a file that the server's unit names. The unit of `qdb-pkg-debian`
  and `qdb-pkg-rpm` names a file (Ecosystem). In Docker and k8s the
  container runtime captures both.
- The logger travels in `context.Context` (`internal/observe`), never as
  a global. The HTTP middleware tags each request context with its id
  (`X-Request-Id`, honored when well-formed, minted otherwise, and always
  echoed) and writes one access line. Auth adds the user and the session
  the same way, and every line logged below inherits those attributes.
  The decision and its rationale are in ADR-0002.
- A Windows service has no stdout, and the binary writes one stream on
  every platform: the installer runs it under a service wrapper that
  captures and rotates stdout and reports the service's lifecycle to the
  Event Log (ADR-0020). No configuration key names a log file.
- `/metrics` (Prometheus exposition) as described under Goals, and the
  Go runtime profiler (`net/http/pprof`, under `/debug/pprof/`) on the
  same mux outside the bearer edge when `observability.pprof` is true, false by
  default. The profiler is the way into a live instance that leaks
  sessions or holds a stuck stream, and it is not a metrics source.
- The status probes are `GET /api/status/liveness` and
  `GET /api/status/readiness`, mirrored under `/api/v2/status/*`,
  unauthenticated, with an empty body and `200` or `503`. Readiness
  dials the cluster as the REST API's own user on every probe
  (ADR-0004). On Linux under systemd the binary speaks the notify
  protocol (`Type=notify`): `READY=1` once every listener is bound,
  `STOPPING=1` when the drain starts, and `WATCHDOG=1` every half of
  `WATCHDOG_USEC` between the two, tied to the serving loop and never
  to the cluster. The probes are an operational
  surface outside the compatibility contract. The unversioned paths are
  kept because load balancers at customer sites are configured with
  them, not because the old server's answers are reproduced.
- The server warns once at startup when the HTTP listener is on and the
  cluster has a public key, because access tokens then travel in plain
  text. Nothing silences it: a deployment whose network already encrypts
  the path, inside a VPC behind a load balancer, reads the line and goes
  on (owner, 2026-10-24).

### Dashboard (future, out of initial scope)

A server-side rendered dashboard (Go `html/template`, `go:embed`, no build
chain) remains the intended replacement for the retired SPA: login, query
console, cluster overview, node detail, table browser. It is not part of
the initial project. The HTTP routing seam and cookie-compatible token
auth are preserved so it can be added without rework.

### Project structure

```
cmd/qdb_rest/          entry point (all platforms; a Windows service is the package's wrapper, ADR-0020)
internal/config/       YAML config + flags + env
internal/tlsconf/      HTTPS certificates (files or ephemeral self-signed; ADR-0001)
internal/auth/         JWE tokens, key derivation, the caller's user
internal/qdb/          session pools, circuit breaker, query execution, ingestion (wraps qdb-api-go)
internal/encoding/     format encoders and decoders: json, ndjson, csv, arrow
internal/celltext/     the parse of one cell's text and the timestamp layout of the text formats
internal/model/        the neutral table representation the layers share, Arrow record batches by indirection
internal/httpapi/      /api/v2 handlers, status probes, middleware, the router
internal/httpapi/v1/   v1 wrappers over the v2 endpoints; the only package that knows the v1 wire shape (ADR-0007)
internal/flightsql/    Arrow Flight SQL server
internal/olap/         embedded DuckDB (go-duckdb + quasardb extension)
internal/query/        one query string to the engine its #sql prefix names (ADR-0018)
internal/observe/      metrics, logging setup
internal/notify/       systemd notify protocol: READY, STOPPING, the watchdog keepalive
docs/                  this brief, ADRs, plans, the project log
scripts/tests/setup/   shared qdb-test-setup (qdbd as a service; copied from qdb-nats-connector)
tests/e2e/             e2e harness (make + shell + curl + one Go tool + one Java file, live qdbd; runs in Buildkite)
vendor/                vendored dependencies (committed)
```

Routing is the stdlib `net/http` (1.22+ pattern routing) or chi, with no
framework and no code generation. Files follow the book pattern:
definitions come before use, and a file reads top to bottom.

## Development standards

- **Go version**: always the latest release, pinned by the `toolchain`
  directive in `go.mod` and bumped promptly when a new one ships. The
  features of the pinned release are fair game where they fit. From 1.27
  these are generic methods (type parameters on method declarations), the
  stdlib `uuid` package (RFC 9562, used instead of vendoring a
  third-party UUID library, for token `jti` claims for example), and
  `encoding/json/v2` and `encoding/json/jsontext` where their streaming,
  strictness or appenders help an encoder (`internal/encoding` writes
  cells through the `jsontext` appenders).
- **CI**: Buildkite, on all platforms. All tests run in Buildkite
  (qdb-nats-connector is the reference for how this should feel). The
  pipeline is authored from scratch for this repo, not carried over from
  the old repo's pipeline. This project doubles as the occasion to
  refactor the shared `qdb-cicd-tools` library, and such improvements are
  made in that repo (tracked as separate work), never as local forks.
  Linux builds statically link the new `libqdb_api.a`.
- **Static checks as gates**: golangci-lint v2 with the gofumpt formatter
  enabled (the same linter stack as qdb-nats-connector), pinned to a
  specific version in-repo and installed by the lint step itself, so the
  pin lives in this repository rather than in the builder image.
- **No package-level mutable state.** `context.Context` flows through
  every call path.
- **Logging** goes through `slog` only, through the context-carried
  logger and its `*Context` methods (ADR-0002). There is no third-party
  logging framework.
- **Style**: small composable functions with descriptive names, files
  that read top to bottom (the book pattern), and explicit over implicit.

## Testing doctrine

The project prefers generative and end-to-end tests over unit tests.
Unit tests exist only where a pure function has genuine logic worth
pinning.

There are three layers, one question each (ADR-0015). The Go tests and
the round trip run in Buildkite on every platform and gate. The stress
and the v1 comparison run by hand (owner, 2026-10-26), because the
Buildkite agents are small and a suite that needs load or a build of the
old server does not belong on them. Every question has a yes or no
answer. Nothing in the repository measures a number: no benchmark, no
timing assertion, no performance budget.

1. **Generative property tests** (`pgregory.net/rapid`, quickcheck-style),
   run against a live qdbd. Is the logic right, for any input?
   - _Format equivalence_: for randomly generated schemas, data, and
     queries, the decoded results of JSON, NDJSON, CSV, Arrow IPC, and
     Flight SQL are identical.
   - _Ingest/read roundtrip_: randomly generated data pushed through the
     v2 ingest endpoint (each input format) reads back exactly through
     the table reader.
   - _Auth properties_: token roundtrip, expiry, key-rotation continuity,
     refresh behavior, generated over the key and claim space.
2. **End-to-end** (the pattern of qdb-nats-connector ADR-007). Does the
   built binary, driven over HTTP like a client, do what a client
   expects? Make, shell and curl orchestrate requests against a live
   qdbd started by the shared `scripts/tests/setup/start-services.sh`
   (qdbd is a persistent service, never started by a test). The suite
   is the `v2` round trip (ADR-0014). It logs in, creates a table,
   ingests generated rows through every input format, and reads and
   queries them back in every format and content coding, with each
   response decoded to CSV and compared byte for byte with the generated
   rows. Nothing is captured and nothing is audited, because the
   expected value is known by construction. The round trip loads no
   dataset, and it grows a step with every endpoint a milestone lands.
   Error rows are Go tests, never e2e cases. Two Flight SQL smoke tests
   drive the built binary through Arrow's official drivers, ADBC from
   Go and JDBC from Java. Each logs in and runs one native query and
   one `#sql` query (ADR-0018).
   The specification is `docs/e2e.md`.
3. **Stress as behaviour**, in the same harness and on rows it
   generates, run by hand. N parallel clients, more than
   `pool.max_sessions`, read one table while the budget gauge on
   `/metrics` is polled, and the assertions are that the gauge never
   exceeds the budget and that every client receives the expected body.
   One client's in-flight stream completes across a graceful-shutdown
   drain while a new connection is refused. Every assertion is pass or
   fail on behaviour. None is a timing or a measured number.

## Milestones

The milestones are ordered by dependency and risk, with no artificial
timelines. Each milestone has entry and exit criteria defined when it
starts.

- **M0 -- Foundation**: repo skeleton, YAML config, logging, TLS, status
  probes, Buildkite CI on all supported platforms (Linux, Windows,
  FreeBSD, macOS, where the CI matrix defines the exact arch and variant
  list, with qdb-nats-connector's pipeline as the reference) with the
  C-API artifact dance (static `libqdb_api.a` on Linux), e2e harness
  scaffolding against a live qdbd.
- **M1 -- v2 query**: auth core (JWE, key derivation, rolling keys),
  connection pool core (budget, breaker, retry), `POST /api/v2/query`
  streamed through all four encoders, bearer authentication,
  `POST /api/v2/auth/login` (access token only), gzip and zstd
  response compression.
- **M2 -- Tables, reader and ingest**: `POST /api/v2/tables` (create),
  `DELETE /api/v2/tables/{name}`, `GET /api/v2/tables/{name}/rows`
  (the table reader: the bulk reader streamed through all four
  encoders) and `POST /api/v2/rows` (multi-table ingest routed by a
  `$table` column, with CSV, NDJSON, Arrow IPC and columnar JSON
  bodies, `Content-Encoding`, and push and deduplication modes) with their
  ingest/read roundtrip property tests per input format, and the v2 e2e
  round trip (login, create, query empty, ingest, read in every format and
  coding, Testing doctrine 2) green in Buildkite.
- **M3 -- v2 auth**: `/api/v2/auth/refresh`, `/api/v2/auth/logout`,
  `GET /api/v2/session`, access and refresh TTL configuration, key
  rotation through refresh.
- **M4 -- Embedded DuckDB**: DuckDB behind `#sql` on `/api/v2/query`,
  backed by go-duckdb with the
  quasar extension linked in from qdb-duck's package, one instance per
  user, the `duckdb` config block, streamed responses through the
  shared encoders, and the round-trip steps, which are the
  native-versus-DuckDB equivalence check (ADR-0017).
- **M5 -- Flight SQL (minimal)**: the `listen.flight` listener,
  Handshake and bearer auth, `CommandStatementQuery`/`DoGet` over the
  shared `#sql` dispatcher that `POST /api/v2/query` also gains,
  `GetSqlInfo`, the catalog commands on a table list core, the
  format-equivalence property test extended with a Flight SQL client,
  and smoke tests through Arrow's Flight SQL ADBC and JDBC drivers
  (ADR-0018). One Flight SQL endpoint serves both the regular QuasarDB
  query and the DuckDB query layer of M4.
- **M6 -- Hardening**: the shutdown grace as a configuration key, the
  startup warning when the HTTP listener serves a secure cluster
  (asserted by the round trip on the secure server's log), the
  listeners closing their ports first during the drain so a new
  connection is refused while in-flight streams finish (ADR-0004), the
  systemd notify protocol (`READY=1` once every listener is bound,
  `STOPPING=1` when the drain starts, written to `$NOTIFY_SOCKET` with
  the standard library and silent when the variable is unset, and the
  `WATCHDOG=1` keepalive at half of `WATCHDOG_USEC`, tied to the
  serving loop), and the drain step of the stress, green by hand.
- **M7 -- Observability**: `/metrics` behind
  `observability.metrics.enabled`, with the series of Goal 9 and the
  pool, breaker and retry state, on both planes where the plane has the
  concept, and on a secure cluster a user label on the pool gauges and
  the query duration histogram; query capture, one line per query on
  both planes with the engine, the plane, the duration, the row count
  and the outcome at `info` and the statement text, truncated, at
  `debug`; the Go runtime profiler (`net/http/pprof`) on the same mux
  behind `observability.pprof`, false by default, for goroutine, heap
  and CPU profiles of a live instance; the round-trip step that scrapes
  `/metrics` and checks the series exist; and the budget step of the
  stress, green by hand.
- **M8 -- Exploration**: `GET /api/v2/tables` and
  `GET /api/v2/tables/{name}` over the existing table cores, the tag
  routes (entries of a tag, attach and detach) over a find core
  in `internal/qdb`, and the
  cluster and node statistics routes, each a step of the round trip
  (the sketch above, M8 rows).
- **M9 -- Drop-in compat**: the v1 endpoints as wrappers that call
  their v2 endpoints: `/api/v1/login` and `/api/v1/query` (and their
  unversioned compat aliases), with a script run by hand that compares
  the live old server with the new one. The outcome replaces the old binary at
  a customer site with no client changes.
- **M10 -- Release**: the work that lives in other repositories, and no
  unit of this one (owner, 2026-11-09): the docs rewrite in
  `qdb-documentation`, with the cluster-endpoint and Prometheus
  remote-storage sections removed and migration notes for them; the
  `VERSION` file's registration in `qdb-release`; and the Windows
  installer running the binary under a service wrapper in
  `qdb-pkg-windows` (ADR-0020).

The ordering rationale. The first deployment is an early preview at a
customer site that needs Flight SQL and DuckDB and has no v1 clients
(ADR-0015). A v1 route wraps its v2 counterpart, so the v2 core must
exist before any v1 route is written (ADR-0007). M1 carries a minimal
login so the query endpoint is exercisable end to end. M2 follows at
once because the e2e round trip needs a table to create, rows to ingest
and a whole-table read that does not materialize, and the endpoints are
cheaper than a fixture the round trip would later throw away. The
ingest is multi-table from the start, because one batch push over
several tables is the common case and the writer already takes several
tables. From M2 on, every milestone closes on CI evidence of the built
binary (ADR-0014, ADR-0015). M3 completes v2 auth before the preview
ships, so the preview exposes no v2 endpoint whose shape or lifetime is
still moving. M4 and M5 are the preview's two features, DuckDB first
because the Flight SQL endpoint serves both query layers and is
designed once. Hardening precedes observability because the drain and
the warning are the preview's operational gaps, and the metrics the
stress's budget step reads arrive with observability. Exploration
follows, and compatibility
comes last because the preview customer does not use the v1 endpoints.

## Versioning and release

- Package version pinned 1:1 to the QuasarDB server release.
- There is one version string location in this repository, a `VERSION`
  file at the repository root. `qdb-release`'s updater rewrites it at
  release time, with the version string format of qdb-nats-connector:
  `3.15.0` for a release, `3.15.0.dev3` for a nightly and `3.15.0.rc3`
  for a release candidate (owner, 2026-11-13). Build metadata (version, commit,
  build time, build mode, arch level) is injected into the binary
  through `-ldflags` at build time, following qdb-nats-connector's
  ADR-011 pattern. No version constants live in source files, and
  nothing is sed-patched during the build.
- Vendoring: the full `vendor/` tree is committed, and `qdb-api-go` is
  updated by version bump only, never patched locally.
- `master` and `3.14.x` both carry this server. `3.14.x` is a patch
  line at `3.14.4.dev0`, and it ships the new config format and the
  dropped endpoints as `master` does (owner, 2026-11-10).
- The branch `archive/go-swagger` holds the old go-swagger server. The
  tags `archive/go-swagger-master` and `archive/go-swagger-3.14.x` mark
  the two tips this server replaced (owner, 2026-11-10).
- The pin branch `3.14.x-20260821-qdb-3.14.2` keeps the old server for
  its customer, and its backports come from `archive/go-swagger`
  (owner, 2026-11-10).

## Risks and open explorations

1. **Static `libqdb_api.a` availability** per platform: the server build
   bundles a self-contained `.a` on Linux only, where `qdb-api-go` links
   it statically. Every other platform links the shared library and
   relies on rpath or loader-path setup (`.envrc`).
2. **qdb-api-go materialization ceiling**: memory is bounded in this
   binary but not in the binding (Architecture: Data plane, the
   materialization constraint), and lifting that ceiling is upstream
   work this project does not control.
3. **Gateway latency shape**: aggregation-heavy queries get dramatically
   faster from thin clients. Small point queries pay one extra
   (in-datacenter, sub-millisecond over persistent channels) hop versus a
   direct native connection. Both shapes are measured before the trade
   is assumed.
4. **Array-typed query results**: the C API defines `array_*` query-result
   value types that `qdb-api-go` currently drops silently. v2 cannot
   return array-valued results correctly until that is fixed upstream.
5. **qdb-duck's handle pool**
   - qdb-duck's handle pool never closes an idle handle before detach,
     and those handles are outside the budget (ADR-0017, Decision 7).
   - A DuckDB call holds one budget unit however many handles it leases
     (ADR-0017, Decision 7).

## Open questions

1. Whether v2 ingestion should also accept the v1 tables/columns JSON
   shape. v2's own columnar JSON is accepted, so that every format the
   read answers is a format the ingest takes (owner, 2026-10-11).
