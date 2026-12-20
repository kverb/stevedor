# Brief: support the major codecs (HEVC, AV1) — stream copy, wider audio set

Repo: ~/repos/stevedor (commit f43dd2a). Direction change from the
owner: the whole NZB pipeline will switch to this daemon (one admin
switch in Rutter, no per-release routing between clients). The
H.264-only envelope is therefore the prime-time blocker. Most real
picks are x265/HEVC; AV1 appears regularly; H.264 remains common.

## Required changes

1. Video acceptance: h264, hevc and av1 are packageable, all by stream
   copy into the existing profile (6-second CMAF segments, VOD
   playlist, init.mp4). No transcoding anywhere in this change: a
   codec that cannot be copied into fMP4 fails with a precise reason,
   it never triggers an encode.
2. Audio acceptance: aac, ac3, eac3, dts and truehd are packageable by
   stream copy. Primary selection keeps the current rule (default
   disposition first, else first) across the wider set. Extra audio
   streams keep the current treatment (dropped, recorded).
3. Stream selection generalizes: selectStreams picks the first
   in-envelope video stream and the chosen in-envelope audio stream by
   probed index, exactly as today. Cover-art exclusion and the
   subtitle sidecar rules are unchanged (text codecs to WebVTT,
   image codecs skipped and recorded).
4. Failure reasons stay precise: a video stream set with no in-envelope
   codec fails `unsupported_video_codec`; audio likewise
   `unsupported_audio_codec`; the codec_detail companion event lists
   what was found. (Example: vp9 + opus fails on video and names vp9;
   h264 + opus-only fails on audio and names opus.)
5. Playlist correctness per codec: the generated playlist must carry
   the right codec signalling for the copied stream (avc1 for H.264,
   hvc1/hev1 for HEVC as ffmpeg emits it, av01 for AV1). Pin the
   expected signalling in tests per codec fixture so a silent muxer
   change is caught. If ffmpeg needs an explicit tag for HEVC
   (e.g. -tag:v hvc1) to produce Apple-playable output, set it and
   record the tag in the manifest.
6. Manifest truthfulness: package.json stream_selection and the sealed
   manifest record the actual kept codecs, as today. The normalized
   probe Rutter will consume at commit time must show hevc/av1 and the
   real audio codec — no normalization may rewrite them to a canonical
   pair.
7. Trial-geometry parity checks (PAR2, packaging) must keep passing:
   the two published trial packages (Southern Charm H.264, Midnight
   Diner H.264) are the regression controls.

## Tests

Synthesize fixtures with the existing lavfi generation:
- hevc + eac3 -> packages; playlist carries HEVC signalling; manifest
  records hevc/eac3 as kept.
- av1 + aac -> packages; playlist carries av01 signalling.
- hevc + truehd -> packages; manifest records truehd.
- hevc + aac + ass + png cover -> packages; sidecar produced; cover
  recorded dropped (proves selection still works off H.264).
- vp9 + opus -> fails unsupported_video_codec, detail names vp9.
- h264 + opus only -> fails unsupported_audio_codec, detail names opus.
All existing tests stay green, including -race and the pipeline
kill/restart test. go vet clean.

## Constraints

- Stream copy only. No new external tools, no CGO, both dist binaries
  still build.
- No changes to the control contract, the command/event schemas, the
  PAR2 stage, or the NZBGet backend path.
- Update README.md (supported-input section) and PLAN.md so the stated
  envelope matches: video h264/hevc/av1, audio aac/ac3/eac3/dts/truehd,
  everything else a precise failure.

## Context for the envelope choice

With a single global backend switch there is no per-release fallback
to NZBGet: a release outside this envelope fails its attempt. The set
above covers the mainstream of current posting (x264/x265/AV1 video;
AAC and the Blu-ray-family audio codecs). Deliberately still out:
vp9, mpeg2, vc1 video; opus, flac, mp3-only audio. If a fixture shows
one of those is trivially copyable and common, flag it in the notes
rather than widening silently.
