# Brief: let PAR2 repair holed files (the download-stage gap)

Work in this worktree (~/repos/stevedor-par2gap, branch par2gap, base = stevedor main 9fe07f9). Do NOT commit; leave changes in the working tree and write a summary to ~/stevedor-par2gap-notes.txt.

## The gap (proven in production, 2026-12-20)

Job: the Another Round release. Every file downloaded except source.part006.rar, which is missing exactly 1 segment of 137 (the same segment also counts as corrupt). download() in download.go fails the file at the download stage whenever stats.Missing != 0, before the PAR2 stage ever runs — so PAR2 recovery, the mechanism that exists precisely to rebuild small holes from recovery volumes, never gets the chance. NZBGet + par2repair rebuilds a one-segment hole trivially. Result: a nearly perfect post is unrecoverable in Stevedor. The same applies to any post with small article loss, which is common on Usenet.

## The fix

Change the stage contract: a payload file with missing or corrupt segments is no longer an automatic download-stage failure. Instead:

1. Materialize the file at its full expected length, with unfetched ranges zero-filled, and record per-file incompleteness (which files, how many missing/corrupt segments) in the job's working state so later stages know these files are damaged goods.
2. Such files MUST NOT pass the existing coverage/whole-file-CRC gate into packaging on their own. They may only proceed after the PAR2 stage has verified them whole again (FileDesc digest match after repair).
3. The PAR2 stage (parity.go / recovery.go) already verifies present files by FileDesc digest and repairs damaged slices with lazily fetched recovery volumes under the existing budget. Extend that path to treat a holed file as a damaged file: its bad/missing slices are simply slices whose block digests mismatch. Repair as today; re-verify the whole file digest afterwards.
4. Failure outcomes stay in today's vocabulary, unchanged, so downstream accounting (Rutter) is stable:
   - If the NZB carries no usable PAR2 set and a payload file is incomplete -> fail exactly as today (download_missing_articles / download_corrupt_articles by the existing counts rule).
   - If PAR2 exists but cannot recover the file (insufficient recovery data, repair still mismatched after the attempt) -> fail with the same reason the download stage would have produced for that file today.
   - PAR2 metadata/structural problems keep today's par2_unsupported behaviour.
5. Keep the per-file download_detail accounting events byte-identical in shape and values. Add one event when a holed file is handed to PAR2 (kind of your choosing, e.g. download_incomplete, with file + missing/corrupt counts) and one when repair restores it (e.g. par2_repaired with the file name), so production diagnosis keeps the receipts it has today.
6. Do not weaken any existing gate for complete files: the sorted-range/length/CRC coverage verification for fully fetched payloads stays exactly as it is. Checkpoints/resume semantics stay compatible (a resumed job must reach the same outcome as a fresh one).

## Tests (all must pass, plus the full suite, go vet, and -race on the touched packages)

- A payload file with a small hole (a few missing segments) plus a PAR2 set with recovery volumes: job proceeds, PAR2 repairs, the extracted media is byte-identical to the unholed original.
- The same hole with NO PAR2 set in the NZB: fails with download_missing_articles (or download_corrupt_articles where the counts rule says corrupt), exactly as today.
- A hole larger than the recovery data can fix: fails with the same download-stage reason, after a genuine repair attempt.
- A file whose segments all arrive but with a corrupt one (CRC-bad article substituted): treated as damaged, repaired by PAR2, identical outcome.
- Existing download/parity/recovery tests unchanged and green.

## Out of scope

- No changes to reason strings, the Rutter protocol, packaging, or upload.
- No new dependencies.
