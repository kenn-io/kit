# packstore

## Loose publication

- Durable streaming duplicate detection precedes syncing the selected staging file
  when the caller could not check the hash and size before staging.
  A duplicate verifies and, for durable writes, syncs the retained canonical
  object; its discarded staging bytes need no sync. The early check holds the
  publication stripe so repair cannot replace or remove the object during
  verification, and releases it before staging sync. New writes and repairs
  still sync and close the selected file before taking the stripe for publication.
  New writes recheck for a concurrent publication there. All paths retain
  durable staging-entry cleanup and propagate its errors.

- Store-directory staging and the final shard can share a parent durability
  sync. Defer only the parent sync of an existing staging child: directory
  creation still syncs missing ancestors, and shard preparation must sync the
  root before publication or repair recovery. A concurrent creator does not
  establish durability for our write: recheck a newly created leaf and sync
  its parent even if our Mkdir finds it already exists. Staging at the root
  itself requires its own parent sync.
- Reused compression encoders must start independent streams. Return an encoder
  to the pool only after a successful close, and detach its destination before
  pooling so idle encoders retain no staging file handles.
- New loose content publishes with `atomicfile.PublishNoReplace`. Publication
  must never replace or copy over an existing canonical name: a lost race is
  resolved by verifying the existing object, not by overwriting it.
- `PublishNoReplace` may either leave the staging file in place (hard link) or
  consume it (no-replace rename). Staging cleanup must treat a missing staging
  file as success.
- Repair publication deliberately replaces: Unix uses `atomicfile.Replace`
  (`os.Rename` there), Windows uses `ReplaceFileW` so readers holding the old
  file keep a stable handle. Do not route Windows repair through `atomicfile`
  replace helpers without preserving those handle semantics and the
  reconcile/backup recovery paths.
- Repair recovery and the Windows absent-target path use
  `atomicfile.RenameNoReplace` behind package-level seams
  (`linkLooseRepairRecoveryFile`, `renameLooseRepairRecoveryFile`,
  `linkLooseRepairFileWindows`) that tests use to force each branch.
- Restore may replace damaged loose content after verifying the backup bytes,
  and removes damaged alternates. Valid alternate encodings must remain until
  the restored catalog is durable: the old catalog may still reference them.
  `backup.Restore` removes these valid alternates after its catalog sync; direct
  `RestoreLoose` callers own that cleanup.

## Background verification

- The canonical loose preflight must stay at least as permissive as `findAnyValidCanonicalLoose`. `BlobsChecked` counts payload reads.
- A positive `PackOptions.MaxVerifyBytes` or `MaxVerifyDuration` bounds
  existing packed-entry checks, continues in physical order across successful
  calls on the same maintainer, and reads live entries while leaving packing
  and required deletion checks active. Both limits share one cursor and the
  progress and repair rules below. Each is charged after an examined entry and
  checked before the next, so every pass examines at least one entry. The
  duration starts after listing and sorting and counts entries read or not.
  Count entries blocked by a size limit in `BlobsDeferredOversized` and advance
  the cursor past them. When both limits are zero, examine every indexed
  entry, reading only those with a canonical loose candidate.
  Capture the last indexed entry at the start of each sweep
  so continued ingestion cannot postpone revisiting older entries. A failed or
  canceled pass keeps the entries it examined, so a deadline that keeps
  expiring cannot pin the sweep to one window. A repair found but not
  committed, through failure, a packing budget, or a retryable read failure
  such as a full disk, moves the resume point back to just before that repair
  so it is found again; never advance past such a repair. Only a repair whose
  loose source is proven bad (content mismatch or a size limit) lets the sweep
  advance, so an unrepairable entry cannot pin it. An exhaustive pass (both
  limits zero) starts from the beginning and records its own position, so a
  retryable repair it finds is not hidden behind an earlier bounded cursor. A
  new maintainer starts a fresh sweep.

## Pack growth

- `PackOptions.MinSealBytes` and `MaxLooseAge` hold loose members so frequent
  passes do not seal one small pack each. They never hold repairs. Readiness
  merges rows of the same hash as packing does. Members packing always skips
  (oversized, conflicting sizes, no existing path) never make a pass ready,
  or one stuck member would force a small pack every pass; a held pass
  counts them in `PackStats` as packing would. Readiness never reads loose
  content: the Maintainer remembers members packing rejected after reading
  them (a damaged file that still exists) and leaves them out, so a new
  Maintainer can seal once before it learns them. Remember only what reading
  proved: content that fails its hash or size check (`ErrContentMismatch`,
  `pack.ErrBlobMismatch`) or exceeds a size limit. Other read failures, such
  as permissions or a full scratch disk, stay retryable, and conflicts and
  missing files are rechecked every pass. The decoder and verifier wrap file
  read errors in `ErrContentMismatch`, so loose file reads go through
  `looseFileReader`, which marks them as `looseReadError`; that marker wins. A remembered rejection holds only
  while the cataloged size, the row conflict state, and every path's
  existence, length, and modification time stay the same, so a repair, a new
  copy, or a catalog fix makes the member eligible again.
- `RepackSelection.MergeBelowStored` is opt-in: existing callers scope repack
  to chosen sources and count `PacksSelected`. Merges go through
  `CommitRepack` with every source of a group, and admit whole groups against
  `MaxBytes` so outputs stay near the target size. An automatic merge leaves
  out a source whose payload cannot be read and merges the rest, so one
  damaged pack cannot block its group on every pass.
- Repack and merge copy each live entry's stored frame into the output
  without recompressing it. A copied frame must pass its footer CRC32C and
  a streamed decode that checks its raw length and SHA-256 before it is
  appended; a failure is a `sourceReadError` so a merge can drop that
  source. Frames above `maxCopiedFrameBytes` keep the verified-stream
  `PrepareBlob` path. Sources are read under the store's limits, one source
  pack open at a time.
- `Pack` and `Repack` read every entry of a sealed pack back before the catalog
  change, because they delete the sources next. A valid footer does not prove
  the payloads: they are written first and can be damaged separately. Frames
  that `Repack` copied were decoded and hashed in the same run, so only their
  CRC32C is checked again; a second decode makes merges of small packs miss
  short maintenance deadlines. Reuse one `frameVerifier` for a pack instead of
  allocating a decoder for each entry.
- Orphan reconciliation lists pack records once per pass. Pack records change
  only under the maintenance lease or during a restore that already excludes
  maintenance.

## Orphan removal

- Writes stage under `.write-`; restores use `.write-restore-` so maintenance can find them in shards regardless of the store layout. Once replacement is known, rename the selected repair copy to a fresh `.staging-<hash>-<id>` name before verification, so a stopped repair stays out of maintenance sweeps.
- On Windows, when a failed `LooseStore` publication returns `KeepStaging`, keep the copy under its `.staging-<hash>-<id>` name; never overwrite an earlier copy. Remove the copy on every other normal return, including all root-backed repairs (`FilesystemBackend.RepairLoose`, `RestoreLoose`).

- `Pack` removes unreferenced canonical loose files only at its end, after
  verification and packing. `SweepOrphans` runs that removal alone so a caller
  with a short time budget can reclaim space before `Pack`. Both hold the
  maintenance lease, because a write publishes its file before the catalog
  references it, and both remove nothing when the reference inventory is
  incomplete. An orphan without removal permission is counted as deferred and
  skipped, so it cannot block reclaiming the orphans after it.
- The same sweep handles removals that a killed process left in
  `.<name>.remove-<id>/claimed`. It deletes unreferenced content without
  verifying it, like any other orphan. Referenced content goes back only when it
  is verified, because a damaged file at the name can hide a good copy; if a file
  has the name, the set-aside copy goes only when that file is good. When needed
  content cannot go back and no other copy can be read, the sweep returns an
  error after the rest of its work.
