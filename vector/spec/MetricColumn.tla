---------------------------- MODULE MetricColumn ----------------------------
(***************************************************************************)
(* How a vector store reads a generation's metric while another process    *)
(* adds the generations table's metric column.                             *)
(*                                                                         *)
(* Catalogs written before generations recorded a metric have no metric    *)
(* column, and every generation in them is cosine. A store that finds no   *)
(* column reads every generation as cosine. A writable store adds the      *)
(* column, and only then may it create an L2 or inner-product generation.  *)
(*                                                                         *)
(* The promise, NoMisread: a lookup never returns a metric other than the  *)
(* generation's own. Reading an L2 generation as cosine ranks searches by  *)
(* the wrong distance, and a pgvector save would scale its vectors.        *)
(*                                                                         *)
(* Every action is one SQL statement. A statement sees the committed state *)
(* when it runs. That is PostgreSQL's READ COMMITTED and SQLite's          *)
(* autocommit statements. Another process may commit between any two       *)
(* statements, including two inside one transaction, which allows more     *)
(* orders than either database does.                                       *)
(*                                                                         *)
(* The same protocol runs in sqlitevec (readWithMetric and its callers)    *)
(* and pgvector (lookup).                                                  *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
    Gens,            \* generation keys
    Metrics,         \* metric names; must contain "cosine"
    ReaderRechecks,  \* TRUE: a lookup that read without the column checks again
    ColumnCanDrop,   \* TRUE: allow dropping the column, which no Kit code does
    WritersWaitForColumn \* TRUE: a non-cosine generation needs the column first

ASSUME "cosine" \in Metrics

None == "none"

VARIABLES
    column,     \* the generations table has a committed metric column
    gens,       \* committed rows: gens[g] is g's metric, or None while g does not exist
    cache,      \* the reading store's cached "column present" (Store.metricColumn)
    rpc,        \* reader step: "idle", "check", "read", "recheck", "done"
    rgen,       \* generation the reader looks up
    rsaw,       \* column presence the reader's last check returned
    rresult,    \* what the lookup returned: a metric, "notfound" or "error"
    rtruth,     \* the metric the row had when the lookup read it
    wpc,        \* writer step: "idle", "insert"
    wgen,       \* generation the writer creates
    wmetric,    \* its metric
    wsaw        \* column presence the writer's check returned

vars == <<column, gens, cache, rpc, rgen, rsaw, rresult, rtruth, wpc, wgen, wmetric, wsaw>>

TypeOK ==
    /\ column \in BOOLEAN
    /\ gens \in [Gens -> Metrics \cup {None}]
    /\ cache \in BOOLEAN
    /\ rpc \in {"idle", "check", "read", "recheck", "done"}
    /\ rgen \in Gens
    /\ rsaw \in BOOLEAN
    /\ rresult \in Metrics \cup {"notfound", "error", None}
    /\ rtruth \in Metrics \cup {None}
    /\ wpc \in {"idle", "insert"}
    /\ wgen \in Gens
    /\ wmetric \in Metrics
    /\ wsaw \in BOOLEAN

Init ==
    /\ column = FALSE                     \* a catalog from before metrics
    /\ gens = [g \in Gens |-> None]
    /\ cache = FALSE
    /\ rpc = "idle"
    /\ rgen \in Gens
    /\ rsaw = FALSE
    /\ rresult = None
    /\ rtruth = None
    /\ wpc = "idle"
    /\ wgen \in Gens
    /\ wmetric = "cosine"
    /\ wsaw = FALSE

(* Writers *)

\* sqlitevec ensureMetricColumn's ALTER TABLE, or pgvector Install's
\* ADD COLUMN IF NOT EXISTS.
AddColumn ==
    /\ ~column
    /\ column' = TRUE
    /\ UNCHANGED <<gens, cache, rpc, rgen, rsaw, rresult, rtruth, wpc, wgen, wmetric, wsaw>>

\* Not in Kit. ColumnCanDrop shows the proof depends on its absence.
DropColumn ==
    /\ ColumnCanDrop
    /\ column
    /\ column' = FALSE
    \* Metrics stored in the column are lost with it.
    /\ gens' = [g \in Gens |-> IF gens[g] = None THEN None ELSE "cosine"]
    /\ UNCHANGED <<cache, rpc, rgen, rsaw, rresult, rtruth, wpc, wgen, wmetric, wsaw>>

\* EnsureGeneration's hasMetricColumn check (insertGeneration in pgvector).
WriterCheck(g, m) ==
    /\ wpc = "idle"
    /\ gens[g] = None
    /\ wsaw' = column
    /\ wgen' = g
    /\ wmetric' = m
    /\ wpc' = "insert"
    /\ UNCHANGED <<column, gens, cache, rpc, rgen, rsaw, rresult, rtruth>>

\* EnsureGeneration's INSERT. Without the column only cosine may be created,
\* and the row's metric is NULL, which reads as cosine. ON CONFLICT keeps an
\* existing row's metric. With WritersWaitForColumn FALSE, a writer records a
\* non-cosine generation before the column is visible, as a writer that
\* inserts the row and adds the column in separate commits would.
WriterInsert ==
    /\ wpc = "insert"
    /\ wpc' = "idle"
    /\ IF WritersWaitForColumn /\ ~wsaw /\ wmetric # "cosine"
       THEN UNCHANGED gens                      \* refused: needs the column
       ELSE IF wsaw /\ ~column
       THEN UNCHANGED gens                      \* the named column is gone: SQL error
       ELSE gens' = IF gens[wgen] = None THEN [gens EXCEPT ![wgen] = wmetric] ELSE gens
    /\ UNCHANGED <<column, cache, rpc, rgen, rsaw, rresult, rtruth, wgen, wmetric, wsaw>>

(* Reader: one generation lookup *)

ReaderStart(g) ==
    /\ rpc \in {"idle", "done"}
    /\ rgen' = g
    /\ rresult' = None
    /\ rtruth' = None
    /\ rpc' = "check"
    /\ UNCHANGED <<column, gens, cache, rsaw, wpc, wgen, wmetric, wsaw>>

\* hasMetricColumn: the cache, else the catalog query. Only "present" is cached.
ReaderCheck ==
    /\ rpc = "check"
    /\ rsaw' = (cache \/ column)
    /\ cache' = (cache \/ column)
    /\ rpc' = "read"
    /\ UNCHANGED <<column, gens, rgen, rresult, rtruth, wpc, wgen, wmetric, wsaw>>

\* The row query: COALESCE(metric, 'cosine') with the column, 'cosine' without.
ReaderRead ==
    /\ rpc = "read"
    /\ rresult' = IF gens[rgen] = None THEN "notfound"
                  ELSE IF rsaw /\ ~column THEN "error"
                  ELSE IF rsaw THEN gens[rgen]
                  ELSE "cosine"
    /\ rtruth' = IF gens[rgen] = None THEN None ELSE gens[rgen]
    /\ rpc' = IF ReaderRechecks /\ ~rsaw /\ gens[rgen] # None THEN "recheck" ELSE "done"
    /\ UNCHANGED <<column, gens, cache, rgen, rsaw, wpc, wgen, wmetric, wsaw>>

\* The fix: after reading without the column, check again. If the column
\* has appeared, read again with it.
ReaderRecheck ==
    /\ rpc = "recheck"
    /\ rsaw' = (cache \/ column)
    /\ cache' = (cache \/ column)
    /\ rpc' = IF cache \/ column THEN "read" ELSE "done"
    /\ UNCHANGED <<column, gens, rgen, rresult, rtruth, wpc, wgen, wmetric, wsaw>>

Next ==
    \/ AddColumn
    \/ DropColumn
    \/ \E g \in Gens, m \in Metrics : WriterCheck(g, m)
    \/ WriterInsert
    \/ \E g \in Gens : ReaderStart(g)
    \/ ReaderCheck
    \/ ReaderRead
    \/ ReaderRecheck

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* NoMisread: a finished lookup that returned a metric returned the one    *)
(* its row had when the lookup last read it.                               *)
(***************************************************************************)
NoMisread ==
    rpc = "done" /\ rresult \in Metrics => rresult = rtruth

=============================================================================
