# Brief: revise the packaging acceptance policy (extra streams must not fail a job)

Repo: ~/repos/stevedor (commit b66f46a). The daemon is staged on a trial
Linode (stevedor-ord-1) with its own gateway client and an isolated R2 lab
bucket. Two real NZBs were run end to end on 2026-12-19. Both downloaded
fully through the production gateway and passed PAR2 verification. Both
then failed at the package stage with reason `unsupported_format`.

## Evidence

The gate is in media.go (package step): after ffprobe, the job is accepted
only when an h264 video stream exists, an aac audio stream exists, AND
len(probe.Streams) == 2. Any third stream fails the job.

Real files that failed, both with in-envelope primary streams:

1. Southern Charm S12E06 480p x264-mSD (single MKV, 257 MB):
   h264 video, aac audio, ass subtitle.
2. Midnight Diner: Tokyo Stories S01E03 NF WEB-DL DBTV (single MKV,
   314 MB): h264 video, aac audio, subrip subtitle x2, png stream
   (attached cover art; codec_type "video").

Nearly every real release carries subtitle tracks, and many carry cover
art. The current policy rejects nearly all real input after the full
download cost is sunk. The ffmpeg command already maps only 0:v:0 and
0:a:0, so packaging itself never needed the count check.

## Required changes

1. Acceptance: a job is packageable when it has at least one h264 video
   stream and at least one aac audio stream. Extra streams never fail
   the job by themselves.
2. Stream selection by probed index, not by type order: choose the h264
   stream and the chosen aac stream by their absolute ffprobe indexes
   and map those. A cover-art stream (png/mjpeg, or disposition
   attached_pic) may precede the real video in the stream list; 0:v:0
   alone is not a safe selector. Among multiple aac streams pick the
   one with the default disposition, else the first; record the choice.
3. Subtitles: extract every text subtitle stream (subrip, ass, mov_text,
   webvtt) to a sidecar file in the same immutable package prefix,
   converted to WebVTT, named with its language tag when the stream
   carries one (sub-<lang>-<n>.vtt, or sub-<n>.vtt when unknown). List
   each sidecar in the package manifest with source stream index,
   codec and language. Image-based subtitle codecs (hdmv_pgs_subtitle,
   dvd_subtitle) cannot convert to WebVTT: skip them and record the
   skip in the manifest; do not fail the job.
4. Cover art and any further video streams: drop silently, record in
   the manifest as dropped with the reason.
5. Extra audio streams beyond the chosen primary: drop for now, record
   in the manifest. (Alternate audio renditions are a later profile
   decision, not this change.)
6. Fail closed, with precise reasons, only for a genuinely unusable
   primary: no h264 video -> failed reason `unsupported_video_codec`;
   no aac audio -> `unsupported_audio_codec` (name the codecs found in
   the event detail). Retire the bare `unsupported_format` for these
   cases and keep selection.go's terminal-skip semantics working for
   the new reasons (a release blocked on codecs is a permanent skip for
   that candidate, as unsupported_format is today).
7. Manifest accounting: the package manifest gains a streams section:
   kept (index, codec, role), sidecars produced, dropped (index, codec,
   reason). The publication record must let a reader reconstruct exactly
   what the package contains and what was left behind.

## Tests

Extend the existing fixture generation (lavfi) to synthesize and pass:
- h264 + aac + ass subtitle -> packages; one WebVTT sidecar in the
  manifest and under the prefix.
- h264 + aac + 2x subrip + png cover -> packages; two sidecars; cover
  recorded as dropped.
- png cover listed BEFORE the h264 stream -> packages the h264 stream
  (proves index-based mapping).
- h264 + 2x aac (second marked default) -> packages the default stream;
  manifest records the choice and the drop.
- h264 + ac3 only -> fails with `unsupported_audio_codec`.
- hevc + aac -> fails with `unsupported_video_codec`.
All existing tests stay green, including -race and the pipeline
kill/restart test. go vet clean.

## Constraints

- No changes to the control contract, the command/event schemas, or the
  NZBGet backend path.
- CGO-free build; both dist binaries still build.
- The hls-copy profile itself is unchanged: stream copy, 6-second CMAF
  segments, same playlist shape. Only acceptance, selection, sidecars
  and the manifest change.
- Update README.md (supported-input section) and PLAN.md to describe
  the new envelope accurately.

## Re-trial

After the fix, the same two NZBs re-run on the trial box under fresh
acquisition IDs (the dedup guard refuses a same-fingerprint re-assign
under one acquisition). Both must reach publication into the lab bucket.
The decoded sources from the failed runs still sit in the box's scratch
if a local fixture is easier.
