# vector package invariants

`go.kenn.io/kit/vector` owns the backend-neutral parts of an embedding
pipeline. Preserve these invariants when changing it.

## The storage boundary is the point of this package

- The core `vector` package must not import `database/sql`, a driver, or
  any backend client, and must not construct backend SQL. The `Fill` and
  `Search` flows reach storage only through the `Store[K, G]` interface.
- Persistence is a function of the caller's source system. Backends live
  in their own subpackages (e.g. `vector/sqlitevec`) so a caller wiring
  one backend never pulls another backend's driver. New backends
  (pgvector, duckdb) go in sibling subpackages, not into the core.
- Backends own query construction. The differences between sqlite-vec
  `vec0 MATCH`, pgvector `<=>`, and duckdb `array_distance` belong behind
  `QueryGeneration`, never in the core flows.

- `sqlitevec` never imports a SQLite driver or extension binding. Callers
  register the extension for their chosen driver; CGO settings do not choose
  a driver. Keep the modernc consumer test in a separate package so a mattn
  test import cannot conceal a link dependency.
- `sqlitevec` never passes a cancelable context to a statement that writes a
  `vec0` table, drops it, or looks up its rows, because an interrupt there can
  crash the process: use `execVec` for writes and drops, and `warmRowLookup`
  before long reads. Start its write transactions with `beginWrite`, so the busy
  timeout applies.

## Encoded vectors must be usable for cosine distance

- Blank text is never sent to an encoder. `Split` omits blank windows so `Fill`
  stamp-saves blank documents without vectors; `EncodeBatched` rejects manually
  supplied blank chunks before any encoder call with an error wrapping
  `ErrEmptyEmbeddingInput`. Blank means every rune is whitespace, invisible
  formatting (category Cf: zero-width space and joiners, byte order mark, soft
  hyphen), or a control character — see `blank` in `blank.go`, the one place
  that rule lives. Runes that only render as blank but belong to visible
  categories, such as U+2800 and U+3164, are content and stay. Widening the
  rule beyond invisible runes needs a concrete failing input, not a hunch: a
  false positive silently drops a document from the index.
- `EncodeBatched` rejects encoder output that has the right vector count
  but cannot participate in cosine distance — a non-finite component or a
  zero-norm vector — with an error wrapping `*InvalidVectorError`. `Fill`
  and `Search` route every encode through it, so faulty endpoint output
  never reaches a `Store`. Do not weaken this to a skip or a warning: a
  stamped invalid vector looks complete forever and silently poisons
  search rankings.

## Fill batches without losing document boundaries

- Fill packs chunks across documents in one scan page. A call holds at most
  `DefaultFillBatchSize` (32) chunks, or a positive `WithBatchSize`, and at
  most `DefaultFillBatchTokens` (16384) estimated tokens. The estimate counts
  an ASCII rune as a quarter token and any other rune as one, so CJK text is
  never undercounted. A chunk over the budget goes alone. The per-document
  path runs only for a nil encoder.
- Without `WithFillBatchErrorIsolation`, a shared-call error is diagnosed per
  document only when `WithFillEncodeError` is set, so one bad document stays
  skippable. An explicit nil classifier diagnoses nothing.
- `WithBatchTokenBudget` replaces Fill's estimate with the caller's
  conservative per-input token upper bound. The vector package does not choose
  a tokenizer or alter input text; the estimate only sizes encode calls.
  Reject a configured upper bound that cannot fit one input before calling the
  encoder.
- Vectors from a shared encode batch must be scattered back to their exact
  document and chunk indexes before `SaveVectors`. Saves and `OnEncodeError`
  remain serialized and per document.
- A failed shared encode batch is isolated only when
  `ShouldIsolateBatchError` permits document-slice diagnosis. A nil or false
  classifier aborts without probes; classification never authorizes a skip.
- A document slice is one document's refs within the failed batch, not
  necessarily its complete chunk list. Probes, classification, hook decisions,
  and saves stay on the serialized collector and use Fill's outer context.
- Errors carrying an in-range `*InvalidVectorError` batch index bypass
  classification. Decide the attributed document before recovering other
  slices, never retry the known-invalid slice, and make an out-of-range index
  fatal.
- Consult `OnEncodeError` exactly once per failed document. Record an accepted
  skip before saving so `saveEncoded` does not consult the hook again; a nil or
  rejected hook aborts immediately.
- Collector diagnosis back-pressures the worker that delivered the failed
  result. Filter concurrently completed results against documents already
  saved or skip-decided, and cancel in-flight workers promptly on abort.
- If every active slice succeeds in isolation and no already-failed document
  explains the shared error, keep the original error fatal. Preserve provider,
  invalid-vector, and context causes through all wrappers with `%w`.
- With one fill worker, finish the current bounded encode window and its saves
  before starting another window. A save failure must not launch later encode
  work.
- With multiple fill workers, save a completed document without waiting for an
  unrelated earlier batch. Saves remain serialized even when encode calls
  complete out of order.
- `WithFillDocumentLimit` bounds how many pending documents one Fill starts.
  A document that returns `ErrStale` still counts. The next Fill continues
  with what is still pending. A limit of zero or less does not bound the run.
- `WithFillProgress` runs only after `SaveVectors` succeeds, including a
  stamp-only save. It does not run when the save returns `ErrStale`.
- `WithFillPrepared` replaces `Split` for that call. The callback receives
  Fill's context. Fill does not call it for a later document in the page
  when that context is already cancelled, and it does not encode or stamp
  that page. Text is the encoder input and may differ from the source.
  `SourceSpan` and `Truncated` come back through progress and are not
  stored. An empty chunk list is a stamp-only save. An error from the
  prepare function aborts the page before any of its documents are encoded
  or stamped. A blank prepared text is still `ErrEmptyEmbeddingInput`.

## Keys and generations are opaque

- In `sqlitevec`, use `docKeyMatch` for joins between documents and stamps or
  chunks that look up a stamp or chunk by document ID. Bare comparisons lose
  index lookups for numeric IDs.
- Document identity is the caller's type `K` and generation identity its
  type `G`. msgvault uses `int64`; kata uses UUIDs. Compare them for
  equality only; never assume a type, a single id namespace, or an
  ordering. Backends additionally require `K`/`G` to be types
  `database/sql` can bind and scan.

- Stores own a stable total order on unique document keys and apply the
  `PendingForGeneration` cursor in that order.

## The stamp is conditional

- `SaveVectors` receives the `Pending.Revision` token read with the
  content. A store that tracks revisions must persist nothing and return
  an error wrapping `ErrStale` when the document's revision has changed
  since the scan — never stamp stale vectors over a concurrent edit. The
  document stays pending and the next fill re-reads it.
- `Fill` treats `ErrStale` as "leave it for the next run", not a failure:
  the document is excluded for the rest of the run so an actively edited
  document cannot starve the loop. The cursor passes excluded documents.
- An empty vectors slice is a stamp-only save: the document is marked
  handled for the generation without storing vectors. Fill relies on this
  both for empty content and for documents `OnEncodeError` elects to
  skip after a permanent encode failure — without it, one poison document
  would wedge every future fill.
- `FilteredQuery.Documents` drives the exact filtered search from the
  listed keys through the numeric doc-key chunk index. A `SourcePredicate`
  on `d` alone cannot do that: SQLite scans the generation's chunk map and
  tests each chunk's document, so a search over a few documents costs as
  much as one over all of them.
- `Schema.VectorChunkSize` applies to generations created afterwards.
  Reading one vector walks its chunk's overflow-page chain, so with
  1024-dimension vectors the sqlite-vec default of 1024 per chunk costs
  about 0.3 ms per row read; 64 per chunk costs microseconds and leaves KNN
  scan time unchanged.
- `sqlitevec.SaveDocuments` applies these rules to each document in one
  transaction, and a failure persists none of the batch. `SaveVectors` is
  the one-document case; keep both on the same per-document save path.

## Metrics are part of a generation

- `Generation.Metric` selects cosine (the zero value), L2, or inner product.
  It is part of the fingerprint, except that `MetricCosine` encodes as the
  zero value so existing cosine fingerprints never change.
- Every backend ranks by a distance where lower is closer: cosine distance,
  Euclidean distance, or the negated inner product. `Metric.ScoreFromDistance`
  is the one conversion to `Hit.Score`, so higher scores are closer under
  every metric.
- Both backends store the metric on the generation row. A NULL or missing
  metric is cosine, so catalogs created before metrics existed keep working.
  sqlitevec adds the column in `New`; pgvector adds it in `Install` and refuses
  non-cosine generations until it exists.
- A store reads the column's presence and a generation's row in separate
  statements, and another store can add the column and create an L2
  generation between them. A read made without the column therefore checks
  again, and reads again with the column if it has appeared. That is correct
  only while two rules hold: nothing drops the metric column, and a
  non-cosine generation is written only after the column exists.
  `vector/spec/MetricColumn.tla` models this protocol and fails if the
  second check or either rule is removed.
- sqlite-vec has no inner-product distance or vec0 metric. Inner-product
  generations score every row with `-(a.b) = |a| |q| (cosine distance - 1)`
  and never use vec0 `MATCH`. `|a|` is the row's Euclidean distance from a
  zero vector, and a zero row or query scores 0. sqlite-vec's cosine distance
  divides a direct dot product by both lengths, so the error scales with
  `|a| |q|`. Do not subtract squared Euclidean distances instead:
  `(|a-q|^2 - |a+q|^2) / 4` cancels two float32 values near `|a|^2` and loses
  whole units once a vector is 10,000 long.
- pgvector stores halfvec. Cosine generations scale each vector so its largest
  component is one; L2 and inner product depend on magnitude, so their vectors
  are stored unscaled and must fit half precision.

## Cosine reads scan vec0 storage under a shared CPU budget

- `sqlitevec` reads cosine neighbors from vec0's shadow tables
  (`{table}_chunks` and `{table}_vector_chunks00`) in parallel instead of one
  single-threaded `MATCH`, then validates them in the same final statement
  `MATCH` feeds. `scan_test.go` compares both paths on every supported
  driver, so an extension update that changes the layout, rowid placement, or
  cosine arithmetic fails there. Do not add a fallback for such a change.
- The Go cosine kernel never fuses; vec0's may. Each estimate is within
  `2*d*2^-24` of vec0's distance, absolute, for d dimensions. Keep candidates
  within twice that bound of each batch's estimate cutoff, then rank them
  with vec0's cosine function before merging batches. This preserves vec0
  order across the limit.
- The final chunk-map, document and stamp joins must stay, because writers
  commit between scanning and validation. That is safe only while a vector
  under a rowid never changes: vec0 rowids are `AUTOINCREMENT` and Kit only
  inserts and deletes vectors. A replacement committed mid-read may be absent
  until the next read. `vector/spec/ScanValidate.tla` models it.
- When the main database has no file (`:memory:` or an empty path), cosine
  reads stay on `MATCH`, even when a test forces the scan, because scan
  workers use separate pooled connections that may each see an empty
  database. Set `MaxOpenConns(1)` when concurrent operations must share one
  private in-memory database; SQLite gives each connection its own database.
- Scan helpers draw from one process-wide budget with `TryAcquire`, never a
  blocking wait. A read with too few free helpers or connections uses
  `MATCH`; concurrent reads may briefly queue if their connection snapshots
  overlap.
- Keep zero and non-finite vectors out through `EncodeBatched`. If one reaches
  a cosine generation, the scan aborts and vec0 handles the read, so it pays
  for the scan before the fallback.
- L2, inner product, and the builders that run on a caller's handle stay on
  vec0.

## Concurrency protocols are modeled and checked

A protocol that spans several SQL statements, which other processes can
interleave with, gets a TLA+ model in `vector/spec` and an interleaving test
that drives the real code.

- Model one SQL statement per action, and let each statement see the
  committed state when it runs, as PostgreSQL READ COMMITTED and SQLite
  autocommit statements do. Inside an explicit SQLite transaction, or under
  PostgreSQL REPEATABLE READ, a statement sees an older snapshot, so this
  rule allows more orders than the database does. That is safe for a
  property that must hold in every order. When the property depends on a
  snapshot or a lock, model the transaction's snapshot and locks
  explicitly.
- Keep the shipped protocol's configuration passing, and keep a mutation
  configuration for each guard and assumption that must fail on the named
  invariant. `vector/spec`'s test model-checks each with everystate, which
  `mise.toml` pins.
- Interleaving tests drive the real stores against SQLite and PostgreSQL through
  a small query wrapper that triggers the concurrent writer between statements,
  record each run with `specrun.Trace`, and verify it with `everystate conform`
  so the model cannot drift from the code.
- Confirm the interleaving test fails with the fix removed before relying on
  it.
- CI's search-backends job sets `KIT_REQUIRE_EVERYSTATE`, so a missing
  checker fails there. Elsewhere, model checks are skipped and conformance
  is left out without everystate.

## Merge semantics

- `Merge` takes per-generation lists in descending preference and keeps
  the earliest list's hit on overlap (prefer the newer generation during
  a migration). Coverage is a union — never drop a document that only one
  generation covers, and never emit duplicates.
- Cross-generation scores are not comparable. Default to
  `MergeNormalizedScore`; raw-score merging is opt-in.

## Generations during migration

- The mid-migration union exists because new documents land only in the
  building generation while the active generation still serves the bulk.
  `Search` must keep querying every generation `LiveGenerations` returns,
  in the order it returns them.
- sqlitevec `Activate` publishes a generation only when that generation's
  vec0 table still exists. `Reclaim` drops the table and keeps the
  generation row. An empty corpus must not mark the reclaimed generation
  active, and `Activate` must not recreate the table.

## Snapshots export what search would see

- `sqlitevec.Snapshot` is the read surface for replicating a generation
  elsewhere. `CoveredDocs` and `UncoveredCount` are built on the same
  `coveredPredicate` as `PendingForGeneration` and `QueryGeneration`; a
  caller must never re-derive the freshness rule or the managed table
  names from `VectorsPrefix` to export vectors.
- A snapshot holds one read transaction until `Close`, so the documents,
  their chunks, and the readiness count describe one instant. Rows from
  `CoveredDocs` must be closed before the snapshot.
- `Chunks` reads whatever the generation holds for a document. Only export
  documents that `CoveredDocs` returned from the same snapshot.

## Publication checks coverage; reclamation is explicit

- `Coverage` counts embedded, stamp-only, and uncovered documents with
  `coveredPredicate`. A stamp-only document is covered. A stale revision is
  uncovered even when its old vectors are still stored. Callers use this
  count instead of reading the stamps or chunks tables.
- `Activate` publishes one generation only when its backlog is zero, in the
  same transaction as that count. It marks that generation active and retires
  other building and active generations. It does not drop their storage, and
  it does not change which generations `Search` queries.
- `Reclaim` drops one retired generation's vec0 table, chunk rows, and stamps.
  The generation row stays retired. Reclaiming a generation that is not
  retired fails. Calling it again after success is safe.
- Lifecycle errors wrap `ErrGenerationNotFound` for a key never ensured and
  `ErrRetired` for a retired generation used as live, so callers match them
  with `errors.Is`.
- In default storage, retired generations stay retired. `SetGenerationState` and
  `EnsureGeneration` refuse to restore them; `Reclaim` leaves their storage gone.
- `ActiveGeneration` returns the newest active generation by ordinal.
  `LiveGenerations` still returns building generations ahead of active ones.
  Callers that serve only the active generation select it themselves.

## Hits come from live, current documents

- Revision-aware backends return the indexed revision in `Hit.Revision` in
  the same query as its score. Hydration must not pair an old score with a
  newer source revision.
- sqlitevec ordinary, composable and probed queries share candidate SQL and
  freshness checks. Raw probes survive source filtering; an empty result
  window can still have more raw neighbors. Candidate limits precede source
  filters; result limits follow them.
- A wide sqlitevec `QueryGenerationPrefixWindow` result matches a narrower
  search only when `Prefix` certifies it. vec0 search limits cannot exceed 4096.
- `BuildFilteredQuery` is the exact alternative to raw KNN windows: apply
  source eligibility and the shared freshness predicate before scoring, select
  the best chunk per optional source group, then limit results. Its work scales
  with eligible chunks; a result limit is not a work bound. Keep ties stable by
  document key and chunk index and preserve the winning evidence identity.
- Backends must not return hits whose source row no longer exists; the
  caller may delete documents without telling the store, so
  `QueryGeneration` joins back to the documents table.
- Hits must also be current for the searched generation: stale vectors
  for an edited or invalidated document must never surface between the
  edit and the next fill, or a search can leak removed or redacted text.
  In sqlitevec, searchable and pending are exact complements of one
  shared freshness predicate (`coveredPredicate`) used by
  `PendingForGeneration`, `QueryGeneration`, and invalidation checks —
  never fork a new freshness expression for one read path.
- Freshness is per generation (sqlitevec: the stamps table), never
  `embed_gen = searched generation`. The embed-gen column records just
  the newest generation, so comparing it to the searched generation
  would wrongly hide the active generation's valid hits while
  generations overlap and break the union.
- Filtering hides stale and orphan hits but the vectors still occupy
  KNN slots; replacement happens at the next `SaveVectors`, and deletion
  cleanup (`sqlitevec.DeleteVectors`) is the caller's responsibility
  when removing documents.

## PostgreSQL storage

- `SaveDocuments` requires READ COMMITTED. Roll back on error; retry a busy
  generation in a new transaction. Save documents in a consistent order.
  Stale keys correspond to input entries in order, including repeated keys.
  An open save transaction holds its generation lock until it ends; lifecycle
  operations wait. Keep transactions short and use lifecycle deadlines.
- `pgvector.New` attaches without DDL; `Install` owns setup. Source keys must
  be unique, and revisions must change when content is replaced. Deleting a
  source row cascades to its stamps and vectors; `TRUNCATE` requires `CASCADE`.
- Default storage uses a halfvec chunk table per generation. Through 4,000
  dimensions it creates and tunes HNSW. Above that limit, up to halfvec's
  16,000 dimensions, use exact search over all eligible chunks without
  changing HNSW settings. Both paths take the same storage locks.
  `EnsureGeneration` refuses retired generations, `Reclaim` drops their table,
  and queries hold an access-share lock until they finish.
- `Chunks` attaches to an app-owned table without DDL. `ReplaceTx` and
  `SearchTx` use the caller's transaction. The table requires non-null `text`
  or `bigint` keys, non-null `integer` or `bigint` positions, and `halfvec(N)`.
  Use a trusted `search_path` and N-dimensional vectors. Keep other queries out
  of the transaction during search, serialize replacements for the same
  document, and end the transaction. Triggers on the table must not skip inserts
  or deletes or change, move, or delete chunk rows. Pass keys as stored.
  ScanCap is the smaller of the requested limit and `hnsw.max_scan_tuples`,
  which pgvector treats as approximate. Compare it with the raw hit count before
  rolling up documents, but do not take a short page as proof that there are no
  more hits.
- Shared storage uses a caller-installed chunk table with `generation_id bigint`,
  `doc_key` matching the document key and cascading on delete, `chunk_index`
  integer or bigint, unbounded halfvec `embedding`, and primary key
  `(generation_id, doc_key, chunk_index)`. Without an app-installed vector
  index, searches are exact. Apps own any index they add and its search
  behavior. Kit creates or tunes none. `EnsureGeneration` restores retired
  generations only as building; `SetGenerationState` cannot restore them.
  `Reclaim` deletes their rows.
- `PendingForGeneration` and `SaveVectors` return `ErrRetired` for retired
  generations. `SaveVectors` and `QueryGeneration` reject non-finite vectors
  before PostgreSQL converts them to halfvec, and cosine generations also
  reject zero-norm vectors.
- The default candidate query orders by distance alone so the HNSW index is used.
  Freshness is checked during the index scan; do not add a tie-break to that
  inner `ORDER BY`.
- `Activate` counts uncovered documents and publishes in one transaction. An
  edit that lands after the count leaves that document pending in the new
  generation until the next fill, exactly as an edit just after activation
  does; search never returns its stale vector.
