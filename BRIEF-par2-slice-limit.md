# Brief: PAR2 slice-size limit rejects healthy real posts at the verify stage

Repo: ~/repos/stevedor (commit c308367). Follow-up to
BRIEF-processing-strategy.md (done: Southern Charm S12E06 now completes
end to end, sidecar and all). One trial release still fails, at an
earlier stage and for a different reason.

## Evidence

Midnight Diner: Tokyo Stories S01E03, NF WEB-DL DBTV (single MKV,
314,232,897 bytes). On the trial box the job downloaded fully, passed
the segment verify, entered the par2 stage, and failed with the bare
reason `unsupported_format` about one second later. No package stage
was reached.

Parsing the retained par2 file with the same parchive-go library
shows the set is ordinary: 1 target file (the MKV, correct name and
size), 32 slices, slice size 10,000,000 bytes.

The rejection is in repair() (recovery.go): a set is refused when
SliceSize > 4 MiB, alongside the other envelope guards (one target
file, slice size a multiple of 4, at most 256 recovery packets, at
most 32,768 slices). Two structural facts make this bite healthy
files:

1. The par2 path runs whenever a par2 set exists, even when the
   segment verify already passed (fetchFile calls recover() for any
   non-empty par set). The par2 stage is the file-level authority by
   design; that is not the problem.
2. repair() is both the verifier and the repairer. Its repair-oriented
   resource limits are enforced before the integrity check runs, so an
   intact file whose par2 set uses big slices fails outright. Posters
   commonly use 10 MB slices; the current cap rejects them all.

## Required changes

1. Verification must not fail on slice size. Checking an intact file
   is a streaming hash pass, one slice buffer at a time. Any slice
   size that is a multiple of 4 and consistent with the file size and
   slice count verifies, whatever its magnitude (subject to the
   sanity bounds below).
2. Repair must accept slices up to 64 MiB. State the worst-case memory
   in the code and the README (slices held in memory at once, times
   slice size) and keep the daemon inside its GOMEMLIMIT posture on a
   4 GB box. If the Reed-Solomon path needs a lower bound than the
   verify path, use two named bounds, not one shared constant.
3. Reassess the cumulative parity cap in recover() (currently 16 MiB
   total across downloaded par2 files). With 10 MB slices, one
   recovery slice nearly exhausts it, so a set that genuinely needs
   repair would fail on the cap after passing the slice check. Set
   the cap from the memory budget, state the number, and keep it a
   hard fail-closed limit beyond it.
4. Precise reasons, following the codec-failure pattern from the last
   change: a par2 envelope rejection fails with reason
   `par2_unsupported` and a companion detail event naming the limit
   that tripped and the observed values (slice size, file count,
   recovery packets, cumulative bytes). The bare `unsupported_format`
   must not be reachable from the par2 stage.
5. Keep fail-closed for genuinely out-of-envelope sets: more than one
   target file, slice size not a multiple of 4, slice count
   inconsistent with file size, more than 256 recovery packets in one
   parsed set, more than 32,768 slices, and anything beyond the new
   bounds from items 2 and 3.

## Tests

Synthesize par2 fixtures (the test suite already builds par2 sets):
- A set with 10 MB slices over an intact file -> par2_verify passes
  and the job proceeds to packaging.
- The same set with one corrupted slice and a recovery packet at
  10 MB slices -> repair restores the file and the job proceeds.
- A set past the new slice bound -> fails `par2_unsupported`, and the
  detail event names the slice limit and the observed size.
- A multi-file set -> still fails closed with the precise reason.
All existing tests stay green, including -race and the pipeline
kill/restart test. go vet clean.

## Constraints

- No changes to the control contract, the command/event schemas, or
  the NZBGet backend path.
- CGO-free build; both dist binaries still build.
- Update README.md (supported-input section) and PLAN.md so the
  stated PAR2 envelope matches the new bounds exactly.

## Re-trial

After the fix, the same DBTV NZB re-runs on the trial box under a
fresh acquisition ID and must reach publication into the lab bucket.
The decoded source from the failed run still sits in the box's
scratch (job 5) if a local fixture is easier. Southern Charm S12E06
(job 4, completed) is the regression control: its set is under the
old limits and must keep passing.
