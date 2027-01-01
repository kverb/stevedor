package main

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestAudioTail(t *testing.T) {
	for _, seconds := range []string{"32.5", "104.1"} {
		t.Run(seconds, func(t *testing.T) {
			fixture(t)
			accept(t, assign())
			cmd := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "color=black:size=128x72:rate=24:duration=24", "-f", "lavfi", "-i", "anullsrc=sample_rate=48000:duration="+seconds, "-c:v", "libx264", "-g", "144", "-c:a", "aac", "example.mkv")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
			j := job{id: 1}
			var declared sourceStream
			declared.Tags.Duration = "00:00:" + seconds
			if got := videoDuration(t.Context(), nil, "example.mkv", []sourceStream{declared, {Index: 1, Type: "audio"}}, 0, 32.5); seconds == "32.5" && got != 32.5 {
				t.Fatal("ignored stated length", got)
			}
			if err := j.packageFile(t.Context(), "example.mkv", "built"); err != nil {
				t.Fatal(err)
			}
			if err := j.seal("built"); err != nil {
				t.Fatal(err)
			}
			var meta struct {
				Video float64 `json:"video_duration"`
			}
			raw, err := os.ReadFile("built/package.json")
			if err != nil || json.Unmarshal(raw, &meta) != nil || math.Abs(meta.Video-24) > 0.1 {
				t.Fatal(err, meta)
			}
			// A truncated playlist must still fail, even when the audio runs long.
			raw, err = os.ReadFile("built/playlist.m3u8")
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile("built/playlist.m3u8", []byte(strings.Replace(string(raw), "#EXTINF:", "#EXTINF:1", 1)), 0600); err != nil {
				t.Fatal(err)
			}
			if err = j.seal("built"); err == nil {
				t.Fatal("accepted wrong duration")
			}
		})
	}
}

func TestSubtitleTail(t *testing.T) {
	fixture(t)
	accept(t, assign())
	if err := os.WriteFile("tail.srt", []byte("1\n00:00:01,000 --> 00:05:29,000\nEnding\n\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "color=black:size=128x72:rate=24:duration=24", "-f", "lavfi", "-i", "anullsrc=sample_rate=48000:duration=24", "-i", "tail.srt", "-c:v", "libx264", "-g", "144", "-c:a", "aac", "-c:s", "srt", "tail.mkv")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	j := job{id: 1}
	if err := j.packageFile(t.Context(), "tail.mkv", "built"); err != nil {
		t.Fatal(err)
	}
	if err := j.seal("built"); err != nil {
		t.Fatal(err)
	}
	streams := []sourceStream{{Index: 0, Type: "video"}, {Index: 1, Type: "audio"}, {Index: 2, Type: "subtitle"}}
	for _, end := range []float64{12, 24} {
		if end == 24 {
			streams[0].Tags.Duration = "00:05:29.000"
		}
		if got := probeTail(t.Context(), nil, "tail.mkv", streams, 0, 1, 329, end); got != 329 {
			t.Fatal("accepted truncated video", got)
		}
	}
}
