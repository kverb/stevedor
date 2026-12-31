package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func makeMedia(t *testing.T, video, audio, subs string, coverFirst, cover, dual bool) {
	t.Helper()
	args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x96:rate=12:duration=2", "-f", "lavfi", "-i", "sine=frequency=440:duration=2"}
	if cover {
		args = append(args, "-f", "lavfi", "-i", "color=red:size=32x32:rate=1:duration=1")
	}
	if subs != "" {
		if e := os.WriteFile("in.srt", []byte("1\n00:00:00,100 --> 00:00:01,800\nHello\n\n"), 0600); e != nil {
			t.Fatal(e)
		}
		args = append(args, "-i", "in.srt")
	}
	if dual {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=880:duration=2:sample_rate=48000")
	}
	if coverFirst {
		args = append(args, "-map", "2:0")
	}
	args = append(args, "-map", "0:0", "-map", "1:0", "-c:v", video, "-threads", "1", "-c:a", audio)
	if audio == "truehd" || audio == "dca" {
		args = append(args, "-ar", "48000", "-ac", "2", "-strict", "-2")
	}
	if audio == "flac" || audio == "ac3" {
		args = append(args, "-ac", "6")
	}
	if video == "libaom-av1" {
		args = append(args, "-cpu-used", "8", "-strict", "-2")
	}
	if video == "libx265" {
		args = append(args, "-x265-params", "pools=none:frame-threads=1:log-level=error")
	}
	if dual {
		args = append(args, "-map", "2:0", "-disposition:a:0", "0", "-disposition:a:1", "default")
	}
	if subs != "" {
		input := "2:0"
		if cover {
			input = "3:0"
		}
		args = append(args, "-map", input, "-c:s", subs, "-metadata:s:s:0", "language=eng")
		if subs == "subrip" {
			args = append(args, "-map", input)
		}
	}
	if cover {
		if coverFirst {
			args = append(args, "-c:v:0", "png")
		} else {
			args = append(args, "-map", "2:0", "-c:v:1", "png")
		}
	}
	if out, e := exec.Command("ffmpeg", append(args, "sample.mkv")...).CombinedOutput(); e != nil {
		t.Fatalf("%v: %s", e, out)
	}
}

func TestUnsupportedPackageInput(t *testing.T) {
	src := t.TempDir() + "/unknown.mp4"
	if err := os.WriteFile(src, []byte("RIFFxxxxAVI "), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src+".rar", archive("unknown.mp4", []byte("RIFFxxxxAVI "), 0), 0600); err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{src, src + ".rar"} {
		if err := (job{}).packageFile(t.Context(), src, t.TempDir()); !errors.Is(err, unsupported) {
			t.Fatalf("%s: expected unsupported_format, got %v", src, err)
		}
	}
}

func TestPackaging(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, e := exec.LookPath(bin); e != nil {
			t.Skip(bin + " required")
		}
	}
	for _, tc := range []struct {
		name, video, audio, subs string
		first, cover, dual       bool
		v, a                     int
		failure                  string
	}{
		{"ass", "libx264", "aac", "ass", false, false, false, 0, 1, ""},
		{"subrip-cover", "libx264", "aac", "subrip", false, true, false, 0, 1, ""},
		{"cover-first", "libx264", "aac", "", true, true, false, 1, 2, ""},
		{"default-audio", "libx264", "aac", "", false, false, true, 0, 2, ""},
		{"ac3", "libx264", "ac3", "", false, false, false, 0, 1, ""},
		{"flac", "libx264", "flac", "", false, false, false, 0, 1, ""},
		{"hevc", "libx265", "aac", "", false, false, false, 0, 1, ""},
		{"hevc-mp4", "libx265", "aac", "", false, false, false, 0, 1, ""},
		{"rar-hevc-mp4", "libx265", "aac", "", false, false, false, 0, 1, ""},
		{"rar-hevc-mkv", "libx265", "aac", "", false, false, false, 0, 1, ""},
		{"hevc-eac3", "libx265", "eac3", "", false, false, false, 0, 1, ""},
		{"av1-aac", "libaom-av1", "aac", "", false, false, false, 0, 1, ""},
		{"hevc-truehd", "libx265", "truehd", "", false, false, false, 0, 1, ""},
		{"hevc-dts", "libx265", "dca", "", false, false, false, 0, 1, ""},
		{"hevc-ass-cover", "libx265", "aac", "ass", false, true, false, 0, 1, ""},
		{"vp9-opus", "libvpx-vp9", "libopus", "", false, false, false, 0, 1, "unsupported_video_codec"},
		{"h264-opus", "libx264", "libopus", "", false, false, false, 0, 1, "unsupported_audio_codec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture(t)
			t.Setenv("S3_ENDPOINT", "")
			makeMedia(t, tc.video, tc.audio, tc.subs, tc.first, tc.cover, tc.dual)
			src := "sample.mkv"
			if strings.HasSuffix(tc.name, "-mp4") {
				src = "sample.mp4"
				if out, err := exec.Command("ffmpeg", "-v", "error", "-i", "sample.mkv", "-c", "copy", "-tag:v", "hev1", src).CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			}
			c := assign()
			c.Alternatives = []candidate{{Attempt: "other", NZB: strings.ReplaceAll(nzb, "host", "different"), Eligible: true}}
			accept(t, c)
			// Simulate a restart with the two verified ranges already on disk.
			data, e := os.ReadFile(src)
			if e != nil {
				t.Fatal(e)
			}
			// The extensionless source cannot trigger media's .rar extraction retry.
			if strings.HasPrefix(tc.name, "rar-") {
				data = archive(src, data, 0)
			}
			if e = os.MkdirAll("scratch/1", 0700); e != nil {
				t.Fatal(e)
			}
			f, e := os.Create("scratch/1/source")
			if e != nil {
				t.Fatal(e)
			}
			start := 0
			for i, end := range []int{len(data) / 2, len(data)} {
				if e = (job{id: 1}).save(f, i+1, part{start: int64(start), total: int64(len(data)), whole: -1, data: data[start:end]}); e != nil {
					f.Close()
					t.Fatal(e)
				}
				start = end
			}
			if e = f.Close(); e != nil {
				t.Fatal(e)
			}
			e = next()
			if tc.failure != "" {
				if e == nil || e.Error() != tc.failure {
					t.Fatalf("expected %s, got %v", tc.failure, e)
				}
				var detail, next, reason string
				e = db.QueryRow("SELECT reason FROM events WHERE kind='codec_detail'").Scan(&detail)
				codec := "opus"
				if tc.video == "libvpx-vp9" {
					codec = "vp9"
				}
				if e != nil || !strings.Contains(detail, codec) {
					t.Fatal(detail, e)
				}
				if e = db.QueryRow("SELECT attempt FROM jobs WHERE state='queued'").Scan(&next); e != nil || next != "other" {
					t.Fatal(next, e)
				}
				if e = db.QueryRow("SELECT reason FROM jobs WHERE id=1").Scan(&reason); e != nil || reason != tc.failure {
					t.Fatal(reason, e)
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			var raw string
			if e = db.QueryRow("SELECT manifest FROM library WHERE job=1").Scan(&raw); e != nil {
				t.Fatal(e)
			}
			var m output
			if e = json.Unmarshal([]byte(raw), &m); e != nil {
				t.Fatal(e)
			}
			p := m.Streams
			if len(p.Kept) != 2 || p.Kept[0].Index != tc.v || p.Kept[1].Index != tc.a {
				t.Fatal(p)
			}
			if tc.cover && (len(p.Dropped) != 1 || p.Dropped[0].Reason != "cover_art" || p.Dropped[0].Codec != "png") {
				t.Fatal(p)
			}
			if tc.dual && (len(p.Dropped) != 1 || p.Dropped[0].Index != 1 || p.Dropped[0].Reason != "additional_audio") {
				t.Fatal(p)
			}
			n := map[string]int{"ass": 1, "subrip": 2}[tc.subs]
			if len(p.Sidecars) != n {
				t.Fatal(p)
			}
			for i, sub := range p.Sidecars {
				want := "sub-eng-2.vtt"
				if i == 1 {
					want = "sub-3.vtt"
				}
				if sub.Name != want || sub.Index != 2+i || sub.Codec != tc.subs || m.Files[i].Name != want {
					t.Fatal(p)
				}
				b, e := os.ReadFile("objects/" + m.Prefix + want)
				if e != nil || !strings.HasPrefix(string(b), "WEBVTT") || !strings.Contains(string(b), "Hello") || sha256Hex(b) != m.Files[i].SHA256 {
					t.Fatal(string(b), e)
				}
			}
			video := map[string]string{"libx264": "h264", "libx265": "hevc", "libaom-av1": "av1"}[tc.video]
			audio := tc.audio
			if audio == "dca" {
				audio = "dts"
			}
			if audio == "flac" {
				audio = "aac"
				if p.Kept[1].SourceCodec != "flac" {
					t.Fatal(p)
				}
				for _, name := range []string{"playlist.m3u8", "init.mp4", "seg00000.m4s"} {
					if info, err := os.Stat("objects/" + m.Prefix + name); err != nil || info.Size() == 0 {
						t.Fatalf("missing or empty %s: %v", name, err)
					}
				}
			}
			if audio == "ac3" {
				audio = "eac3"
				if p.Kept[1].SourceCodec != "ac3" {
					t.Fatal(p)
				}
			}
			tag := map[string]string{"h264": "avc1", "hevc": "hvc1", "av1": "av01"}[video]
			if p.Kept[0].Codec != video || p.Kept[0].Tag != tag || p.Kept[1].Codec != audio {
				t.Fatal(p)
			}
			var pkg struct {
				Streams []struct {
					Tag string `json:"codec_tag_string"`
				}
				Format    struct{ Filename string }
				Selection streamPlan `json:"stream_selection"`
				Probe     json.RawMessage
			}
			metadata, e := os.ReadFile("objects/" + m.Prefix + "package.json")
			if e != nil || json.Unmarshal(metadata, &pkg) != nil || !reflect.DeepEqual(pkg.Selection, p) || !reflect.DeepEqual(pkg.Probe, m.Probe) {
				t.Fatalf("package and publication disagree: %v", e)
			}
			if want := strings.Replace(src, "sample", "source", 1); pkg.Format.Filename != want {
				t.Fatalf("expected %s, got %s", want, pkg.Format.Filename)
			}
			if src == "sample.mp4" && (len(pkg.Streams) != 2 || pkg.Streams[0].Tag != "hev1") {
				t.Fatalf("expected hev1 input, got %+v", pkg.Streams)
			}
			var normal struct {
				Streams []struct {
					Kind, Codec string
					Layout      string `json:"channel_layout"`
				}
			}
			if json.Unmarshal(m.Probe, &normal) != nil || len(normal.Streams) != 2 || normal.Streams[0].Kind != "video" || normal.Streams[0].Codec != video || normal.Streams[1].Kind != "audio" || normal.Streams[1].Codec != audio {
				t.Fatalf("wrong probe: %s", m.Probe)
			}
			if tc.audio == "flac" && normal.Streams[1].Layout != "5.1" {
				t.Fatalf("expected 5.1 AAC, got %s", m.Probe)
			}
			if tc.audio == "ac3" && normal.Streams[1].Layout != "5.1" && normal.Streams[1].Layout != "5.1(side)" {
				t.Fatalf("expected 5.1 E-AC3, got %s", m.Probe)
			}
			out, e := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,codec_tag_string,sample_rate", "-of", "json", "objects/"+m.Prefix+"playlist.m3u8").CombinedOutput()
			var got struct {
				Streams []struct {
					Codec string `json:"codec_name"`
					Tag   string `json:"codec_tag_string"`
					Rate  string `json:"sample_rate"`
				}
			}
			if e != nil || json.Unmarshal(out, &got) != nil || len(got.Streams) != 2 || got.Streams[0].Codec != video || got.Streams[0].Tag != tag || got.Streams[1].Codec != audio || (tc.dual && got.Streams[1].Rate != "48000") {
				t.Fatal(string(out), e)
			}
		})
	}
}
func TestStreamSelection(t *testing.T) {
	var streams []sourceStream
	if e := json.Unmarshal([]byte(`[{"index":0,"codec_type":"video","codec_name":"h264","disposition":{"attached_pic":1}},{"index":3,"codec_type":"audio","codec_name":"aac"},{"index":4,"codec_type":"audio","codec_name":"aac"},{"index":7,"codec_type":"video","codec_name":"h264"},{"index":8,"codec_type":"subtitle","codec_name":"dvd_subtitle"},{"index":9,"codec_type":"subtitle","codec_name":"hdmv_pgs_subtitle"},{"index":10,"codec_type":"subtitle","codec_name":"mov_text","tags":{"language":"../../bad"}},{"index":11,"codec_type":"subtitle","codec_name":"webvtt"}]`), &streams); e != nil {
		t.Fatal(e)
	}
	p, e := selectStreams(streams)
	if e != nil || p.Kept[0].Index != 7 || p.Kept[1].Index != 3 || len(p.Dropped) != 4 || p.Dropped[0].Reason != "cover_art" || p.Dropped[2].Reason != "image_subtitle" || p.Dropped[3].Reason != "image_subtitle" || len(p.Sidecars) != 2 || p.Sidecars[0].Name != "sub-10.vtt" {
		t.Fatal(p, e)
	}
}

func TestMixedCodecSelection(t *testing.T) {
	streams := []sourceStream{
		{Index: 0, Type: "video", Codec: "vp9"},
		{Index: 1, Type: "video", Codec: "av1"},
		{Index: 2, Type: "video", Codec: "hevc"},
		{Index: 3, Type: "audio", Codec: "opus"},
		{Index: 4, Type: "audio", Codec: "dts"},
		{Index: 5, Type: "audio", Codec: "aac"},
		{Index: 6, Type: "audio", Codec: "eac3"},
	}
	streams[3].Disposition.Default = 1
	for _, want := range []int{4, 6} {
		if want == 6 {
			streams[6].Disposition.Default = 1
		}
		plan, e := selectStreams(streams)
		if e != nil || plan.Kept[0].Index != 1 || plan.Kept[1].Index != want || len(plan.Dropped) != 5 {
			t.Fatal(plan, e)
		}
	}
}

func TestFLACSelection(t *testing.T) {
	video := sourceStream{Index: 0, Type: "video", Codec: "h264"}
	flac := sourceStream{Index: 1, Type: "audio", Codec: "flac"}
	flac.Disposition.Default = 1
	aac := sourceStream{Index: 2, Type: "audio", Codec: "aac"}
	plan, err := selectStreams([]sourceStream{video, flac})
	if err != nil || plan.Kept[1] != (track{Index: 1, Role: "audio", Codec: "aac", SourceCodec: "flac"}) {
		t.Fatal(plan, err)
	}
	for _, streams := range [][]sourceStream{{video, flac, aac}, {video, aac, flac}} {
		plan, err := selectStreams(streams)
		if err != nil || plan.Kept[1] != (track{Index: 2, Role: "audio", Codec: "aac"}) {
			t.Fatal(plan, err)
		}
	}
}

func TestAC3Selection(t *testing.T) {
	video := sourceStream{Index: 0, Type: "video", Codec: "h264"}
	ac3 := sourceStream{Index: 1, Type: "audio", Codec: "ac3"}
	ac3.Disposition.Default = 1
	plan, err := selectStreams([]sourceStream{video, ac3})
	if err != nil || plan.Kept[1] != (track{Index: 1, Role: "audio", Codec: "eac3", SourceCodec: "ac3"}) {
		t.Fatal(plan, err)
	}
	// E-AC3 and AAC sources are stream-copied unchanged.
	for _, codec := range []string{"eac3", "aac"} {
		s := sourceStream{Index: 1, Type: "audio", Codec: codec}
		s.Disposition.Default = 1
		plan, err := selectStreams([]sourceStream{video, s})
		if err != nil || plan.Kept[1] != (track{Index: 1, Role: "audio", Codec: codec}) {
			t.Fatalf("%s: got %+v, %v", codec, plan.Kept[1], err)
		}
	}
}

func TestUnsupportedAudioSelection(t *testing.T) {
	for _, codec := range []string{"opus", "mp3", "pcm_s16le"} {
		_, err := selectStreams([]sourceStream{
			{Index: 0, Type: "video", Codec: "h264"},
			{Index: 1, Type: "audio", Codec: codec},
		})
		var failure *codecFailure
		if !errors.As(err, &failure) || err.Error() != "unsupported_audio_codec" || !reflect.DeepEqual(failure.found, []string{codec}) {
			t.Fatalf("%s: unexpected failure %+v", codec, err)
		}
	}
}

func TestMuxDiagnostic(t *testing.T) {
	plan := streamPlan{Kept: []track{{Role: "video", Codec: "hevc"}, {Role: "audio", Codec: "truehd"}}}
	for _, text := range []string{"Could not find tag for codec truehd in stream #1, codec not currently supported in container", "truehd in MP4 support is experimental, add '-strict -2' if you want to use it."} {
		d := muxDiagnostic(text)
		e, ok := d.failure(plan).(*codecFailure)
		if !ok || e.Error() != "unsupported_audio_codec" || !reflect.DeepEqual(e.found, []string{"truehd"}) {
			t.Fatal(e)
		}
	}
	if muxDiagnostic("No space left on device").failure(plan) != processing {
		t.Fatal("misclassified processing error")
	}
	plan.Kept[1] = track{Role: "audio", Codec: "aac", SourceCodec: "flac"}
	err := muxDiagnostic("Could not find tag for codec aac in stream #1").failure(plan)
	failure, ok := err.(*codecFailure)
	if !ok || !reflect.DeepEqual(failure.found, []string{"flac"}) {
		t.Fatalf("expected FLAC source in codec detail, got %+v", err)
	}
}

func TestOriginalAudio(t *testing.T) {
	var s []sourceStream
	if err := json.Unmarshal([]byte(`[
 {"index":0,"codec_type":"video","codec_name":"hevc"},
 {"index":1,"codec_type":"audio","codec_name":"aac","tags":{"language":"ita"},"disposition":{"default":1}},
 {"index":2,"codec_type":"audio","codec_name":"aac","tags":{"language":"eng"}},
 {"index":3,"codec_type":"audio","codec_name":"flac","tags":{"language":"jpn"}}
 ]`), &s); err != nil {
		t.Fatal(err)
	}
	pick := func(lang string, want int) {
		t.Helper()
		p, e := selectForLanguage(s, lang)
		if e != nil || p.Kept[1].Index != want {
			t.Fatal(lang, want, p, e)
		}
	}
	pick("en", 2)
	pick("it", 1)
	pick("ja-JP", 3)
	pick("", 1)
	pick("und", 1)
	s[2].Tags.Title = "English Audio Description"
	pick("en", 1)
	s[2].Tags.Title = "Director Commentary"
	pick("en", 1)
	s[2].Tags.Title = ""
	s[2].Disposition.VisualImpaired = 1
	pick("en", 1)
	s[2].Disposition.VisualImpaired = 0
	s[3].Disposition.Original = 1
	pick("", 3)
	pick("en", 2)
}

func TestLanguagePackaging(t *testing.T) {
	fixture(t)
	makeMedia(t, "libx264", "aac", "", false, false, true)
	// The default Italian track uses 48 kHz, English uses 44.1 kHz.
	out, err := exec.Command("ffmpeg", "-v", "error", "-i", "sample.mkv", "-map", "0", "-c", "copy", "-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=ita", "dual.mkv").CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	if err = (job{originalLanguage: "en"}).packageFile(t.Context(), "dual.mkv", "built"); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command("ffprobe", "-v", "error", "-select_streams", "a", "-show_entries", "stream=sample_rate", "-of", "csv=p=0", "built/playlist.m3u8").Output()
	if err != nil || !bytes.Contains(out, []byte("44100")) || bytes.Contains(out, []byte("48000")) {
		t.Fatal(err, string(out))
	}
}
