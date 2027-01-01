package main

import (
	"reflect"
	"testing"
)

func TestArchiveAudio(t *testing.T) {
	cases := []struct {
		name      string
		codec     string
		srcCodec  string
		channels  int
		wantArgs  []string
		wantCodec string
	}{
		{
			name:      "TrueHD 7.1 downmixes to EAC3 5.1 640k",
			codec:     "truehd",
			channels:  8,
			wantArgs:  []string{"-c:a", "eac3", "-b:a", "640k", "-ac", "6"},
			wantCodec: "eac3",
		},
		{
			name:      "DTS 5.1 encodes to EAC3 640k",
			codec:     "dts",
			channels:  6,
			wantArgs:  []string{"-c:a", "eac3", "-b:a", "640k"},
			wantCodec: "eac3",
		},
		{
			name:      "FLAC stereo encodes to EAC3 256k",
			codec:     "aac",
			srcCodec:  "flac",
			channels:  2,
			wantArgs:  []string{"-c:a", "eac3", "-b:a", "256k"},
			wantCodec: "eac3",
		},
		{
			name:      "EAC3 stays stream-copied",
			codec:     "eac3",
			channels:  6,
			wantArgs:  []string{"-c:a", "copy"},
			wantCodec: "eac3",
		},
		{
			name:      "AAC stays stream-copied",
			codec:     "aac",
			channels:  2,
			wantArgs:  []string{"-c:a", "copy"},
			wantCodec: "aac",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			streams := []sourceStream{
				{Index: 0, Type: "video", Codec: "hevc"},
				{Index: 1, Type: "audio", Codec: tc.codec, Channels: tc.channels},
			}
			plan := streamPlan{
				Kept: []track{
					{Index: 0, Role: "video", Codec: "hevc"},
					{Index: 1, Role: "audio", Codec: tc.codec, SourceCodec: tc.srcCodec},
				},
			}
			got := archiveAudio(streams, &plan)
			if !reflect.DeepEqual(got, tc.wantArgs) {
				t.Fatalf("args = %v, want %v", got, tc.wantArgs)
			}
			if plan.Kept[1].Codec != tc.wantCodec {
				t.Fatalf("plan.Kept[1].Codec = %q, want %q", plan.Kept[1].Codec, tc.wantCodec)
			}
		})
	}
}
