# internal/httpapi/v1 -- Agent Instructions

Scope: the v1 compatibility surface, the old server's login, query and
tag listing at `/api/v1/<path>` and at their unversioned aliases. The
package-wide Go rules and the test fixtures are in `internal/AGENTS.md`,
and the v2 handlers these routes call are in `internal/httpapi/AGENTS.md`.

- Every v1 route calls its v2 endpoint in process through the v2 router
  that `NewHandler` takes, and converts the answer (ADR-0007). v1 and v2
  then share one implementation, at the cost of an in-process request per
  v1 call. No v1 route calls `internal/qdb`, `internal/query` or
  `internal/auth`.
- Each route is registered twice, at `/api/v1/<path>` and at its
  unversioned alias, and records its duration under the path it was
  registered at (ADR-0008). The inner v2 call records under its v2
  route, so one v1 request counts once under each.
- The login forwards the body as `application/json`, answers `{"token"}`
  with the v2 access token, drops the refresh token, and answers every
  failure 401 `{"message"}`, unreachable cluster included (owner,
  2026-11-05). The token lives `auth.access_ttl`, and a v1 client logs
  in again on a 401.
- The query reads `{"query"}` under any Content-Type, as the login reads
  its body. It reads at most `httpapi.MaxBodyBytes`, the v2 cap.
- No token is 401 `{"code","message"}`, an empty body 422 code 602, and a
  body that does not decode or exceeds the cap 400 code 400. The 400 with
  code 400 is the shape the old server's framework, go-openapi, answered
  for a body it could not read. The old server authenticated before it
  bound the body, so before it answers a body error, the query asks
  `GET /api/v2/session` whether v2 accepts the token. That route makes no
  cluster call. A 401 there answers 401, so an expired token outranks a
  refused body.
- The token is the `Authorization` header without one optional,
  case-sensitive `Bearer `, then `?token=`, each forwarded as the v2
  bearer, the first that is not 401 winning. v1 forwards the token and
  verifies nothing itself (ADR-0007).
- Each route is wrapped in `httpapi.WithCompression` at registration, so
  a v1 answer compresses by the v2 rule (ADR-0012) and carries `Vary`.
  The handler writes the old body plain, and the inner v2 request
  carries no `Accept-Encoding`. The differences from the old server's
  substring test are a listed deviation (`docs/brief.md`, Deliberate
  deviations).
- A query asks the v2 query for Arrow, because typed arrays give the old
  cell values and the null typing directly. It holds the whole result
  before it writes, because the old body lists every cell of a column
  before the next column, and nothing caps that result (owner,
  2026-11-06). It answers no table for no rows, else one table without
  a name. A column's word is `none` when every cell is null. The five
  old types keep their words and their `encoding/json` cells. Timestamps
  are in UTC whatever zone the process runs in (owner, 2026-11-06), and
  NaN and the infinities are null, because `encoding/json` cannot write
  them. Any other type answers its Arrow name and its v2 JSON cell
  through `encoding.JSONCell`, because only DuckDB answers such a type
  and no old client sends `#sql` (owner, 2026-11-06).
- A query that begins with `find` calls `POST /api/v2/find` and answers
  one table per name with `"columns":null`.
- The tag listing calls `POST /api/v2/find` with
  `find(tag='$qdb.tagroot')` and answers one table without a name,
  holding one `string` column called `name`. The optional `?regex=` is a
  Go regexp that keeps the names it matches, in find order. A regex that
  does not compile is 500 `{"message"}`, checked after the token and
  before a find failure, in the old server's order. The old swagger
  example named the table `tags` and the column `tag`, and the old
  handler wrote neither, so the handler is followed.
- A v2 401 is 401 `{"code","message"}`, a 400 or 413 is 400
  `{"message"}`, and anything else is 500 `{"message"}`. A v2 query
  that aborts its response after the first byte is 500 `{"message"}`
  too, because v1 has written nothing to its own client yet (owner,
  2026-12-15). A 503 is 500
  too, because the old server answered 500 when it could not lease a
  session (owner, 2026-11-06). v1 caps the raw body at the v2 cap, so a
  v2 413 comes only from a query text that grows past the cap when
  decoded. Invalid UTF-8 grows, because each invalid byte decodes to the
  3 bytes of U+FFFD.
- Every body goes through `writeV1JSON`, which encodes as the old server
  did: no HTML escaping and a trailing newline.
- Tests: one test per route over `cluster.Each`, each row at both
  spellings, against the v1 router nested over `httpapi.NewHandler`.
