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
  name, and `MaxBatchSize` is the largest.
- Every result is a `Batches`, a sequence of lent record batches that is
  never empty. Its doc comment holds the lending rules.
- `Rebatch` cuts a batch that weighs more than a bound into zero-copy
  slices within the bound. A weight function says what each row weighs. A
  single row that alone weighs more goes out on its own. `WeighOne` makes
  the bound a row count, and `WeighBodyBits` makes it the bits of an IPC
  message body: values, offsets and validity bitmaps.
  `MessageOverheadBytes` bounds the rest of the message from the schema
  alone: the metadata, the buffer padding, the last offset of each
  offset buffer and the rounding of bits to bytes. `Rebatch`
  lives here because it is pure Arrow. `internal/query` calls `Rebatch` on
  every result, and `internal/flightsql` calls it on every batch it writes
  to the Flight wire.
