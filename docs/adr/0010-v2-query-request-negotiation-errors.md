# ADR-0010: v2 query: request, negotiation and errors

Status: accepted
Date: 2026-09-15

## Context

`POST /api/v2/query` is the first v2 data-plane endpoint, and the shapes
it fixes (how the query arrives, how a format is chosen, what an error
looks like, how a caller authenticates) are the shapes every later v2
endpoint inherits. The brief fixes the format table and the bearer
scheme (`docs/brief.md`, Data plane and Authentication) and leaves the
endpoint contract to an ADR ("/api/v2 endpoint sketch"). Clients that
parse these shapes are customer code and the future thin client APIs,
so a change after release is a protocol change.

## Decision

### Request

1. **The query is the request body**, `text/plain` or `application/sql`
   (absent counts as `text/plain`, and anything else is 415). The body
   bytes reach the engine unchanged, with no transcoding and no trimming,
   except that a `#sql` prefix (ADR-0018, Decision 3) is stripped and
   sends the rest to DuckDB. A charset parameter is neither honored nor
   checked.
   An empty or blank body reaches the cluster like any other query.
2. **The body is capped at 1 MiB**, and over it the answer is 413. A
   QuasarDB query is a line of text.
3. **One way in**: `POST` with the body. There is no `?query=` and no
   `GET`. A GET form can be added later without touching this one.
4. **`?batch_size=<rows>` sets the most rows per batch** of the result,
   a whole number from 2048 to 65536, and 2048 when absent. No batch has
   more rows, whichever engine runs the query, and no row is copied to
   fill a batch. A native result comes in batches of exactly that many
   rows, the last one shorter. A table read and a `#sql` result keep the
   batches their engine hands over, cut where one is too large, so a
   `#sql` result comes in DuckDB vectors of 2048 rows whatever the size.
   Anything else is 400. The lower end is the default, so a client can
   ask only for batches no smaller than the ones the server sends anyway,
   and never for one JSON element per row. The upper end was not
   measured. The
   table reader, `GET /api/v2/tables/{name}/rows`, takes the same
   parameter.

### Response

5. **`Accept` selects the encoder**: `application/json` (columnar, the
   v2 shape), `application/x-ndjson`, `text/csv`,
   `application/vnd.apache.arrow.stream`. The listed media ranges are
   read in order, and the first one that an encoder matches and the client
   does not rule out wins. A weight of zero rules a media type out
   (`text/csv;q=0`), and no other weight is read. An absent header and
   no match mean JSON, also when the client rules JSON out. A wildcard
   such as `*/*` names no format and matches no encoder.
6. **200, `Content-Type` from the encoder, body chunked.** The status is
   decided before the first byte: a native batch is materialized before
   anything is written, and DuckDB answers a `#sql` query's errors
   before its first batch, so every engine error is known up front. The
   JSON body is a top-level array of results, one per batch of at most
   the request's batch size, for either engine (owner, 2026-10-19). A
   failure in the middle of the stream aborts the connection, so an
   HTTP/1.1 or HTTP/2 client never reads the truncated body as
   complete. An HTTP/1.0 response has no chunks, so its client notices
   the abort only when the cut body does not parse, as a JSON array
   without its end or a compressed body without its trailer does. The
   server logs the failure, and no status reports it.

### Errors

7. **Every v2 error is an RFC 9457 problem details body**,
   `application/problem+json`, with `status`, `title` (the status text)
   and `detail`. `type` and `instance` are omitted (`about:blank`, and
   the request id is already the `X-Request-Id` header). A 200 never
   carries an error body, because the status line is the one signal
   every client, `curl -f` and every retry policy reads.
8. **The status says who failed**, because load balancers and service
   meshes act on it. A run of 5xx ejects a backend, and a client typing
   invalid queries must not eject a healthy gateway.

   | Condition                                          | Status                                                |
   | -------------------------------------------------- | ----------------------------------------------------- |
   | unreadable body                                    | 400                                                   |
   | body over the cap                                  | 413                                                   |
   | `Content-Type` not text                            | 415                                                   |
   | no bearer                                          | 401, `WWW-Authenticate: Bearer`                       |
   | bad, expired or non-access bearer                  | 401, `WWW-Authenticate: Bearer error="invalid_token"` |
   | the secure cluster refused the token's credentials | 401, `WWW-Authenticate: Bearer error="invalid_token"` |
   | the cluster answered, whatever it said             | 400, `detail` the binding's message                   |
   | the cluster unreachable or timed out               | 503                                                   |
   | the breaker open                                   | 503, `Retry-After` in whole seconds, rounded up       |
   | the DuckDB instance cap is full (a `#sql` query)   | 503, `Retry-After` in whole seconds, rounded up       |
   | the caller's context ended                         | nothing on the wire, one debug line                   |
   | the REST API itself failed                         | 500                                                   |

   A credential the secure cluster refuses is the token failing, so it
   answers as an invalid token does, and the client logs in again. The
   login answers its own refusal without a challenge (ADR-0011). An
   answer from the cluster is the caller's problem, whether it is an
   invalid query, an unknown table, a denied access or an oversized
   reply. That is the same line the breaker draws. An unreachable
   cluster is 503, which is honest because the readiness probe fails in
   the same moment. 500 is reserved for this process, for a column the
   encoder cannot encode or a panic.
   Unknown paths and wrong methods keep the stdlib mux's plain-text 404
   and 405.

### Bearer

9. **`Authorization: Bearer <token>`**, with the scheme case-insensitive
   (RFC 9110) and one token. There is no `?token=` and no cookie. v2
   does not carry a token in a URL.
10. **The token's `typ` must be `access`.** A refresh token is a
    credential for `POST /api/v2/auth/refresh` only, never for the data
    plane. The v1 12h token is an access token.
11. **The middleware is applied per route, never to the mux**, so the
    probes and the login are unauthenticated. There are no anonymous
    requests. An anonymous caller logs in with empty credentials and
    receives a token.

## Consequences

- Every later v2 endpoint writes errors through the same problem helper
  and authenticates through the same middleware. The table above grows
  rows, never a second shape.
- Refining 400 into 403 or 404 per the binding's error type is a
  one-row change when a client needs it.
- A `GET` form or a `?format=` parameter can be added without breaking a
  client that follows this contract. Ranking by `q` weights would change
  the answer for a client that lists a format with a lower weight first,
  such as `text/csv;q=0.1, application/json`.
- A result under the encoder's buffer goes out when the handler returns,
  which is at once. Nothing flushes per write.

## Alternatives rejected

| Alternative                                               | Why not                                                                                                                      |
| --------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| A JSON envelope or `?query=` for the query                | the query is the resource's whole input, and a format or a database belongs in a header or config                            |
| `?format=`, or 406 on no match                            | one mechanism, the brief's table, and an unmatched `Accept` still gets the default                                           |
| A house error envelope                                    | RFC 9457 has a registered media type and a fixed vocabulary a client parses without knowing us                               |
| 500 for every cluster error, or 200 + error               | a run of 5xx ejects a healthy gateway, and a problem under 200 is parsed as a result                                         |
| An `ErrorType` to status table now                        | no client asks for it yet, and one row when one does                                                                         |
| Not checking `Content-Type`, no body cap                  | one comparison turns a JSON body into a clear 415, and one line bounds what a request can read                               |
| A writer that flushes per encoder write                   | the encoder's and `net/http`'s buffers already stream, and a flush only adds chunk frames                                    |
| Deferring the `typ` check to M3                           | one line, and a refresh token is never a data-plane credential                                                               |
| 403 for a refused credential                              | the cluster never accepted the identity                                                                                      |
| A JSON object for a native query and the array for `#sql` | one route would answer two JSON shapes by its query text, and the dispatcher would need two result paths (owner, 2026-10-19) |
| One JSON object merging every batch                       | a columnar object finishes column one before column two starts, so it cannot stream                                          |
| 400 for a refused credential                              | it blames the request, and the token is what failed                                                                          |
| Exact batches of `batch_size` rows                        | joining DuckDB vectors and short fetches copies the rows of every such batch (owner, 2026-11-30)                             |
| No lower end for `batch_size`                             | a size of 1 makes one JSON element per row (owner, 2026-11-30)                                                               |
| A default `batch_size` of 65536                           | the default of 2048 keeps the server's memory low (owner, 2026-11-30)                                                        |
| Skipping the rebatch when no `batch_size` is given        | it would be a second result path beside the one every result takes (owner, 2026-11-30)                                       |
| `batch_rows`, or a request header, for the batch size     | the owner picked the query parameter `batch_size` (owner, 2026-11-30)                                                        |

                                     |

| A section in the brief | endpoint shapes are decided in ADRs during the v2 milestones (`docs/AGENTS.md`, ADRs) |
