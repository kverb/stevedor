package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

type sourceStream struct {
	Index       int    `json:"index"`
	Type        string `json:"codec_type"`
	Codec       string `json:"codec_name"`
	Disposition struct {
		Default  int `json:"default"`
		Attached int `json:"attached_pic"`
	}
	Duration string `json:"duration"`
	Tags     struct{ Language, Duration string }
}

var videoTags = map[string]string{"h264": "avc1", "hevc": "hvc1", "av1": "av01"}
var copyAudioCodecs = []string{"aac", "ac3", "eac3", "dts", "truehd"}

type track struct {
	Tag         string `json:"tag,omitempty"`
	Index       int    `json:"index"`
	Codec       string `json:"codec"`
	SourceCodec string `json:"source_codec,omitempty"` // Set only when transcoding.
	Role        string `json:"role,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Language    string `json:"language,omitempty"`
	Name        string `json:"name,omitempty"`
}

func (t track) mapping() string { return fmt.Sprintf("0:%d", t.Index) }

type streamPlan struct {
	Kept     []track `json:"kept"`
	Sidecars []track `json:"sidecars"`
	Dropped  []track `json:"dropped"`
}

type codecFailure struct {
	role  string
	found []string
}

func (e *codecFailure) Error() string { return "unsupported_" + e.role + "_codec" }

func (s sourceStream) cover() bool {
	return s.Disposition.Attached != 0 || s.Codec == "png" || s.Codec == "mjpeg"
}

var languageTag = regexp.MustCompile(`^[a-z]{2,8}(-[a-z0-9]{1,8})*$`)

func sidecarName(lang string, index int) string {
	if lang == "und" || len(lang) > 63 || !languageTag.MatchString(lang) {
		return fmt.Sprintf("sub-%d.vtt", index)
	}
	return fmt.Sprintf("sub-%s-%d.vtt", lang, index)
}

func selectStreams(streams []sourceStream) (streamPlan, error) {
	plan := streamPlan{[]track{}, []track{}, []track{}}
	for _, role := range []string{"video", "audio"} {
		chosen, flac := -1, -1
		found := []string{}
		for i, s := range streams {
			if s.Type != role {
				continue
			}
			found = append(found, s.Codec)
			if role == "video" && videoTags[s.Codec] != "" && !s.cover() {
				chosen = i
				break
			}
			// Even a default FLAC track is a fallback to any copyable audio.
			if role == "audio" && s.Codec == "flac" {
				if flac < 0 || (s.Disposition.Default != 0 && streams[flac].Disposition.Default == 0) {
					flac = i
				}
			}
			if role == "audio" && slices.Contains(copyAudioCodecs, s.Codec) {
				if chosen < 0 {
					chosen = i
				}
				if s.Disposition.Default != 0 {
					chosen = i
					break
				}
			}
		}
		if chosen < 0 && flac >= 0 {
			plan.Kept = append(plan.Kept, track{Index: streams[flac].Index, Codec: "aac", SourceCodec: "flac", Role: role})
			continue
		}
		if chosen < 0 {
			return plan, &codecFailure{role, found}
		}
		s := streams[chosen]
		plan.Kept = append(plan.Kept, track{Index: s.Index, Codec: s.Codec, Role: role})
	}
	for _, s := range streams {
		if s.Index == plan.Kept[0].Index || s.Index == plan.Kept[1].Index {
			continue
		}
		t := track{Index: s.Index, Codec: s.Codec}
		switch s.Type {
		case "video":
			t.Reason = "additional_video"
			if s.cover() {
				t.Reason = "cover_art"
			}
		case "audio":
			t.Reason = "additional_audio"
		case "subtitle":
			switch s.Codec {
			case "subrip", "ass", "mov_text", "webvtt":
				t.Language = strings.ToLower(strings.TrimSpace(s.Tags.Language))
				if t.Language == "" {
					t.Language = "und"
				}
				t.Name = sidecarName(t.Language, t.Index)
				plan.Sidecars = append(plan.Sidecars, t)
				continue
			case "hdmv_pgs_subtitle", "dvd_subtitle":
				t.Reason = "image_subtitle"
			default:
				t.Reason = "unsupported_subtitle"
			}
		default:
			t.Reason = "unused_stream"
		}
		plan.Dropped = append(plan.Dropped, t)
	}
	return plan, nil
}
