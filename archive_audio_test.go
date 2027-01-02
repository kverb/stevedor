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
			wantArgs:  []string{"-c:a:0", "eac3", "-b:a:0", "640k", "-ac:a:0", "6"},
			wantCodec: "eac3",
		},
		{
			name:      "DTS 5.1 encodes to EAC3 640k",
			codec:     "dts",
			channels:  6,
			wantArgs:  []string{"-c:a:0", "eac3", "-b:a:0", "640k"},
			wantCodec: "eac3",
		},
		{
			name:      "FLAC stereo encodes to EAC3 256k",
			codec:     "aac",
			srcCodec:  "flac",
			channels:  2,
			wantArgs:  []string{"-c:a:0", "eac3", "-b:a:0", "256k"},
			wantCodec: "eac3",
		},
		{
			name:      "EAC3 stays stream-copied",
			codec:     "eac3",
			channels:  6,
			wantArgs:  []string{"-c:a:0", "copy"},
			wantCodec: "eac3",
		},
		{
			name:      "AAC stays stream-copied",
			codec:     "aac",
			channels:  2,
			wantArgs:  []string{"-c:a:0", "copy"},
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

func TestSelectArchiveExtraAudio(t *testing.T) {
	mk := func(idx int, codec, lang, title string, comment, visualImp int) sourceStream {
		s := sourceStream{Index: idx, Type: "audio", Codec: codec, Channels: 2}
		s.Tags.Language = lang
		s.Tags.Title = title
		s.Disposition.Comment = comment
		s.Disposition.VisualImpaired = visualImp
		return s
	}
	streams := []sourceStream{
		{Index: 0, Type: "video", Codec: "hevc"},
		mk(1, "dts", "ja", "Japanese 5.1", 0, 0),
		mk(2, "ac3", "en", "English Dub", 0, 0),
		mk(3, "ac3", "en", "Director Commentary", 1, 0),
		mk(4, "ac3", "fr", "French Dub", 0, 0),
		mk(5, "ac3", "en", "English Audio Description", 0, 1),
		mk(6, "ac3", "und", "Cast Commentary", 0, 0),
	}
	plan, err := selectForLanguage(streams, "ja")
	if err != nil {
		t.Fatal(err)
	}
	selectArchiveExtraAudio(streams, &plan, "ja")
	var keptIdx []int
	for _, k := range plan.Kept[1:] {
		keptIdx = append(keptIdx, k.Index)
	}
	// Keeps primary ja (1), en (2), en commentary (3), untagged commentary (6); drops fr dub (4) & AD (5).
	wantIdx := []int{1, 2, 3, 6}
	if !reflect.DeepEqual(keptIdx, wantIdx) {
		t.Fatalf("kept audio indexes = %v, want %v", keptIdx, wantIdx)
	}
	if !plan.Kept[3].Comment || !plan.Kept[4].Comment {
		t.Fatalf("expected commentary flags on tracks 3 and 6: %+v", plan.Kept)
	}
}
