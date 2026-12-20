# Brief: deterministic slice damage on a large-segment NZB

Repo: ~/repos/stevedor (commit d11f7c6). Found by the codec re-trial,
2026-12-19, on stevedor-ord-2. The lazy-fetch fix itself works (the
budget no longer fires; metadata came from the 13,312-byte smallest
vol). This is a different, older defect that the budget failure had
been masking.

## Evidence

NZB: "Bad.Day.2026.1080p.NF.WEB-DL.DDP5.1.Atmos.AV1-Normal1406" —
2,834 segments total; the MKV is 1,970,291,327 bytes in 2,566
segments; par2 slice size 3,072,000; 642 slices; no index .par2.

- The same NZB completed successfully through NZBGet on the same
  gateway (Rutter request 3127, status done, NZBGet download done,
  2026-12-15). The release is complete upstream. Do not treat this as
  a bad post.
- Stevedor has now downloaded it twice (two binary versions) with a
  DETERMINISTIC result: decoded total 1,839,731,327 bytes both times,
  and the digest check finds damaged_bytes 485,376,000 = exactly 158
  of 642 slices bad. The lazy repair fetch then correctly reports
  recovery_packets_insufficient (the set holds fewer usable recovery
  slices than 158) and the job fails par2_unsupported.
- Every smaller NZB tried so far (Southern Charm ~430 segments,
  Midnight Diner, Pickpocket HEVC) downloads byte-clean. This is the
  largest segment count attempted.

## What to find and fix

Bisect the download path against this NZB's shape. Suspects, in order:
segment enumeration or indexing at large counts (2,566 segments in one
file; check for thresholds around 2,048), per-file segment assembly
across multiple <segments> blocks, article-fetch completeness (a
download stage that reports success while articles are missing or
zero-filled), and yEnc part-boundary handling for this poster.

Two invariants must hold when you are done, whatever the root cause:

1. Article accounting is exact. The download stage counts articles
   fetched per file against the NZB's segment list. Any missing or
   failed article fails the DOWNLOAD stage with a precise reason and
   counts (file, segments missing) — a short download must never
   reach the parity stage disguised as slice damage.
2. Assembly is byte-exact at scale. A synthesized fixture with at
   least 3,000 segments in one file, served by the fake backend with
   per-article markers, must assemble byte-identically, including
   with segments delivered out of order and across a kill/restart
   resume (checkpoints must not mix or drop segment ranges).

## Tests

- The large-segment fixture above (new).
- A missing-article fixture: the backend refuses a known subset of
  articles; the job must fail at download with the precise count,
  never at par2.
- All existing tests stay green, including -race and the two trial
  parity geometries. Vet clean; both dist binaries build.
- Update README/PLAN if the download contract wording changes.

## Re-trial

The same Bad Day NZB on stevedor-ord-2 (fresh acquisition), with the
HEVC Pickpocket package as the byte-identical control. Success means
Bad Day reaches packaging and the AV1 envelope finally gets its
end-to-end proof.
