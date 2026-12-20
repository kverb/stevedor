# Implementation plan and resume checklist

The writable project starts with only the brief. Inspected neighboring Rutter DESIGN, intake/rank, scheduler, D1 0044/0057, transcode agent and proxy. Keep siblings unchanged. Build a standalone CGO-free binary with modernc SQLite (same version as proxy), bounded workers and external ffprobe/FFmpeg.

- [x] M1 Local control simulator with transactional command revisions, durable jobs, article checkpoints, events and commit guard. Verified TLS BODY, yEnc, direct MKV, six-second CMAF, immutable prefix, local sink and signed PUT. Verified DB reopen after upload failure and local playback. SIGKILL during BODY and playlist PUT, then 503 and retry passed. Real R2 remains untested. See Phase 2 for lost acknowledgement coverage.
- [ ] M2 Evaluate embedded repair and archive readers against fixtures. Fail closed on unsupported inputs. Defer speculative reads.
- [x] M3 Consume ordered, quality-gated decisions, deduplicate payloads, record outcomes and test fallback. Add remote control and reporting.
- [ ] M4 Measure before enabling overlap or scripts.

Integration boundary in Rutter 775dfbd, migration 0074. Rutter owns backend selection, attempts, fallback and generation-checked publication to stream_packages. Stevedor uses the assignments, claim and report routes. Keep the NZBGet path available and gateway attribution unknown. Avoid production calls.

## Progress after initial slice

- [x] M2 single-source PAR2 parse/verify/repair and MD5 recheck with joamag v0.1.0 (Apache 2.0). gopar reads entire source files in decoder.go. Chose rardecode/v2 v2.4.6 (BSD) for checksum verification, stored seek and bounded compressed extraction. Local threshold and RAR4 fixtures pass.
- [ ] M2 independent PAR2 fixtures, multiple sets/files, damaged packet selection, cancellation during repair, solid/RAR5/compressed corpus, early proof.
- [x] M3 local ranked history, quality gates, exact A/B/C skip, compatibility-only shadow score, byte counters, authenticated control, TLS NZBGet dispatch selector with uncertain-outcome fence.
- [ ] M3 verify D1 publication and replay on staging, live gateway correlation and cohort evaluation. Keep polling opt-in.
- [x] Verified cross-volume stored reads and HTTP HEAD, 206, 416. Exercised weighted pool ordering, low disk, overlap and holes. Verified 312 frames, 11 normal and race-enabled tests, go vet, both static Linux builds.
- [ ] Operational hardening before rollout includes hard disk reservations across jobs, true in-flight budgets, automatic processing backoff, package timeline and codec checks, original asset support, orphan cleanup and production-scale throughput/RSS. Exercise concurrent control and lost acknowledgements against a staging Worker.
- [ ] M4 retain the current sequential packaging default. Collect representative baseline data before optimizing. Scripts, distributed work and external telemetry exporters remain disabled.

## Processing strategy revision

- [x] Replace the two-stream gate with absolute-index H.264 and default-preferred AAC selection. Preserve the six-second CMAF copy profile. Package text subtitles as WebVTT and record every retained, converted and dropped stream. Codec failures participate in candidate fallback and shadow history.
- [x] Exercise ASS, dual SubRip with PNG, PNG before video, second AAC default, AC-3 only and HEVC locally. Fixtures resume from verified scratch ranges and inspect the committed library manifest or codec failure and next candidate.
- [x] Trial report confirms Southern Charm S12E06 published with its sidecar. Midnight Diner stopped at PAR2 verification before packaging.

## PAR2 slice-size revision

- [x] Verify one nonempty source up to 256 GiB via streaming whole-file MD5. Accept any positive multiple-of-four slice size with exactly ceil(file size / slice size) records, at most 32,768. Limit repair to 64 MiB slices. Recheck repaired slices and whole-file digest.
- [x] Allow at most 64 posted parity files, 256 recovery packets per parsed set, each one full slice with exponent below 65,535. Serialize repair. See the lazy fetch revision below for the current byte budget. Report par2_unsupported with par2_detail through the existing event schema.
- [x] Local fixtures cover 10,000,000-byte slices through publication, intact and damaged payloads, a 20 MB recovery volume, exact 64 MiB repair, larger verify-only slices, multiple targets and invalid metadata.
- [x] Owner confirmed both H.264 examples succeeded in the lab after the PAR2 fix. Keep Southern Charm and Midnight Diner as regression controls.

## Stream-copy codec expansion

- [x] Copy the first non-cover h264, hevc or av1 stream and default-preferred aac, ac3, eac3, dts or truehd audio. Preserve selection indexes, WebVTT sidecars and drop accounting. Unsupported attempts keep the existing codec_detail path.
- [x] Probe the generated fMP4 VOD playlist, verify avc1, hvc1 or av01 and the actual audio codec, and include normalized output probe data and observed tags in the manifests. No audio or video encode fallback.
- [x] Generate HEVC with E-AC-3, TrueHD, DTS and AAC plus ASS and PNG, AV1 with AAC, and negative VP9/Opus and H.264/Opus cases. FFmpeg 7.0.2 accepted TrueHD with experimental MP4 muxing enabled.
- [ ] Confirm the trial host's FFmpeg capabilities and client playback across codecs before the global backend switch. The switch and live Rutter integration remain separate work.

## Lazy PAR2 volume retrieval

- [x] Fetch the index or the smallest volume first and verify the FileDesc digest before requesting more. Preserve existing article checkpoints when sorting by NZB byte hints. Reuse recovery packets in the metadata volume.
- [x] Count damaged slices and request additional volumes smallest first until enough distinct valid recovery packets are available. Limit additional decoded volumes to min(source size, 512 MiB), exempt metadata, and record both separately in par2_detail. Use read-only packet views during repair.
- [x] Record requested files against generated sets over 80 MiB. Test intact and two-slice-damaged sets with and without an index, insufficient packets, and the source-relative budget failure.
- [x] Trial report confirmed the lazy metadata fetch. Bad Day still failed with a short download. See the download accounting revision below.

## Large-segment download accounting

- [x] Confirm enumeration of 2,566 and 3,072 segments across multiple XML blocks. The Bad Day shortfall is exactly 170 × 768,000 bytes. The old decoder rejected valid CRCs shorter than eight digits. Reproduced locally with a 768,000-byte article and accepted unpadded values without bypassing checksum comparison.
- [x] Require complete per-file payload counts and contiguous byte coverage before PAR2. Report logical outcomes and failed segment samples via download_detail. Distinguish unavailable articles from corrupt articles and structural assembly failures.
- [x] Compare a shuffled 3,072-article TLS fixture byte-for-byte after daemon SIGKILL and checkpoint corruption. Confirm a refused subset and a sparse file with all segment numbers stop before parity.
- [ ] Re-trial Bad Day and Pickpocket with fresh IDs in the isolated lab. For Bad Day, inspect source download_detail for 2,566 completed segments, 1,970,291,327 decoded bytes, zero missing and the unpadded_crc_articles count. Compare against the previous 170-article gap. The trial trailers were unavailable locally, so the poster-specific cause is unconfirmed. Verify AV1 publication and compare the HEVC control with its known-good output.

## M3 Phase 2 polling client

- [x] Review Worker routes and tests at Rutter 775dfbd (migration 0074). The Worker owns fallback and finalize. Duplicate claims can return 409.
- [x] Persist offers, acknowledged claims and a monotonic stage cursor in SQLite. Bind each job to its Worker origin and attempt generation. Reuse local assignment and scheduling with no new dependencies.
- [x] Send authenticated reports independently from execution. Hold uploaded jobs until commit or replay acknowledgement. Fence 409 and ignored attempts.
- [x] Verified loopback Worker, restart, lost commit response, stale claims and reports, poll outage, and a daemon retry after 503 with precise codec failure. Both full suites, vet and static Linux amd64 and arm64 builds passed. Live verification remains pending.
