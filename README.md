# Stevedor

Built as Rutter’s download agent, Stevedor is a self-contained NZB download client that fetches over NNTP/TLS, verifies and repairs with PAR2, and re-packages releases as HLS playlist and segments in object storage. I have no need for a general-purpose or NZB-oriented usenet article reader / downloader. I wanted a software that is purpose-built for my VOD stack, that I can customize to fit my needs, without resorting to kludgy post-processing scripts.

## From NZB to HLS

- **Download** over verified TLS, decode yEnc and check CRCs and byte coverage. Missing or corrupt articles leave zero-filled gaps for PAR2 to repair.
- **Verify and repair** a single source or damaged split RAR volumes against PAR2 metadata. Every incomplete file must match its whole-file PAR2 digest before extraction or packaging. Stevedor fetches extra recovery volumes only as needed, smallest first.
- **Reassemble raw Matroska splits** such as `film.mkv.001` through `film.mkv.028`. Require one contiguous sequence starting at 001, with equal piece sizes except for a possibly shorter final piece. Verify and repair using the PAR2 index, which can describe the pieces or the joined file. Each piece retains independent article checkpoints.
- **Extract** one regular media file from an unencrypted RAR or split 7-Zip archive, or process a directly posted MKV or MP4. For scrambled archive names the agent can use PAR2 file sizes and first-16-KiB checksums to identify a complete sequence. Missing or conflicting evidence stops the job.
- **Package** one video track (H.264, HEVC or AV1) and one audio track (AAC, AC-3, E-AC-3, DTS or TrueHD) by stream copy. FLAC can be converted to AAC. For multiple audio tracks, prefer ordinary soundtracks over marked commentary and descriptions, then match the original language supplied by Rutter. When it is unavailable, the source’s original and default flags help choose. CMAF HLS segments target six seconds. SubRip, ASS, mov_text and WebVTT subtitles become WebVTT sidecars.
- **Check and seal** the package. Stevedor probes the finished playlist with ffprobe, checks both codecs and the video sample tag, then uploads the package and verifies object sizes and SHA-256 metadata.

The Rutter agent polls for assignments, claims each attempt before starting work, reports stages with progress when measurable, and sends the sealed manifest in a final commit report. It retries delivery across restarts.

## Quick start

On Linux, install Go 1.25 or newer, CA certificates, FFmpeg and ffprobe. Use an FFmpeg build that supports your codecs in fragmented MP4, especially for TrueHD.

For a fresh systemd install, create the service account and install the [unit](stevedor.service) and [example configuration](agent.env.example).

```sh
go build -o stevedor .
sudo useradd --system --user-group --home-dir /var/lib/stevedor --no-create-home stevedor
sudo install -m 0755 stevedor /usr/local/bin/
sudo install -m 0644 stevedor.service /etc/systemd/system/
sudo install -d -m 0700 /etc/stevedor
sudo install -m 0600 agent.env.example /etc/stevedor/agent.env
sudoedit /etc/stevedor/agent.env
```

Set `NNTP_ADDR` (host and TLS port), `NNTP_USER` and `NNTP_PASS`. For remote Rutter jobs, set the HTTPS `RUTTER_URL`, `RUTTER_AGENT_TOKEN`, HTTPS `S3_ENDPOINT`, `S3_BUCKET`, `S3_KEY` and `S3_SECRET`. Leave the Rutter fields empty to disable polling. For standalone use, set `BACKEND=native` for local dispatch and leave `S3_ENDPOINT` empty to write to `./objects`.

Set `S3_UPLOAD_WORKERS` to tune parallel object uploads (default 8, maximum 16). Use 1 for sequential transfers. Every PUT is verified before recording a receipt. Resumed uploads check existing objects first. The playlist and package metadata follow all verified media.

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now stevedor
sudo journalctl -u stevedor -f
```

The unit keeps the queue and scratch files in `/var/lib/stevedor`. Run the CLI there as the service user. Use `stevedor snapshot` for the queue, `stevedor events` for diagnostics and `stevedor command` for JSON commands on stdin.

Set a separate `CONTROL_TOKEN` to enable the loopback API on `127.0.0.1:8765`. Send that value in the `X-Rutter-Agent-Token` header for `GET /snapshot` or `POST /command`.

## Related projects

- [Rutter](https://github.com/kverb/rutter) assigns downloads and publishes completed packages.
- [nntp-proxy](https://github.com/kverb/nntp-proxy) provides a shared NNTP gateway.
