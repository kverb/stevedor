# Stevedor

Linux NZB acquisition daemon with optional Rutter Worker polling and standalone local control. Polling is disabled by default. The Worker owns remote publication. SQLite owns the local library simulation. See [the implementation checklist](PLAN.md).

## Build and verify

Use Go 1.24.6 or compatible, CA certificates, ffmpeg and ffprobe on PATH. Validated with FFmpeg 7.0.2. Use a build with TrueHD-in-MP4 support. The 2018 static build rejected TrueHD even with experimental muxing enabled. Fixture generation additionally needs lavfi, libx264, libx265, libaom-av1, libvpx-vp9, libopus, AAC, AC-3, E-AC-3, DCA, TrueHD, PNG, ASS, SubRip and WebVTT. Tests bind ephemeral loopback ports. The pipeline test skips when either media executable is missing. Check its PASS line.

~~~sh
go test -v ./...
go test -race -v ./...
go vet ./...
mkdir -p dist
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -o dist/stevedor-$arch .
done
file dist/*
~~~

TestPipeline generates a 13-second MKV, shuffles two yEnc parts, authenticates to a scripted TLS gateway and uses a TLS path-style PUT/HEAD sink. It kills child daemons during BODY and playlist PUT, injects a 503, reopens SQLite, retries, checks exact source bytes and one commit, counts 312 frames and decodes the result. The sink checks payload hashes and authorization header shape. SigV4 code is adapted from rutter-transcode-agent/s3.go. Real R2 signature acceptance remains untested.

A local non-race run processed 513,899 source bytes in 0.211 s (~2.44 MB/s including restarts, excluding generation and playback), 522,134 packaged bytes, 1,036,033 logical scratch bytes at upload and 30,364 KiB peak test-process RSS. This tiny loopback sample excludes child RSS and database space. Benchmark realistic releases before tuning.

## Local operation

Run from a private, persistent, single-agent directory. Queue commands open queue.db there and apply the embedded, additive 001.sql and 002.sql migrations. Keep the database, WAL, scratch and objects together. These contain private posting information. Use a separate directory per lab and keep the bucket, agent ID and gateway stable. Set environment variables from agent.env.example through a trusted service manager. The gateway must use verified TLS. Missing credentials fail closed.

For an authorized local NZB and a configured test gateway, with the binary on PATH, submit an explicit native attempt.

~~~sh
python3 - <<'PY' | BACKEND=native stevedor dispatch
import json
print(json.dumps(dict(command_id='c1', op='assign', acquisition_id='request1',
    attempt_id='pick1', generation=1, revision=1, priority='normal',
    profile='hls-copy', indexer='lab', features={'policy':'lab-v1','score':10},
    nzb=open('example.nzb', encoding='utf8').read())))
PY
stevedor once
stevedor snapshot
stevedor events
stevedor history
stevedor stages
stevedor report
stevedor summary
~~~

Use daemon instead of once for continuous processing. Without S3_ENDPOINT, inspect objects/native/pick1/1/playlist.m3u8. With a trusted HTTPS S3 endpoint, set all S3 fields and restrict credentials to a disposable bucket. The agent uploads segments and init before playlist and package.json, checks metadata SHA-256 and length via HEAD, and records receipts. It uses single PUTs. Never reuse an attempt/generation prefix across databases.

## Rutter polling

Set both `RUTTER_URL` (Worker base URL) and `RUTTER_AGENT_TOKEN` in the private service environment and restart `stevedor daemon`. Keep the token separate from `CONTROL_TOKEN`. Use HTTPS outside loopback and configure the existing S3 credentials and bucket for the target environment. Without an S3 endpoint, the daemon permits new remote claims and execution only on loopback to avoid publishing local-only files. Keep the origin and bucket stable through restarts.

The daemon polls `GET /api/agent/assignments` immediately and then every `RUTTER_POLL_SECONDS` (default 30, minimum 10). It sends `X-Rutter-Agent-Token` on every request and refuses redirects. Either missing variable disables polling. Local control remains available and `once` skips remote jobs. The Worker selects the backend for its requests. `BACKEND` continues to control the local dispatch command.

* An offer is durable before `POST /api/agent/claim`. Only an acknowledged claim enters the native queue. Repeated offers for the same Worker, attempt and generation are skipped. The local attempt and acquisition IDs use a hash of that tuple so opaque IDs stay out of paths. Reports carry the original ID and generation.
* SQLite records the furthest stage reached and the last stage acknowledged. The sender catches up in order through downloading, verifying, packaging, uploading and committing even if execution revisits earlier stages. Transient HTTP failures back off independently of execution. A failed job sends its exact reason to `POST /api/agent/report`. Rutter owns release fallback and retry. Local pause, resume, priority changes and cancellation are available until committing.
* After upload the job waits in `committing`. The sender uses the sealed file inventory, exact uploaded prefix, SHA-256 digests, normalized probe and WebVTT inventory to retry the same commit across restarts. An acknowledgement including a replay completes the job and permits scratch cleanup. HTTP 409 or a terminal ignored response fences the attempt. No remote job writes the simulated library.
* Stage reports include an optional integer `progress` from 0 to 99. A stage transition signals completion. The sender samples at most every ten seconds between transitions and skips unchanged values. It counts decoded payload bytes, verified files and the single extracted archive member, estimated six-second HLS segments, and confirmed upload bytes. PAR2 and extraction share `verifying`. The daemon keeps percentages in memory and the Worker retains the maximum within a stage across daemon restarts.
* A lost **claim** response can leave the Worker claimed while a retry returns 409. The Phase 1 API cannot confirm ownership in that case. Reconcile the fenced attempt on the Worker before reissuing it. Inspect delivery progress without exposing the NZB using the following query.

~~~sh
sqlite3 queue.db 'SELECT id,request_id,attempt,generation,job,phase,reached,sent,retries,due,reason FROM rutter_attempts ORDER BY id DESC LIMIT 20'
~~~

### Offline Worker

Use two terminals with the same disposable `RUTTER_AGENT_TOKEN` and a fresh lab queue. In the first, serve one assignment from standard input. The simulator listens on 127.0.0.1:8766, logs transitions and keeps state in memory.

~~~sh
python3 - <<'PY' | stevedor simulate-worker
import json
print(json.dumps(dict(attempt_id="lab-1", request_id=1, generation=1,
    nzb_name="example.nzb", nzb_xml=open("example.nzb", encoding="utf8").read())))
PY
~~~

In the second terminal use the test gateway that serves the fixture articles and the local object sink.

~~~sh
RUTTER_URL=http://127.0.0.1:8766 S3_ENDPOINT= stevedor daemon
~~~

Use a fresh attempt ID for each new run. For a self-contained test with a scripted TLS gateway, run `go test -v -run TestRutter ./...`. The tests use loopback only and exercise SQLite restart, lost commit acknowledgement, stale claims and reports, outage recovery and codec rejection.

## Backend and queue contract

* dispatch reads one JSON assignment from stdin. BACKEND defaults to nzbget. The legacy adapter needs HTTPS NZBGET_URL, username and password plus name, category and optional parameters (string map), nzbpriority and addtotop. It preserves the 11-parameter Rutter append call and uses attempt_id as DupeKey. A durable legacy claim fences a switch to native. Repeated dispatch returns the previous NZBGet ID or uncertain. Reconcile uncertain results manually against queue and history. Legacy monitoring and publication remain Rutter responsibilities.
* command directly targets native control. Use it for pause, resume, set_priority, cancel and retry_stage. Include command_id, attempt_id, generation and a strictly increasing revision. Keep IDs unique, 1–80 ASCII letters, digits, hyphens or underscores. Priorities are idle, background, normal, high and immediate. Assignments embed NZB XML (8 MiB maximum, 16 MiB JSON envelope). No remote URL fetch. Only trusted operators should submit commands.
* A nonempty CONTROL_TOKEN enables daemon HTTP on 127.0.0.1:8765. Use an SSH tunnel for remote access. Send X-Rutter-Agent-Token for POST /command or GET /snapshot. Responses are command status text or newline-delimited JSON. CLI example for pausing a running attempt follows.

~~~sh
echo '{"op":"pause","command_id":"c2","attempt_id":"pick1","revision":2,"generation":1}' | stevedor command
~~~

* The simulator accepts optional alternatives in Rutter rank order. Each has attempt_id, indexer, features, nzb and eligible (explicit true required) or rejection. Put decision-time score components, search ID, policy version and quality facts in features. Keep secrets and URLs out of metadata. The first candidate is presumed authorized. On password_required, unsupported_format, par2_unsupported, unsupported_video_codec or unsupported_audio_codec, try the next eligible distinct payload/parity pair. Fallback admission checks three jobs, four hours and 128 GiB of observed NNTP response bytes. These are admission thresholds, not hard in-flight limits. Ambiguous 430s, damaged data and processing failures require operator review. Use retry_stage for a failed latest attempt.
* history includes untried candidates and a smoothed compatibility estimate per indexer, unused by dispatch. summary counts all acquisition IDs including unresolved cases. First and eventual successes use the first and latest job. Percentiles use completed acquisitions only. Wasted bytes sum failed job response bytes, including NNTP headers after TLS. Provider is unknown. stages uses second-resolution transition times. Repeated attempts within one stage have aggregate counters.

## Limits and recovery

The daemon schedules up to ACTIVE_JOBS (1–8, default 3), sharing CONNECTIONS TLS sessions (1–32, default 4) at article boundaries. Repair and packaging each serialize. Upload currently shares the packaging slot. Use a dedicated scratch volume. FREE_BYTES sets the floor in bytes. Admission uses declared sizes and repeated free-space checks. Concurrent jobs can overcommit disk. SQLite commits each synced range. Restarts recheck CRCs or reuse a hash-verified package. Completed scratch is removed after local acknowledgement. The daemon sweeps cancelled and completed scratch each minute and failed scratch after seven days. Expired retries can redownload. Metadata and orphaned remote objects remain until operator review.

### Download completion and diagnosis

Each payload file must have one validated range for every NZB segment, with no overlaps or gaps from byte zero to the yEnc total. The agent rechecks saved ranges on restart. It accepts one to eight hexadecimal CRC digits, including checksums with omitted leading zeroes, and verifies their numeric value. Any supplied whole-file CRC must also match. Missing or invalid payload articles block PAR2, even when the post includes recovery volumes. PAR2 still checks and repairs fully assembled payloads against the independent PAR2 digests.

After retries the agent reports download_missing_articles for unavailable articles, download_corrupt_articles for invalid articles and download_invalid_assembly for inconsistent ranges, lengths or whole-file checksums. A gateway miss remains uncertain. Authentication, resource and transport failures retain their own reasons. Use retry_stage to reuse validated ranges.

Use `stevedor events` to inspect each download_detail event. Its reason field contains JSON with the scratch filename and logical segment counts for that pass. For a completed payload, segments_expected equals segments_resumed plus segments_fetched and segments_missing is zero. Unresolved segments include missing_uncertain, integrity_failures, other_failures and unattempted. The event also includes decoded_bytes, unpadded_crc_articles for newly accepted parts and a sample of up to 32 failed segment numbers. Wire counters include retries. Message-IDs are omitted.

TestLargeDownloadRestart uses 3,072 individually marked ranges in three XML blocks over a TLS fixture. It kills the daemon beyond 2,048 requests, damages one checkpoint, resumes and compares the complete file. TestMissingArticlesStopBeforeParity verifies that three refused articles produce three logical misses and no recovery requests.

### Supported input

The hls-copy profile accepts a single Matroska title, direct or in one regular RAR entry. It selects by absolute ffprobe index and copies both primary tracks without encoding.

* Video uses the first H.264 (h264), HEVC (hevc) or AV1 (av1) stream, excluding attached pictures and cover art.
* Audio uses the first default AAC (aac), AC-3 (ac3), E-AC-3 (eac3), DTS (dts) or TrueHD (truehd) stream. If none of the supported streams is marked default, the first supported stream wins.
* Missing primaries yield unsupported_video_codec or unsupported_audio_codec. The codec_detail event records the role and observed codecs in its reason field. VP9, MPEG-2, VC-1, Opus, FLAC and MP3 remain outside this profile. No attempt switches to NZBGet or triggers an audio or video encode.

The six-second fMP4 VOD media playlist references init.mp4 through EXT-X-MAP. Its video sample entry must be avc1 for H.264, hvc1 for HEVC or av01 for AV1. The agent explicitly requests hvc1 and enables FFmpeg experimental MP4 muxing only for TrueHD. It probes the finished playlist before sealing and checks both codecs and the video tag. The kept tracks record the observed tags. The probe field in package.json and the publication manifest describes the packaged tracks in Rutter's normalized shape, using output indexes. Stream selection retains the original source indexes. Successful muxing does not establish client playback support, especially for DTS and TrueHD.

SubRip, ASS, mov_text and WebVTT tracks become WebVTT files in the package prefix. Names use sub-&lt;language&gt;-&lt;source index&gt;.vtt or sub-&lt;source index&gt;.vtt for an unknown or unsafe language tag. Sidecars are independent of the HLS playlist. The publication manifest lists streams.kept, streams.sidecars and streams.dropped with source indexes and codecs. Sidecars include language and filename and appear in files with hashes and sizes. Drops include a reason for image subtitles, cover art, additional video or audio and other unused streams. The uploaded package.json retains ffprobe's streams array and includes the same accounting under stream_selection.

Ambiguous payloads still fail explicitly. Stored entries use checksum verification then private loopback Range reads. Compressed entries materialize at a fixed path with a 64 MiB dictionary limit and 128 GiB output cap. Multipart names must identify contiguous partNN.rar volumes from 1. No passwords.

### PAR2 verification and repair

After payload acquisition, the agent requests the index first. If there is no index, it requests the smallest volume by summed NZB segment sizes. It uses that file's Main, FileDesc and IFSC packets to check the source. **An intact source needs only the metadata file**, even when the complete volume set is much larger than the repair budget. Missing or unreadable metadata may require another candidate. Request order leaves the original scratch filenames and checkpoint IDs intact.

* Verification accepts one nonempty source up to 256 GiB, a positive slice size divisible by four and exactly ceil(file size / slice size) source slice records, up to 32,768. The initial check streams the unpadded source against the FileDesc MD5. Multipart RAR sets do not receive PAR2 repair.
* On a digest mismatch, the agent checks aligned slices once to determine the damage. Repair supports slices up to 64 MiB. A damaged final slice needs a full recovery packet. Any usable recovery packets in the metadata file count toward repair immediately. The agent requests additional volumes smallest first and stops as soon as enough distinct checksum-valid recovery exponents are present for this set. It runs repair once, then checks slice hashes and the whole-file digest. It accepts up to 256 distinct recovery packets per set, each a full slice with exponent below 65,535.
* Up to 64 parity files may be listed. The additional repair volume budget is **min(source size, 512 MiB)**. Metadata fetches are exempt. Accounting uses decoded file sizes including packet headers, partial files and resumed volumes. NZB size hints determine ordering. The yEnc total is checked before writing a range, so an oversized volume can be rejected after article requests are already in flight. The wire counter includes those reads and metadata.
* Envelope, budget and insufficient-packet failures report par2_unsupported with JSON in the par2_detail event reason. Inspect limit, metadata_bytes, fetched_for_repair, budget, damaged_bytes, requested_bytes (for a rejected volume), cumulative_bytes and set geometry. Damage is measured in full slice bytes. Unknown geometry before metadata validation is zero. A budget failure does not prove provider exhaustion.

The agent maps verified volumes read-only and retains recovery packet views instead of copying whole volumes into the Go heap. Additional retained recovery data cannot exceed the repair fetch budget. Recovery from the metadata file is separate. For R usable recovery packets and D damaged slices, the solver holds at most (R + D + 1) × slice size in live slice buffers. R slices are file-backed, D copied right-hand sides become the solutions, and one buffer holds source data. A single solver runs at a time. At the 512 MiB budget plus an exempt volume, repair can exceed the 512 MiB soft Go heap target or the sample service's 1 GiB memory limit. Measure large damaged sets on the trial host before rollout.

## Staging and rollback

On a disposable Linux host create an unprivileged stevedor user and group. Install the matching binary at /usr/local/bin/stevedor and the unit at /etc/systemd/system/stevedor.service. Install tools and CA roots, provision private NVMe at /var/lib/stevedor owned by that user, and populate root-only /etc/stevedor/agent.env from the example. Run systemctl daemon-reload and systemctl start stevedor. Inspect journalctl -u stevedor and the snapshot from the same directory. Stop the service before copying state or replacing the binary. Back up the entire directory with the service stopped.

For rollback stop native admission, reconcile active attempts and library commits, then keep new dispatches on NZBGet. Never append an existing attempt again on a different backend. Rutter's existing selection and NZBGet deployment are unchanged. The simulator does not make assets visible to Jellyfin.
