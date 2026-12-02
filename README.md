# bulk-import-api

Bulk membership CSV import over `net/http`, Go standard library only.

## Endpoint

`POST /imports?batch=<id>&mode=lenient|strict`

- `batch` is required; a missing value returns `400` with code `missing_batch`.
- `mode` defaults to `lenient`; any value other than `lenient` or `strict`
  returns `400` with code `invalid_mode`.
- The request body is the raw CSV text.

The handler is `*importapi.Importer`, which implements `http.Handler` and can be
exercised directly with `httptest.NewRecorder()`.

## CSV rules

- An optional UTF-8 BOM is stripped from the very start of the file only.
- Quoted fields may contain commas and line breaks; `""` inside a quoted field
  is a literal `"`.
- Fields are never trimmed: leading/trailing spaces are part of the value, so a
  padded `member_no` fails `invalid_format`.
- A field may only be quoted when the quote is its first character.
- CRLF, LF and lone CR all terminate a physical line. A record with an embedded
  newline spans several physical lines; `line` in the report is the first one.
- A physical line containing only spaces/tabs is blank: it is not a record but
  it still consumes a line number.

## Header

Must contain `member_no`, `phone`, `level`, `joined_on`; `name` is optional and
unknown columns are ignored. Matching is case sensitive and the BOM does not
belong to the first column name.

- Missing columns: `400`, code `missing_column`, with the missing names listed
  alphabetically in `columns`.
- A column name repeated in the header: `400`, code `duplicate_column`.

## Body-level errors

- Unparseable CSV (e.g. an unterminated quote): `400`, code `malformed_csv`;
  no row is processed.
- More than 1000 data records: `413`, code `too_many_records`. Exactly 1000 is
  accepted. Blank lines do not count as records.

## Per-row validation

At most one error per field; all of a row's errors are reported in the order
`member_no`, `phone`, `level`, `joined_on`, `name`.

| Field       | Rule                                            | Code             |
| ----------- | ----------------------------------------------- | ---------------- |
| `member_no` | 6–12 uppercase letters or digits                | `invalid_format` |
| `phone`     | 11 digits starting with `1`                     | `invalid_format` |
| `level`     | `basic`, `silver`, `gold`                       | `invalid_value`  |
| `joined_on` | real `yyyy-mm-dd` calendar date                 | `invalid_date`   |
| `joined_on` | later than today (today itself is allowed)      | `in_future`      |
| `name`      | when present and non-empty, at most 20 chars    | `invalid_length` |

If a row's field count differs from the header's, the row reports exactly one
error: field `row`, code `column_count`, and no field is validated further.

`member_no` also has two more checks, in priority order after the format check:
`duplicate_in_batch` (same value earlier in the file, whether or not that row
was valid), then `conflict` (value exists in storage with different content).
A stored row whose content matches exactly is `unchanged`: counted as a success
and not written. Comparison uses `name` as `""` when absent.

## Report

```json
{
  "batch": "B1",
  "mode": "lenient",
  "total": 6,
  "imported": 2,
  "unchanged": 0,
  "rejected": 4,
  "errors": [{ "line": 3, "field": "phone", "code": "invalid_format" }]
}
```

`total` is the record count and `imported + unchanged + rejected == total`.
`errors` is sorted by line then by the field order above, and is `[]` (not
`null`) when empty.

- `lenient`: error-free rows are written in line order; the response is `200`.
- `strict`: if any row is rejected nothing is written, `imported` is `0`, and
  the response is `422`; the report is otherwise identical. Rows that would
  have been imported are reported as `unchanged` so the counts still sum.

## Batching, retries and atomicity

- A batch is remembered by `(batch, exact body, mode)`. Repeating it returns the
  first saved response and writes nothing further; the same `batch` with a
  different body or mode returns `409` with code `batch_conflict`.
- A strict rejection is remembered too.
- If a write fails mid-batch the whole batch is rolled back (via the store's
  `TransactionalStore` transaction, or a journal plus `DeleteStore`), the
  response is `500` with code `store_error`, and the batch is **not** remembered
  so the caller may resubmit it as new.
- The handler serialises batches with a mutex, so two identical concurrent
  submissions produce one write and identical responses.

## Storage interface

```go
type MemberStore interface {
    Get(memberNo string) (Member, bool)
    Put(m Member) error
}
```

`MemoryStore` is the in-memory implementation used by the tests; it implements
`TransactionalStore`, offers `FailNthWrite(n)` to inject a write failure, and
exposes `All`, `Len` and `Puts` for assertions.

## Tests

```
go test -race ./...
```

The acceptance scenario (six-record file, clock at 2026-12-01) lives in
`acceptance_test.go`; behaviour and edge cases are in `importer_test.go` and
`edge_test.go`.
