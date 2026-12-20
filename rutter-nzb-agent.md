# Rutter native NZB acquisition agent

## Implementation brief for Codex

Build a portable Go daemon on one Linux VPS that turns an NZB into verified media in R2 and reports what happened to Rutter. The product goal is to shorten time to playable media by learning from every release attempt. A failed post should trigger a better candidate quickly. A transient outage or packaging error should preserve completed work.

First inspect repository instructions, existing acquisition and NZBGet integrations, job schemas, authentication, R2 object conventions, FFmpeg profiles and the playback contract. Reuse those interfaces where available. The names, protocol and defaults below are proposals. Document mappings and deviations. If only the agent repo is available, implement a local control-plane simulator and contract tests. Do not claim production integration until tested against Rutter.

Implement milestone 1 first as a runnable vertical slice. Keep each milestone independently testable. Preserve the existing NZBGet path behind a backend selector for rollback. Never dispatch one attempt to both engines.

## Ownership and deployment

- Rutter owns discovery, user quality constraints, candidate selection, desired queue order, attempt budgets and the transaction that makes media visible.
- One agent owns execution, local scheduling, durable SQLite checkpoints, NVMe scratch files, verification, repair, packaging and direct R2 uploads. Keep media out of the Worker. Run as an unprivileged systemd service.
- Keep the existing static-IP Linode nntp-proxy separate. Give the agent its own gateway credentials. Use authenticated NNTP over verified TLS. The gateway owns upstream credentials, provider ranking, connection pools and failover. Other downloaders continue to share it.
- Build with CGO_ENABLED=0 for Linux amd64 and arm64. Prefer embedded Go libraries including SQLite. FFmpeg and ffprobe are explicit external media tools. Report versions and capabilities at registration. Avoid mandatory UnRAR, PAR2 executables, FUSE, a broker or a container runtime.
- Start with a single host and parallel article retrieval. Defer multi-host coordination, distributed HLS packaging and custom codecs.

## Delivery milestones

1. Native download through publication. Local CLI plus control adapter, persisted queue, NZB ingestion, NNTP/yEnc, a directly posted MKV fixture, ffprobe, existing HLS profile, R2-compatible test sink, publication acknowledgement and basic metrics. Unsupported input must produce an explicit result. No silent success.
2. Reliable release processing. Embedded PAR2 verification and repair, multipart RAR handling, virtual store-mode reads, compressed fallback, selective parity retrieval and safe early termination. Gate production rollout on representative fixtures.
3. Close the loop. Integrate live Rutter controls and history, deduplication, automatic candidate fallback, operational reports and outcome-based ranking in shadow mode. Collect decision and attempt records from milestone 1.
4. Optional optimizations. Overlap packaging with acquisition, add controlled scripts and export detailed telemetry. Promote only after measuring gains.

## Control contract and durability

Use an authenticated outbound WSS connection to a Rutter Durable Object if no agent transport exists. Use HTTPS for bounded NZB transfer. Accept only trusted origins, verify the expected NZB digest and never log signed URLs. Keep credentials local or short-lived and scoped.

An acquisition represents one requested title, episode or upgrade. An attempt represents one selected release. Stage retries stay within an attempt. Carry acquisition_id, attempt_id, release_fingerprint, agent_id and assignment generation through events, checkpoints and output manifests.

- Commands include assign, set_priority, pause, resume, cancel, retry_stage and snapshot. Include command_id and monotonically increasing desired revision. Persist before acknowledging. Duplicate commands return the previous result and stale revisions cannot undo newer ones.
- Example assignment payload
  ~~~json
  {"v":1,"command_id":"c1","revision":1,"generation":1,"op":"assign","acquisition_id":"a1","attempt_id":"t1","nzb_ref":"n1","priority":"normal","profile":"hls-copy"}
  ~~~
- Emit ordered, versioned events with attempt ID, generation, sequence, UTC time, stage, kind, counters and structured reason. Persist transitions and publication requests in a SQLite outbox. Replay until acknowledged. Coalesce live progress to about once per second per active job. Deduplicate by attempt, generation and sequence.
- On disconnect finish assigned local work within budget. Reconcile desired state and last acknowledged sequence on reconnect. Require Rutter to validate the active generation and cancellation state before committing publication. A stale or cancelled agent cannot replace a newer result.
- Persist jobs, file manifests, article completion bitmaps, exceptional ranges, stage runs, upload receipts and outbox rows. Batch durable checkpoints. Flush file data before committing completion or revalidate uncertain ranges on restart. Resume the earliest incomplete stage. Only invalidate downstream artifacts dependent on changed inputs.
- Normal stage order is probe → download → verify → repair if needed → reverify → expose media → analyze → package → upload → publish → cleanup. Track waiting, paused, cancelled, failed and complete separately. Pause stops new work at safe boundaries. Cancel drains or terminates subprocesses, prevents publication and schedules scoped cleanup.

## Scheduling and storage

Suggested starting limits are 32 gateway connections total, 3 active downloads, 1 repair, 1 packaging job and 4 uploads. Make them configurable. A 50-slot primary provider pool is shared with other clients. The agent has no guaranteed share.

Use weighted fair scheduling across jobs at article boundaries with priorities immediate, high, normal, background and idle. Lend spare capacity to active jobs. Bound RAM, subprocess concurrency, retries and write queues. Reserve disk per job for sources, repair, fallback extraction and output before admission. Stop admitting work at a configurable free-space floor. Report resource waits separately from failures. Retain verified source volumes until publication is acknowledged. Expire failed scratch files under a documented retention policy.

## Download and recovery

1. Parse bounded NZB XML. Reject malformed IDs, control characters, conflicting segment numbers, excessive expansion and invalid sizes. Preserve Message-ID case. Group by posted file, track article numbers and identify parity separately. Treat subjects and declared sizes as hints. Resolve obfuscated names using yEnc, PAR2 metadata and content signatures.
2. Fetch BODY by Message-ID using reusable connections. Handle dot-stuffing, response framing, timeouts and truncated responses. Discard desynchronized sockets. Decode yEnc, validate available part and whole-file CRCs, bounds and lengths. Convert one-based inclusive offsets to zero-based ranges. Write out of order with WriteAt. Reject conflicting overlaps and track holes explicitly. Never treat sparse zeroes as received data.
3. Separate definitive absence, corrupt data, authentication errors, throttling and transient gateway failures. Retry transient failures with bounded exponential backoff and jitter. Verify the gateway can distinguish exhausted providers from temporary failures. If ambiguous, preserve uncertainty and avoid declaring permanent loss.
4. Fetch the small PAR2 index early if available. Track recovery sets separately. Map missing byte ranges to distinct affected source slices using verified offsets. Several articles can damage one slice and one article can damage several. Track confirmed losses separately from estimates. Verify surviving slices and fetch only enough usable, independent recovery packets. Recalculate when parity itself is damaged.
5. Abandon early only when a proven lower bound on irrecoverable source slices exceeds the upper bound on obtainable recovery slices for a required set, after alternatives and retries. Account for duplicate source content and alternate recovery sources. Unknown offsets or incomplete manifests invalidate a proof. Keep estimated health visible. Label a budget-based stop separately. Without PAR2 require complete coverage and all applicable integrity checks.
6. Evaluate joamag/parchive-go first and akalin/gopar as an alternative behind a recovery interface for inspection, verification, repair, cancellation and progress. Confirm APIs, licenses, memory behavior and interoperability on fixtures before pinning. Bound memory for malicious packet sizes and large repairs. Isolate in a subprocess of the same binary if necessary. Reverify repaired bytes before use.

## Archive and media pipeline

- Expose sequential media as io.ReadCloser plus name and size. Add io.ReaderAt and io.Seeker for seekable sources. Direct files and virtual stored RAR entries should share the same packaging path.
- Build a narrow RAR4/5 parser for unencrypted store-mode files. Validate header checksums, volume ordering, split flags, data boundaries, per-file sizes and applicable content checksums. Map logical media offsets to volume, physical offset and length. Support entries crossing volumes and multiple entries per volume. Never assume one volume equals one media file. Measure the real store-mode fraction.
- For compressed or solid archives evaluate nwaples/rardecode/v2 with multi-volume input. Materialize selected files when seeking is required. Detect encrypted or unsupported inputs and report password_required or unsupported_format unless a supported credential workflow exists. Treat names as untrusted. Reject traversal, links, device entries, excessive output and unsafe archive nesting.
- Present virtual files to FFmpeg through a loopback-only HTTP Range endpoint with a per-job secret, correct length, HEAD, 206 and 416 responses. Keep arbitrary paths inaccessible. Never claim seekability for a sequential decoder.
- Match Rutter's existing handling of main titles, episode packs, audio languages, subtitles, original Direct Play assets and metadata. Flag ambiguous matches. Probe actual streams and compare them to candidate claims. Prefer fMP4 HLS stream copy for compatible tracks with a six-second target and actual keyframe-aligned durations. Follow existing rules for incompatible audio or video. Never silently drop tracks or start expensive video transcoding.
- Support HLS, original, or both according to policy. Use immutable attempt/generation prefixes in R2. Upload closed segments and initialization objects, validate lengths and checksums, then publish child playlists and the master. Check every URI, timeline continuity, expected duration and playback compatibility. Only Rutter's idempotent commit makes the validated manifest visible. Recover lost acknowledgements by querying commit status. Clean orphaned prefixes and incomplete multipart uploads without touching published assets.
- Optional scripts use locally allowlisted executables, JSON input/output, deadlines, restricted environment and explicit failure policy. Never run shell supplied in an NZB or remote command.
- Later, allow FFmpeg to consume verified contiguous ranges during download with bounded read-ahead. Keep repairable source data. If repair changes consumed bytes, invalidate and regenerate affected output, restarting packaging if dependencies are uncertain. Withhold publication until final verification.

## The acquisition feedback loop

Record every candidate considered, the features known at decision time, score components, policy version, rejection reasons and selected rank. Preserve indexer provenance. Compute a versioned digest over the sorted, length-prefixed, deduplicated exact Message-IDs for payload files, excluding known parity. Track parity variants separately. This detects exact repost listings with the same IDs. Overlap or title similarity alone cannot prove identity. Defer fingerprinting until NZB data is available and record unknown identities honestly.

| Outcome | Rutter action | Ranking treatment |
|---|---|---|
| Confirmed insufficient parity | Try next distinct viable candidate within budget | Availability failure for this post |
| Gateway unavailable or auth failed | Back off or block agent and alert | Infrastructure issue |
| Invalid archive or missing password | Try compatible alternative if allowed | Packaging or compatibility outcome |
| FFmpeg or R2 failure | Retry stage using local artifacts | Processing issue |
| User cancellation or budget stop | Stop and preserve reason | Censored outcome |
| Publication acknowledged | Complete acquisition | Success with measured cost |

Bound attempts, elapsed time and bytes per acquisition. Respect user quality constraints on every fallback. Do not retry an identical failed post from another indexer unless new evidence changes recoverability. For example, if A and B list the same failed payload with identical parity, skip B and try C. If B has additional usable parity, reconsider repair first.

Persist per-attempt and per-stage durations, queue wait, actual downloaded wire bytes, decoded bytes, missing articles, retries, integrity failures, slices repaired, parity bytes, scratch high-water mark, packaging mode, upload bytes, selected tracks and terminal reason. Measure request-to-playable from initial request through publication, including failed attempts. Separate measured wasted bytes from estimated avoided downloads.

Provider attribution requires explicit gateway correlation. Until available report unknown. Keep provider attempts separate from logical article retrievals. Never assign a provider from pool order. Avoid raw credentials, NZB URLs and Message-IDs in exported logs.

Report first-attempt success and eventual success per acquisition, plus repair rate, exhausted attempts, p50/p95 time to playable, wasted GB per success and advertised/actual media mismatches. Show counts and denominators, with unresolved, cancelled and infrastructure cases separate. Break down by indexer, group, age, size, codec and packaging. Distinguish discovery coverage from post availability. Use Rutter's existing durable store for decisions and outcomes. Optional aggregate dashboards and Parquet exports can follow.

Begin with existing ranking and deterministic fallback. Later compare predicted completion, repair cost and latency against actual outcomes. Smooth sparse cohorts toward the overall rate. Use time-separated evaluation, record selection probabilities if exploring, and never count untried candidates as failures. Require evidence of better first-attempt success or time to playable at equivalent quality before changing defaults.

## Acceptance tests and handoff

Use generated or authorized fixtures, a scripted TLS NNTP server and a local R2-compatible sink. Run without production credentials.

- Fetch a shuffled multipart yEnc fixture through the agent, verify exact bytes, remux, upload and play the resulting HLS. Reject bad CRCs, truncated articles, conflicting ranges and path traversal.
- Kill and restart during download, upload and publication acknowledgement. Verify durable ranges survive, retries reuse valid artifacts and exactly one library record appears. Test duplicated commands, stale generations and cancellation racing publication.
- Confirm connection limits under contention, priority changes without starvation, backpressure on low disk and continued progress after reconnect.
- Compare random reads across stored RAR boundaries with known original bytes. Cover compressed fallback, encrypted input and malformed headers.
- Corrupt and delete slices in independently generated PAR2 fixtures. Test overlapping losses, damaged recovery packets, exact recovery threshold, one slice beyond it and an ambiguous timeout. Verify repaired file hashes against originals.
- Exercise the A/B/C fallback example. Verify complete decision history, correct denominators and no new download on R2 failure.
- Deliver source, migrations, example configuration, service unit, reproducible fixture generator, test commands, deployment and rollback notes. Run Go tests, race tests where supported and both CGO-disabled target builds. Report measured throughput, peak RSS, scratch usage and any unverified integration or unsupported format.
