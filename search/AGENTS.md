# search package invariants

Shared query construction lives under `search/`. Callers own database handles,
schema mappings, constraints, and which rows are eligible. Do not add an
execution-plan framework or an ORM.

## Analysis identities

- Literal quoting, character-phrase adjacency, and Chinese segmentation are
  different analyzer identities. Index and query preparation must match.
- Character-phrase analysis splits Han, Hiragana, Katakana, and Hangul into
  adjacent characters. It is not morphological analysis.
- Chinese segmentation is a caller-supplied segmenter. The runtime fingerprint
  covers the library and dictionary bytes. This module does not install that
  runtime. Hiragana, Katakana, and Hangul queries are not sent to it.
- CJK search is off until the caller enables it. Enabling it adds a second
  index the caller creates and names. The ordinary index stays.
- IndexFor sends a query to the CJK index when the text contains Han, Hangul,
  Hiragana, or Katakana. Other queries use the ordinary index. A mixed query
  uses the CJK index.
- `PrepareAdvanced` returns caller syntax unchanged. Do not infer it from a
  leading quote.

## Phrase quotes

- `lexical.StraightQuotes` is the one rule for which marks quote a phrase. Apps
  that parse queries themselves call it first; do not keep a second list.

## Unspaced text

- `SplitUnspaced` takes one typed word. Callers handle quoted phrases first.
  Do not split ordinary words again; `foo,bar` stays whole.
- `Contains` in `sqlitefts` and `postgres` scans every eligible row. Callers
  choose the matching; ordinary text uses `textmatch`.
- `fold` receives SQL expressions, so `textmatch.Fold` can't be passed as it.
  On PostgreSQL pass `postgres.Fold`; a stored function takes its body from
  `postgres.FoldBody`. With `sqlitefts`, store `Fold(text)` and search it for
  `Fold(word)` with a nil `fold`, or register `Fold` as a SQL function and have
  `fold` call it.

## Matching rule

- `textmatch` holds the one rule for ordinary text. Both the typed and the
  stored text are folded, so `Müller` finds "Muller" too.
- Letter case never matters, in any script.
- Latin and Greek letters match with or without accents.
- `ё` matches `е`, `ø` matches `o`, `đ` matches `d`, `ł` matches `l`, and `ß`
  matches `ss`.
- Full-width letters and digits match normal ones.
- Japanese `が` and `か`, Russian `й` and `и`, and marks in other scripts stay
  different, inside longer text too: `か` doesn't find "がっこう".
- Composed and decomposed text give the same answer.
- Allow only `Find` to split a letter from its marks, and only when they're unfinished at the end of a non-final piece and at least 1 KiB long.
- A mark that never composes with its letter matches as plain text does: `नमस`
  finds "नमस्ते", and `क` finds "क़". Keep this, so a word matches while it is
  being typed.
- PostgreSQL's form of the rule is derived from `textmatch.Fold` when the
  program runs. Never edit its SQL by hand.
- Agent tool input and output ignore letter case only. Regex and exact searches
  match as typed. Do not use `textmatch` for any of these.

## Token edits

- `fuzzy.OneEdit` checks exactly one edit on valid UTF-8. Callers handle
  equality, token bounds, normalization, eligibility, anchors, and ranking.
  Restrict only the runes touched by an edit, including both sides of a swap.

## Fusion

- Reciprocal rank fusion accumulates evidence from retrieval legs. It is not
  `vector.Merge`. Generation merge prefers one generation and drops the overlap.
- Fusion does not apply the final result limit and does not drop alternate
  group members. Callers check eligibility first.
- Ties follow input order. Do not range over a map to order hits.
- Leg scores are ranks, not raw distances. Do not compare BM25 with `ts_rank`
  or a vector distance by their numeric values.
- `FuseGroupsEvery` and `RunGroupsEvery` intersect legs: a group must
  appear in every leg. They still rank by reciprocal rank. A caller whose legs share one
  score scale, such as vector legs on one generation, may carry the score in
  the member and re-rank by it. Do not build that into fusion.
- An intersection is only as complete as its narrowest leg. Any full window
  can hide a group, so report it rather than calling the result exhaustive.

## Backend SQL

- SQLite FTS and sqlite-vec queries stay in their packages. PostgreSQL and
  ClickHouse builders return the same `sqlquery.Query` value.
- PostgreSQL text rank is `ts_rank` or `ts_rank_cd`. Filters run before
  `LIMIT`. That limit is a candidate bound, not proof the index is exhausted.
- ClickHouse 26.2 has no `asciiCJK` tokenizer and no `hasPhrase`. Do not
  describe `ngrams` or `splitByNonAlpha` as Chinese segmentation.
- ClickHouse HNSW is used only when `ORDER BY` is the distance function alone.
  A predicate does not widen that window: the nearest neighbor can fail the
  predicate and leave a small limit empty.
- ClickHouse statements are not SQLite transactions. Do not wrap them in
  SQLite isolation claims.
