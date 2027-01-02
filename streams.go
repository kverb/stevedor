package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/language"
)

type sourceStream struct {
	Transfer   string `json:"color_transfer"`
	Primaries  string `json:"color_primaries"`
	Pixel      string `json:"pix_fmt"`
	Interlaced string `json:"field_order"`
	SideData   []struct {
		Type string `json:"side_data_type"`
	} `json:"side_data_list"`
	Index       int    `json:"index"`
	Type        string `json:"codec_type"`
	Codec       string `json:"codec_name"`
	Height      int    `json:"height"`
	Channels    int    `json:"channels"`
	Disposition struct {
		Default        int `json:"default"`
		Attached       int `json:"attached_pic"`
		Original       int `json:"original"`
		Comment        int `json:"comment"`
		VisualImpaired int `json:"visual_impaired"`
		Descriptions   int `json:"descriptions"`
	}
	Duration string `json:"duration"`
	Tags     struct{ Language, Duration, Title string }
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
	Comment     bool   `json:"comment,omitempty"`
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
	return selectForLanguage(streams, "")
}

var alternateAudio = regexp.MustCompile(`(?i)\b(commentary|audio[ ._-]*description|descriptive[ ._-]*audio)\b`)

func audioLanguage(tag string) string {
	if len(tag) > 63 {
		return ""
	}
	lang, err := language.Parse(strings.TrimSpace(tag))
	if err != nil {
		return ""
	}
	base, _, _ := lang.Raw()
	if base.String() == "und" {
		return ""
	}
	return base.String()
}

func (s sourceStream) alternateAudio() bool {
	d := s.Disposition
	return d.Comment != 0 || d.VisualImpaired != 0 || d.Descriptions != 0 || alternateAudio.MatchString(s.Tags.Title)
}

// Prefer an ordinary soundtrack, then title language, original disposition,
// copyable codec and finally the default flag. Preserve order on ties.
func betterAudio(a, b sourceStream, original string) bool {
	if a.alternateAudio() != b.alternateAudio() {
		return !a.alternateAudio()
	}
	if original != "" {
		matchesA, matchesB := audioLanguage(a.Tags.Language) == original, audioLanguage(b.Tags.Language) == original
		if matchesA != matchesB {
			return matchesA
		}
	}
	if a.Disposition.Original != b.Disposition.Original {
		return a.Disposition.Original != 0
	}
	if (a.Codec == "flac") != (b.Codec == "flac") {
		return a.Codec != "flac"
	}
	return a.Disposition.Default != 0 && b.Disposition.Default == 0
}

func selectForLanguage(streams []sourceStream, original string) (streamPlan, error) {
	original = audioLanguage(original)
	plan := streamPlan{[]track{}, []track{}, []track{}}
	for _, role := range []string{"video", "audio"} {
		chosen := -1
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
			if role == "audio" && (s.Codec == "flac" || slices.Contains(copyAudioCodecs, s.Codec)) && (chosen < 0 || betterAudio(s, streams[chosen], original)) {
				chosen = i
			}
		}
		if chosen < 0 {
			return plan, &codecFailure{role, found}
		}
		s := streams[chosen]
		t := track{Index: s.Index, Codec: s.Codec, Role: role}
		if role == "audio" {
			t.Language = audioLanguage(s.Tags.Language)
			if s.Codec == "flac" {
				t.SourceCodec = "flac"
				t.Codec = "aac"
			}
		}
		plan.Kept = append(plan.Kept, t)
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
