# internal/model -- Agent Instructions

Scope: the neutral table representation. Package-wide Go rules:
`internal/AGENTS.md`.

- `model` holds the types the layers hand each other and that no one of
  them owns, and `EmptyBatch`, the schema-only batch that the table
  reader and the DuckDB query both answer for a result of no rows. A type belongs here when at least two packages share it and
  it describes data. The package is Arrow by indirection. The record
  batch is the representation, and a consumer that needs the shape of a
  table takes a `model` type and never an `internal/qdb` or
  `internal/encoding` one.
- The package does no I/O, logs nothing, and knows no wire format and no
  C API. It imports `arrow` and the standard library only, so both
  `internal/encoding` and `internal/qdb` import it and it imports
  neither. A type that needs the binding stays in `internal/qdb`, and a
  type that needs a format stays in `internal/encoding`.
- The type states its ownership: who releases a batch, and when.
- `BatchSize` is the default and the smallest batch size a client may
  name, and `MaxBatchSize` the largest.
- `Batches` is the lent, never-empty sequence of record batches that
  every result is, and its doc comment holds the lending rules.
- `Rebatch` cuts any `Batches` into batches of n rows, and only the last
  has fewer. `ConcatBatches` joins batches of one schema, and `Rebatch`
  and the test fixtures use it. Both take the allocator their copies
  come from. They live here because they are pure Arrow and several
  packages share them.
