# Implementation plan and resume checklist

The writable project starts with only the brief. Inspected neighboring Rutter DESIGN, intake/rank, scheduler, D1 0044/0057, transcode agent and proxy. Keep siblings unchanged. Build a standalone CGO-free binary with modernc SQLite (same version as proxy), bounded workers and external ffprobe/FFmpeg.

- [x] M1 Local control simulator with transactional command revisions, durable jobs, article checkpoints, events and commit guard. Verified TLS BODY, yEnc, direct MKV, six-second CMAF, immutable prefix, local sink and signed PUT. Verified DB reopen after upload failure and local playback. SIGKILL during BODY and playlist PUT, then 503 and retry passed. Real R2 and lost remote commit acknowledgement remain untested.
- [ ] M2 Evaluate embedded repair and archive readers against fixtures. Fail closed on unsupported inputs. Defer speculative reads.
- [ ] M3 Consume ordered, quality-gated decisions, deduplicate payloads, record outcomes and test fallback. Add remote control and reporting. Production requires coordinated Worker changes.
- [ ] M4 Measure before enabling overlap or scripts.

Integration boundary: intake.ts has two append paths after rankCandidatesWithRejected and dispatch safety checks. Select exactly one backend there, default NZBGet. Native needs separate attempts exempt from scheduler.ts ghost/vanish sweep, linked to requests, ranked_sets.search_run_id and pick_outcomes. Use X-Rutter-Agent-Token like client.go and a generation-checked commit to stream_packages with source_key, prefix and normalized probe. Simulate locally until Worker support exists. Keep gateway attribution unknown. Avoid production calls.

## Progress after initial slice

- [x] M2 single-source PAR2 parse/verify/repair and MD5 recheck with joamag v0.1.0 (Apache 2.0). gopar reads entire source files in decoder.go. Chose rardecode/v2 v2.4.6 (BSD) for checksum verification, stored seek and bounded compressed extraction. Local threshold and RAR4 fixtures pass.
- [ ] M2 independent PAR2 fixtures, multiple sets/files, damaged packet selection, cancellation during repair, solid/RAR5/compressed corpus, early proof.
- [x] M3 local ranked history, quality gates, exact A/B/C skip, compatibility-only shadow score, byte counters, authenticated control, TLS NZBGet dispatch selector with uncertain-outcome fence.
- [ ] M3 production Worker integration, D1 commit and replay, normalized probe and sidecar rules, live gateway correlation and cohort evaluation. Keep disabled until verified.
- [x] Verified cross-volume stored reads and HTTP HEAD, 206, 416. Exercised weighted pool ordering, low disk, overlap and holes. Verified 312 frames, 11 normal and race-enabled tests, go vet, both static Linux builds.
- [ ] Operational hardening before rollout includes hard disk reservations across jobs, true in-flight budgets, automatic processing backoff, package timeline and codec checks, original asset support, orphan cleanup and production-scale throughput/RSS. Exercise concurrent control and lost acknowledgements against a staging Worker.
- [ ] M4 retain the current sequential packaging default. Collect representative baseline data before optimizing. Scripts, distributed work and external telemetry exporters remain disabled.

## Processing strategy revision

- [x] Replace the two-stream gate with absolute-index H.264 and default-preferred AAC selection. Preserve the six-second CMAF copy profile. Package text subtitles as WebVTT and record every retained, converted and dropped stream. Codec failures participate in candidate fallback and shadow history.
- [x] Exercise ASS, dual SubRip with PNG, PNG before video, second AAC default, AC-3 only and HEVC locally. Fixtures resume from verified scratch ranges and inspect the committed library manifest or codec failure and next candidate.
- [x] Trial report confirms Southern Charm S12E06 published with its sidecar. Midnight Diner stopped at PAR2 verification before packaging.

## PAR2 slice-size revision

- [x] Verify one nonempty source up to 256 GiB via streaming whole-file MD5. Accept any positive multiple-of-four slice size with exactly ceil(file size / slice size) records, at most 32,768. Limit repair to 64 MiB slices. Recheck repaired slices and whole-file digest.
- [x] Allow at most 64 posted parity files, 80 MiB cumulative parity per recovery pass and 256 recovery packets per parsed set, each one full slice with exponent below 65,535. Serialize parsing and repair. Report par2_unsupported with par2_detail through the existing event schema.
- [x] Local fixtures cover 10,000,000-byte slices through publication, intact and damaged payloads, a 20 MB recovery volume, exact 64 MiB repair, larger verify-only slices, multiple targets and invalid metadata.
- [ ] Re-trial Midnight Diner S01E03 DBTV in the isolated lab under fresh acquisition and attempt IDs. Check publication, two WebVTT sidecars and cover-art accounting. Keep Southern Charm as the small-slice regression control. No live changes made locally.
