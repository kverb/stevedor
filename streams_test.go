package main

import (
	"encoding/json"
	"os"
	"os/exec"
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
		{"ac3", "libx264", "ac3", "", false, false, false, 0, 1, "unsupported_audio_codec"},
		{"hevc", "libx265", "aac", "", false, false, false, 0, 1, "unsupported_video_codec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture(t)
			t.Setenv("S3_ENDPOINT", "")
			makeMedia(t, tc.video, tc.audio, tc.subs, tc.first, tc.cover, tc.dual)
			c := assign()
			c.Alternatives = []candidate{{Attempt: "other", NZB: strings.ReplaceAll(nzb, "host", "different"), Eligible: true}}
			accept(t, c)
			// Simulate a restart with the two verified ranges already on disk.
			data, e := os.ReadFile("sample.mkv")
			if e != nil {
				t.Fatal(e)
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
				codec := "ac3"
				if tc.video == "libx265" {
					codec = "hevc"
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
			out, e := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,sample_rate", "-of", "csv=p=0", "objects/"+m.Prefix+"playlist.m3u8").CombinedOutput()
			if e != nil || !strings.Contains(string(out), "h264") || !strings.Contains(string(out), "aac") || (tc.dual && !strings.Contains(string(out), "48000")) {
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
