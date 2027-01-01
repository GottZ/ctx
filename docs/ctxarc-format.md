# The .ctxarc file format, version 2

A `.ctxarc` file holds rows of the [call archive](operations.md#the-call-archive-context_call_archive-and-ctx-callarchive): the requests ctx sent to its models, the answers it read and what is needed to use them again. This page describes the file so that a reader can be written without ctx and without its source. The implementation is `go/internal/callarchive/arcfile`.

The files are made to be read years later. So a file needs no database and no key, the common tools open it, it says in its own header what its fields mean, and it can be checked whole. **It holds prompts and answers of real calls in clear text, credentials included where the archive recorded them. ctx encrypts nothing: whoever moves a file off the host has to.**

```bash
zstd -dc day.ctxarc | head -1 | jq .                                                  # the header
zstd -dc day.ctxarc | jq -c 'select(.id) | {id, pipeline, model, scopes}'             # one line per row
zstd -dc day.ctxarc | jq -r 'select(.pipeline == "dream-eval") | .request // empty'   # bodies as they went out
zstd -dc day.ctxarc | jq -r 'select(.request_b64) | .request_b64' | base64 -d         # one that was no text
```

## The outer form

A file is a chain of [zstd](https://www.rfc-editor.org/rfc/rfc8878) frames. Decompressed one after the other they give text in UTF-8: one JSON object per line, each line ended by a newline (byte `0x0A`, which stands nowhere else; do not split at U+2028, U+0085 or the like).

| Frame | Holds |
|---|---|
| first | one line, the **header** |
| any number | whole lines, at least one, each a **row** |
| last but one | one line, the **trailer** |
| last | the **seal**, a skippable frame |

- Every frame but the seal has a content checksum and no dictionary, and its window is at most 128 MiB. That is the largest window the `zstd` program opens without `--long` or `--memory`.
- Every frame is independent of the others. The bytes of one frame are a zstd file of their own, so frames can be read in parallel, a damaged frame costs its own rows and no others, and a rewrite can copy a frame it does not change.
- A writer begins a new frame when the rows belong to another group of tenants than the ones before, and after a certain length of text (512 MiB unless told otherwise). Neither is a promise a reader may count on: it takes frames of any length.
- The order of the rows is no promise either.

### The seal

The seal is 92 bytes: the magic number `0x184D2A5C`, the length 84 (both little-endian, 32 bits), and the 84 characters `ctxarc-seal sha256 `, 64 lower-case hex digits and a newline. The digits are the SHA-256 of all bytes of the file before the seal. Every zstd reader skips such a frame. Nothing follows it. To check it by hand:

```bash
head -c -92 day.ctxarc | sha256sum
tail -c 84 day.ctxarc
```

The checksums of zstd do not cover every bit of a frame (its header has bits no decoder looks at), and they are 32 bits long. The seal covers all. It tells damage, not forgery: whoever can write the file can write the seal. Against that, keep the SHA-256 of the whole file somewhere else; the index (below) has it.

## The header

`format` and `version` are always there, the others where they apply. ctx writes all but `filters`, which only an export has.

| Name | Meaning |
|---|---|
| `format` | `"ctxarc"` |
| `version` | `2`. A reader refuses a version it does not know |
| `private` | a warning in words |
| `created_at` | when the file was begun |
| `archive` | `id` (uuid) of the file; `range_start` (inclusive, null: no lower edge) and `range_end` (exclusive), between which `created_at` of every row lies; `part`, from 1: a later part holds rows of the same range that came after the first; `generation`, from 1: a higher one replaces a lower one of the same part |
| `ctx_version`, `migration` | the ctx that wrote the file, and the highest schema migration of its database: which columns the rows have |
| `limits` | what a reader has to be ready for: `window_bytes`, no frame has a larger window, and `line_bytes`, no line is longer |
| `fields` | the meaning of the names in a row line, in words |
| `filters` | the selection the file was made with, for a file `ctx-callarchive export` wrote. Without it the file holds every row of its range |

## A row

The names of a row line are the columns of the table `context_call_archive`, rendered as PostgreSQL's `to_jsonb` does (`bytea` as `"\\x…"`, timestamps in ISO 8601, numbers with all their digits), and these:

| Name | Meaning |
|---|---|
| `request`, `response`, `inputs` | the request body as it went to the backend, the answer as ctx read it, what the prompt was built from: the bytes as text. `null`: the column was NULL. `""`: it was empty |
| `request_b64`, `response_b64`, `inputs_b64` | in place of the plain name, where the bytes are not valid UTF-8: base64 (RFC 4648, with padding). Exactly one of the two names stands in the line |
| `request_sha256`, `response_sha256`, `inputs_sha256` | SHA-256 of the bytes (not of their JSON form), lower-case hex; `null` where the body is |
| `scope_tenants` | the tenant (uuid) that owned each entry of `scopes` when the file was written, in the same order; `null` for a scope nobody owned. May be missing: nobody asked |
| `log` | who made the call, from its row in the LLM log: `api_key_id` and `consumer_id`, each a uuid or `null`, both always there; both `null`: neither, a call ctx made for itself. `log` is `null` or missing when no such row is known |

The columns `request_z`, `response_z` and `inputs_z` are the same bodies compressed; they do not stand in the file. The columns `stored_bytes` and `codec`, which do, are about that form.

`id` and `created_at` are in every row, and no other line has a name `id` at its top level. An `id` stands in a file once. Uuids are in lower case with hyphens. A name stands at the top level of a line once, and names differ by case. An entry of `scopes` or `block_ids` can be `null`: the table allows it.

## The trailer

It begins with the bytes `{"trailer":true`, which no row does.

| Name | Meaning |
|---|---|
| `trailer` | `true` |
| `rows` | the number of row lines |
| `row_ids_sha256` | SHA-256 over the `id` of every row line, in the order of the lines, each followed by a newline |
| `counts` | the writer's own account, where it kept one. An export says here what it held back (`skipped_credentials` and others), and in `missing_days` which days it lacks because their file could not be read (`-partial`); a file from which deleted rows were taken says how many went since the generation before (`rows_erased`) |

```bash
zstd -dc day.ctxarc | jq -r 'select(.id) | .id' | sha256sum
```

A file without a trailer is not whole.

## What a reader has to do

- Pass over names it does not know, in every object. A later writer may add some without a new version.
- Refuse another `version` than those it knows. A new version is one an old reader would misread.
- Not trust the file: it is foreign input, and a few kilobytes can decompress to gigabytes. Check the window in the frame header before decompressing, and give the length of a line and the number of ids a bound. The bound of ctx is 1 GiB for the longest line, and it writes no longer one unless told to: its recorder holds at most 128 MiB of a row, and JSON writes a byte as at most six characters.
- Escape what it prints: the contents may carry control characters.

`ctx-callarchive verify FILE` ends with status 0 only if

- the frames are as described above, each with a good checksum, and the seal has the SHA-256 of the bytes before it, with nothing behind it;
- the header is one of a version it knows, no window and no line, its own included, is larger than its limits, and every `created_at` lies in its range;
- every line is a JSON object without a name twice at its top level, and every row has an `id` no other has, its three bodies, and for each the SHA-256 it gives;
- `scopes`, `block_ids`, `scope_tenants` and `log` have the form described here, so that the index says what the rows say;
- the trailer has the number of the rows and the digest of their ids.

It does not judge the other columns: what stands in them is what the table held.

## The index: .ctxidx

`ctx-callarchive index FILE -out X.ctxidx` reads a file and writes down which tenants, scopes, callers and blocks its rows name, so that it can be told which files a request for access or erasure needs without opening them. It is made from the file alone and can be made again at any time. It holds names and ids, no contents.

An index is one JSON object on one line in one zstd frame.

| Name | Meaning |
|---|---|
| `format`, `version` | `"ctxidx"`, `1` |
| `file` | the file it belongs to: format `version`, `bytes`, `sha256` of the whole file, `plain_bytes` (the text), `longest_line` |
| `archive`, `ctx_version`, `migration`, `filters` | as in the header |
| `rows`, `first_row`, `last_row` | how many rows, the lowest and the highest `created_at` |
| `scopes` | one entry per scope and owner: `scope`, `tenant_id` (null: none named), `rows` |
| `tenants`, `pipelines`, `sensitivities`, `api_keys`, `consumers` | the number of rows that name each |
| `block_ids` | the id of every block a row names, sorted, each once |
| `rows_without_scope`, `rows_without_tenant`, `rows_without_pipeline`, `rows_without_sensitivity`, `rows_without_block_ids`, `rows_without_log` | rows that do not say it, or have an entry that says nothing. While one of these is not 0, a question about that field cannot rule the file out |
| `rows_without_caller` | rows of which it is known that neither an API key nor a consumer made the call |
| `frames` | the frames with rows: `offset` and `bytes` in the file, `plain_bytes` and `rows` of the row lines, the `tenants` that own their scopes, `rows_without_tenant` |

One frame of a file, by its entry in the index:

```bash
tail -c +$((offset + 1)) day.ctxarc | head -c $bytes | zstd -dc
```

## Copies of the erasure orders: .ctxord

The directory of the archive's files also has the erasure orders of the database ([operations](operations.md#erasure-orders-and-the-report-manage-call-archive-report)): which rows were deleted, and must not come back from a file. One file has the orders of one deletion. Its name is `<deletion_id>.o<orders>.c<complete>.ctxord`, with the number of its orders and how many of them are complete. Both only grow. Of several files of one deletion the one with the higher numbers has all that the others have; ctx removes those once it is on the disk. A name that ends in `.ctxord.tmp` is a file that is not finished.

It is text: JSON objects, one a line, each line with an end. The first is the header.

| Name | Meaning |
|---|---|
| `format`, `version` | `"ctxord"`, `1` |
| `about` | what it is, in words |
| `deletion_id` | the purge, clear or tenant delete that gave the orders |
| `orders`, `complete` | as in the name |

Then follows a line for each order, in the order they were given in. The names are those of `context_call_archive_erasures`.

| Name | Meaning |
|---|---|
| `id` | of the order |
| `reason` | `purge`, `clear` or `tenant_delete` |
| `covers` | which rows it takes: `blocks` (every row that shows one of `block_ids`), `scopes` (every row that names one of `scopes`, up to `as_of`) or `scopes_without_blocks` (of those the ones that show no block, whose call began up to `as_of`) |
| `block_ids`, `scopes` | one of the two, by `covers` |
| `as_of` | up to when it takes rows |
| `tenant_id` | the tenant whose data went; null: whoever owned the scopes |
| `actor_key_id` | the API key that asked for it, or null |
| `created_at`, `completed_at` | when it was given, and when the deletion was done with it; `completed_at` is null while the deletion runs, and when it stopped part-way |

The id of the request is not there: a caller can write into it what he wants.

The last line is the seal, `{"sha256":"…"}`, with the SHA-256 of all bytes before that line: `head -n -1 FILE | sha256sum`. A file without one that fits is not whole. A reader refuses another `version` and a `covers` it does not know: an order that is misread brings deleted rows back. It passes over other names it does not know.

## Version 1

What `ctx-callarchive export` wrote before version 2. One frame, no seal. The header has `format`, `version` (`1`), `private` and `filters`. A row has every body in base64 under its plain name, and neither `scope_tenants` nor `log`. The trailer has `trailer` and `counts`, whose `rows` is the number of rows. ctx still reads it.
