# Brief: PAR2 set handling — verify before fetching recovery data

Repo: ~/repos/stevedor (commit f190a2e). Found by the codec trial,
2026-12-19, on a fresh ORD box running the f190a2e binary.

## Evidence

Real NZB: "Bad.Day.2026.1080p.NF.WEB-DL.DDP5.1.Atmos.AV1-Normal1406"
(1,970,291,327-byte MKV, 8 par2 vol files, no index .par2). The file
downloaded completely and was intact. The job still failed:

  state=failed reason=par2_unsupported
  par2_detail: {"limit":"cumulative_bytes","slice_size":3072000,
    "file_count":1,"recovery_packets":3,
    "cumulative_bytes":95393132,"slice_count":642,
    "file_size":1970291327}

The 80 MiB cumulative parity budget (parity.go, from the slice-limit
iteration) counts par2 bytes as the set is loaded. This set carries
~207 MB of vol data, so loading the set busts the budget before the
intact-file digest check can conclude — for a file that needed NO
repair. Any release whose par2 set exceeds 80 MiB total now fails the
same way, regardless of codec or file health. That is most full-size
releases with a complete vol set.

## Required change

Stage the parity work so recovery data is fetched only when repair
actually needs it:

1. Metadata first. Fetch only the par2 file(s) needed to learn the set
   geometry and the FileDesc/IFSC digests: the index .par2 when the
   NZB has one, otherwise the smallest vol file. Parse packets from
   that file only.
2. Verify before fetching more. Run the streaming source-digest check
   (matchesSource) from that metadata. If the source verifies intact,
   the parity stage is DONE: download no further vol files, count no
   further parity bytes, proceed to packaging.
3. Lazy repair fetch. If verification fails, fetch vol files
   incrementally, smallest first, stopping as soon as the recovery
   bytes held cover the damaged bytes (existing packet accounting
   decides sufficiency). Only then run repair.
4. Budget semantics. The cumulative budget now bounds recovery data
   FETCHED FOR REPAIR (metadata fetches in step 1 are exempt; state
   their size separately in the detail event when one fires). Set the
   bound to min(source_size, 512 MiB) and say so in the parity.go
   header comment with the memory math updated: retained parity is at
   most the fetched-for-repair bytes, and the (R+D+1)*sliceSize repair
   bound from the previous iteration still applies on top.
5. The precise failure stays: par2_unsupported with a par2_detail event
   naming the limit and the observed values (fetched_for_repair,
   damaged_bytes, slice geometry). A genuinely under-recoverable or
   over-budget repair still fails closed with that shape.
6. Every other guard is unchanged: single-file sets only, slice
   multiple-of-4, slice-count consistency, recovery packet count and
   per-packet size, the 64 MiB repair slice cap, exponent bound.

## Tests

Synthesize par2 sets with the existing parchive-go fixture path:
- Intact source + vol set totalling over the old 80 MiB: verifies and
  completes having fetched ONLY the metadata file (assert which files
  the fake backend was asked for, or count bytes fetched).
- Damaged source (a few slices) + large vol set: repairs successfully
  fetching only the vol(s) the damage requires, not the whole set.
- Damaged source needing more recovery than the new budget allows:
  fails par2_unsupported, detail names fetched_for_repair and the
  budget.
- The two published trial geometries (Southern Charm, Midnight Diner)
  and every existing parity test stay green, including -race.

## Constraints

- No changes to the control contract, schemas, codec handling, or the
  NZBGet backend path. Vet clean, both dist binaries build.
- Update README.md and PLAN.md: the envelope now reads that parity
  verification needs only the metadata file for intact sources, and
  repair fetches recovery data lazily under the stated budget.
- Re-trial after the fix is the same Bad Day NZB on the trial box,
  plus the HEVC Pickpocket package as the regression control (its
  bytes are already published; the control is a fresh dispatch).
