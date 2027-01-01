package main

import (
	"os"
	"strings"
	"testing"
)

func TestArchiveAV1(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ARCHIVE_WORKER_ID", "synthetic")
	makeMedia(t, "libx264", "aac", "subrip", false, false, false)
	if err := (job{}).packageFile(t.Context(), "sample.mkv", "out"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("out/package.json")
	if err != nil || !strings.Contains(string(data), archiveRecipe) || !strings.Contains(string(data), `"bit_depth":10`) || !strings.Contains(string(data), `"av01"`) {
		t.Fatalf("%v %s", err, data)
	}
}
func TestArchiveHDR(t *testing.T) {
	args, _, e := archiveVideo(t.Context(), nil, "", 0, false, []sourceStream{{Transfer: "smpte2084", Primaries: "bt2020", Pixel: "yuv420p10le"}}, &streamPlan{Kept: []track{{}, {Index: 1}}})
	if e != nil {
		t.Fatalf("rejected HDR10: %v", e)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-color_trc smpte2084") || !strings.Contains(joined, "-color_primaries bt2020") {
		t.Fatalf("missing HDR10 color tags: %v", args)
	}
	dv := sourceStream{Transfer: "smpte2084", Primaries: "bt2020"}
	dv.SideData = []struct {
		Type string `json:"side_data_type"`
	}{{Type: "DOVI configuration record"}}
	if _, _, e := archiveVideo(t.Context(), nil, "", 0, false, []sourceStream{dv}, &streamPlan{Kept: []track{{}, {Index: 1}}}); e == nil {
		t.Fatal("accepted Dolby Vision")
	}
}
