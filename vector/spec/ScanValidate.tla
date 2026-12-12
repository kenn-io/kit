------------------------------ MODULE ScanValidate ------------------------------
(***************************************************************************)
(* How sqlitevec answers a cosine nearest-neighbor read without vec0       *)
(* MATCH while writers delete, edit, replace and retire documents.         *)
(*                                                                         *)
(* A reader first scans the vec0 storage tables and keeps the nearest      *)
(* (rowid, vector) pairs. It then runs one more statement that joins those *)
(* rowids to the chunk map, the documents and the stamps. Writers commit   *)
(* between the two.                                                        *)
(*                                                                         *)
(* The promise, NoStaleHit: a hit the reader returns names a vector that   *)
(* is still the one stored under that rowid, in a document that is still   *)
(* current. It rests on two things: the final join, and a vector under a   *)
(* rowid never changing, which holds because vec0 rowids are AUTOINCREMENT *)
(* and replacing a document inserts new rows rather than rewriting old     *)
(* ones. A vector written after the scan may be missed until the next read. *)
(* If a replacement commits after the scan, old rows are dropped and new   *)
(* rows were not scanned, so the document may be absent for this read.      *)
(*                                                                         *)
(* Every action is one SQL statement, seeing the committed state when it   *)
(* runs.                                                                   *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Docs,        \* document keys
    MaxRowid,    \* the largest rowid a writer may allocate
    ValidateJoin, \* TRUE: the final statement joins scanned rowids to the chunk map
    ReuseRowids   \* TRUE: allocation may reuse a rowid that was deleted (vec0 never does)

VARIABLES
    live,     \* live[r] = the doc that rowid r belongs to, or 0
    content,  \* content[r] = version of the vector stored under rowid r
    top,      \* rowid allocation counter
    next,     \* version counter
    pc,       \* reader step: "scan", "validate", "done"
    scanned,  \* set of <<rowid, version>> the scan read
    result,   \* set of <<rowid, version>> the reader returned
    stale     \* the returned set held a hit that was no longer current

vars == <<live, content, top, next, pc, scanned, result, stale>>

Rowids == 1..MaxRowid

TypeOK ==
    /\ live \in [Rowids -> Docs \cup {0}]
    /\ content \in [Rowids -> Nat]
    /\ top \in 0..MaxRowid
    /\ next \in Nat
    /\ pc \in {"scan", "validate", "done"}
    /\ stale \in BOOLEAN

Init ==
    /\ live = [r \in Rowids |-> 0]
    /\ content = [r \in Rowids |-> 0]
    /\ top = 0
    /\ next = 1
    /\ pc = "scan"
    /\ scanned = {}
    /\ result = {}
    /\ stale = FALSE

Free == IF ReuseRowids THEN {r \in Rowids : live[r] = 0} ELSE {r \in Rowids : r > top}

\* Insert, edit and re-embed all add a vector under a new rowid.
Write(d) ==
    /\ next < 4
    /\ \E r \in Free :
        /\ live' = [live EXCEPT ![r] = d]
        /\ content' = [content EXCEPT ![r] = next]
        /\ top' = IF r > top THEN r ELSE top
        /\ next' = next + 1
    /\ UNCHANGED <<pc, scanned, result, stale>>

\* Delete, edit and re-embed remove a document's old rowid; retire and reclaim
\* remove every rowid.
Remove(r) ==
    /\ live[r] # 0
    /\ live' = [live EXCEPT ![r] = 0]
    /\ UNCHANGED <<content, top, next, pc, scanned, result, stale>>

Retire ==
    /\ live' = [r \in Rowids |-> 0]
    /\ UNCHANGED <<content, top, next, pc, scanned, result, stale>>

Scan ==
    /\ pc = "scan"
    /\ scanned' = {<<r, content[r]>> : r \in {x \in Rowids : live[x] # 0}}
    /\ pc' = "validate"
    /\ UNCHANGED <<live, content, top, next, result, stale>>

Validate ==
    /\ pc = "validate"
    /\ LET kept == IF ValidateJoin
                      THEN {p \in scanned : live[p[1]] # 0}
                      ELSE scanned
       IN /\ result' = kept
          /\ stale' = \E p \in kept : live[p[1]] = 0 \/ content[p[1]] # p[2]
    /\ pc' = "done"
    /\ UNCHANGED <<live, content, top, next, scanned>>

Done == pc = "done" /\ UNCHANGED vars

Next ==
    \/ Scan
    \/ Validate
    \/ \E d \in Docs : Write(d)
    \/ \E r \in Rowids : Remove(r)
    \/ Retire
    \/ Done

Spec == Init /\ [][Next]_vars

NoStaleHit == ~stale

=============================================================================
