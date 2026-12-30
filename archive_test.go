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
	if _, e := archiveVideo([]sourceStream{{Transfer: "smpte2084"}}, &streamPlan{Kept: []track{{}, {Index: 1}}}); e == nil {
		t.Fatal("accepted HDR")
	}
}
