package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

func probeJSON(ctx context.Context, args ...string) ([]byte, error) {
	cmd := tool(ctx, "ffprobe", append([]string{"-v", "error", "-show_streams", "-show_format", "-show_chapters", "-of", "json"}, args...)...)
	pipe, e := cmd.StdoutPipe()
	if e != nil || cmd.Start() != nil {
		return nil, processing
	}
	raw, e := io.ReadAll(io.LimitReader(pipe, 1<<20+1))
	pipe.Close()
	if cmd.Wait() != nil || e != nil || len(raw) > 1<<20 {
		return nil, processing
	}
	return raw, nil
}

// A media playlist signals codecs via the init segment referenced by EXT-X-MAP.
// Inspect the actual muxed tracks, preserving source indexes in the selection.
func probePackage(ctx context.Context, out string, plan *streamPlan) (rec, error) {
	raw, e := probeJSON(ctx, "-protocol_whitelist", "file", out+"/playlist.m3u8")
	if e != nil {
		return nil, errors.New("package_probe_failed")
	}
	var root rec
	if json.Unmarshal(raw, &root) != nil {
		return nil, processingAt("package.playlist_probe_json")
	}
	streams := asArr(root["streams"])
	if len(streams) != len(plan.Kept) {
		return nil, errors.New("package_stream_mismatch")
	}
	// Master playlists list audio renditions before video, so match video and
	// audio streams independently while preserving order within each role.
	var videos, audios []rec
	for _, item := range streams {
		s := asRec(item)
		switch s["codec_type"] {
		case "video":
			videos = append(videos, s)
		case "audio":
			audios = append(audios, s)
		}
	}
	if len(videos) != 1 || len(audios) != len(plan.Kept)-1 {
		return nil, errors.New("package_stream_mismatch")
	}
	if videos[0]["codec_name"] != plan.Kept[0].Codec {
		return nil, errors.New("package_codec_mismatch")
	}
	plan.Kept[0].Tag, _ = asStr(videos[0]["codec_tag_string"])
	if plan.Kept[0].Tag != videoTags[plan.Kept[0].Codec] {
		return nil, errors.New("package_video_tag_mismatch")
	}
	for i, s := range audios {
		kept := &plan.Kept[i+1]
		if s["codec_name"] != kept.Codec {
			return nil, errors.New("package_codec_mismatch")
		}
		kept.Tag, _ = asStr(s["codec_tag_string"])
	}
	return normaliseProbe(root, nil), nil
}

// Retain only a bounded prefix for classification. Never export FFmpeg stderr
// (which can contain scratch names or a virtual reader's secret URL).
type muxDiagnostic []byte

func (d *muxDiagnostic) Write(b []byte) (int, error) {
	*d = append(*d, b[:min(len(b), 8192-len(*d))]...)
	return len(b), nil
}
func (d muxDiagnostic) failure(plan streamPlan) error {
	msg := strings.ToLower(string(d))
	if strings.Contains(msg, "not currently supported in container") || strings.Contains(msg, "could not find tag for codec") || strings.Contains(msg, "in mp4 support is experimental") {
		for _, t := range plan.Kept {
			if strings.Contains(msg, "codec "+t.Codec+" ") || strings.Contains(msg, t.Codec+" in mp4") {
				return &codecFailure{role: t.Role, found: []string{cmp.Or(t.SourceCodec, t.Codec)}}
			}
		}
		return errors.New("unsupported_fmp4_codec")
	}
	return processing
}

func (d muxDiagnostic) site() string {
	msg := strings.ToLower(string(d))
	switch {
	case strings.Contains(msg, "no space left on device"):
		return "mux.disk_full"
	case strings.Contains(msg, "non-monoton") || strings.Contains(msg, "invalid dts"):
		return "mux.timestamps"
	case strings.Contains(msg, "invalid data found") || strings.Contains(msg, "corrupt input packet"):
		return "mux.invalid_input"
	case strings.Contains(msg, "subtitle"):
		return "mux.subtitles"
	case strings.Contains(msg, "error writing"):
		return "mux.write"
	default:
		return "mux.ffmpeg"
	}
}
