package main

// Normalisation shared with rutter-transcode-agent/probe.go, matching
// Rutter src/probe/normalise.ts. Input here is the packaged playlist.
import (
	"regexp"
	"strconv"
	"strings"
)

type rec = map[string]any

func asRec(v any) rec {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func asArr(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}

func asStr(v any) (string, bool) {
	if s, ok := v.(string); ok && len(s) > 0 {
		return s, true
	}
	return "", false
}

func asNum(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case string:
		if strings.TrimSpace(n) != "" {
			if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

func numOrNil(v any) any {
	if f, ok := asNum(v); ok {
		return f
	}
	return nil
}

var (
	reNV     = regexp.MustCompile(`^nv(12|21|16|24|42)$`)
	reP0     = regexp.MustCompile(`^p0?(10|12|16)(le|be)?$`)
	reSuffix = regexp.MustCompile(`(10|12|14|16)(le|be)?$`)
	re8bit   = regexp.MustCompile(`^(yuv|nv12|nv21|gray|rgb|bgr|pal8|monow|monob)`)
)

// deriveBitDepth mirrors the TS rules exactly.
func deriveBitDepth(stream rec) any {
	if bits, ok := asNum(stream["bits_per_raw_sample"]); ok && bits > 0 {
		return float64(int64(bits + 0.5))
	}
	pix, ok := asStr(stream["pix_fmt"])
	if !ok {
		return nil
	}
	if reNV.MatchString(pix) {
		return float64(8)
	}
	if m := reP0.FindStringSubmatch(pix); m != nil {
		n, _ := strconv.Atoi(m[1])
		return float64(n)
	}
	if m := reSuffix.FindStringSubmatch(pix); m != nil {
		n, _ := strconv.Atoi(m[1])
		return float64(n)
	}
	if re8bit.MatchString(pix) {
		return float64(8)
	}
	return nil
}

type sideData struct {
	typ  string
	data rec
}

func sideDataTypes(recs []any) []sideData {
	var out []sideData
	for _, raw := range recs {
		sd := asRec(raw)
		if sd == nil {
			continue
		}
		if t, ok := asStr(sd["side_data_type"]); ok {
			out = append(out, sideData{typ: t, data: sd})
		}
	}
	return out
}

func streamSideData(stream rec) []sideData {
	return sideDataTypes(asArr(stream["side_data_list"]))
}

func frameSideDataForStream(frames []any, streamIndex float64) []sideData {
	var out []sideData
	for _, raw := range frames {
		frame := asRec(raw)
		if frame == nil {
			continue
		}
		if idx, ok := asNum(frame["stream_index"]); ok && idx != streamIndex {
			continue
		}
		out = append(out, sideDataTypes(asArr(frame["side_data_list"]))...)
	}
	return out
}

var reDVTag = regexp.MustCompile(`^dv(he|h1|av|va)`)

// hdrVerdict returns (format, dvProfileOrNil).
func hdrVerdict(stream rec, frames []any) (string, any) {
	index, _ := asNum(stream["index"])
	if _, ok := stream["index"]; !ok {
		index = -1
	}
	side := append(streamSideData(stream), frameSideDataForStream(frames, index)...)
	var types []string
	for _, s := range side {
		types = append(types, strings.ToLower(s.typ))
	}
	var dvProfile any
	isDv := false
	for _, s := range side {
		t := strings.ToLower(s.typ)
		if strings.Contains(t, "dovi configuration") || strings.Contains(t, "dolby vision") {
			isDv = true
			if dvProfile == nil {
				dvProfile = numOrNil(s.data["dv_profile"])
			}
		}
	}
	tag, _ := asStr(stream["codec_tag_string"])
	if reDVTag.MatchString(strings.ToLower(tag)) {
		isDv = true
	}
	if isDv {
		return "Dolby Vision", dvProfile
	}
	isHdr10Plus := false
	for _, t := range types {
		if strings.Contains(t, "hdr10+") || strings.Contains(t, "2094") || strings.Contains(t, "dynamic metadata") {
			isHdr10Plus = true
		}
	}
	transfer, _ := asStr(stream["color_transfer"])
	if isHdr10Plus {
		return "HDR10+", nil
	}
	if transfer == "smpte2084" {
		return "HDR10", nil
	}
	if transfer == "arib-std-b67" {
		return "HLG", nil
	}
	return "none", nil
}

func normaliseStream(rawStream any, frames []any) rec {
	stream := asRec(rawStream)
	if stream == nil {
		return nil
	}
	kindRaw, _ := asStr(stream["codec_type"])
	if kindRaw != "video" && kindRaw != "audio" && kindRaw != "subtitle" {
		return nil
	}
	kind := kindRaw
	tags := asRec(stream["tags"])
	disposition := asRec(stream["disposition"])
	flag := func(k string) bool {
		if disposition == nil {
			return false
		}
		n, ok := asNum(disposition[k])
		return ok && n == 1
	}
	video := kind == "video"
	var idx any = float64(-1)
	if n, ok := asNum(stream["index"]); ok {
		idx = n
	}
	get := func(m rec, k string) any {
		if m == nil {
			return nil
		}
		if s, ok := asStr(m[k]); ok {
			return s
		}
		return nil
	}
	out := rec{
		"index":     idx,
		"kind":      kind,
		"codec":     get(stream, "codec_name"),
		"profile":   get(stream, "profile"),
		"width":     nil,
		"height":    nil,
		"pix_fmt":   nil,
		"bit_depth": nil,
		"color": rec{
			"space": nil, "transfer": nil, "primaries": nil, "range": nil,
		},
		"hdr":            rec{"format": "none", "dolby_vision_profile": nil},
		"r_frame_rate":   nil,
		"channels":       nil,
		"channel_layout": nil,
		"language":       nil,
		"disposition":    rec{"default": flag("default"), "forced": flag("forced")},
	}
	if video {
		out["width"] = numOrNil(stream["width"])
		out["height"] = numOrNil(stream["height"])
		out["pix_fmt"] = get(stream, "pix_fmt")
		out["bit_depth"] = deriveBitDepth(stream)
		out["color"] = rec{
			"space":     get(stream, "color_space"),
			"transfer":  get(stream, "color_transfer"),
			"primaries": get(stream, "color_primaries"),
			"range":     get(stream, "color_range"),
		}
		format, dvp := hdrVerdict(stream, frames)
		out["hdr"] = rec{"format": format, "dolby_vision_profile": dvp}
		out["r_frame_rate"] = get(stream, "r_frame_rate")
	}
	if kind == "audio" {
		out["channels"] = numOrNil(stream["channels"])
		out["channel_layout"] = get(stream, "channel_layout")
	}
	if tags != nil {
		out["language"] = get(tags, "language")
	}
	return out
}

// normaliseProbe mirrors normaliseProbe(raw, frameRaw).
func normaliseProbe(raw any, frameRaw any) rec {
	root := asRec(raw)
	if root == nil {
		root = rec{}
	}
	format := asRec(root["format"])
	if format == nil {
		format = rec{}
	}
	frames := append(asArr(root["frames"]), asArr(asRec(frameRaw)["frames"])...)
	var streams []any
	for _, s := range asArr(root["streams"]) {
		if ns := normaliseStream(s, frames); ns != nil {
			streams = append(streams, ns)
		}
	}
	if streams == nil {
		streams = []any{}
	}
	return rec{
		"container":    getStr(format, "format_name"),
		"duration_sec": numOrNil(format["duration"]),
		"bit_rate":     numOrNil(format["bit_rate"]),
		"size_bytes":   numOrNil(format["size"]),
		"streams":      streams,
	}
}

func getStr(m rec, k string) any {
	if s, ok := asStr(m[k]); ok {
		return s
	}
	return nil
}
