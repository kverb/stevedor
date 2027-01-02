package main

import "testing"

func TestChooseArchiveProfile(t *testing.T) {
	cases := []struct {
		name        string
		isAnimation bool
		isHDR       bool
		height      int
		grain       float64
		dark        float64
		wantName    string
		wantCRF     int
	}{
		{
			name:        "clean 1080p animation uses animation crf 24",
			isAnimation: true, isHDR: false, height: 1080, grain: 0.12, dark: 0.10,
			wantName: "animation", wantCRF: 24,
		},
		{
			name:        "clean 4K animation uses animation crf 26",
			isAnimation: true, isHDR: true, height: 2160, grain: 0.12, dark: 0.10,
			wantName: "animation", wantCRF: 26,
		},
		{
			name:        "heavy 65mm 4K film grain (Lawrence of Arabia)",
			isAnimation: false, isHDR: true, height: 2160, grain: 1.45, dark: 0.25,
			wantName: "film-grain-heavy", wantCRF: 22,
		},
		{
			name:        "medium 35mm 1080p film grain (Lost in Translation)",
			isAnimation: false, isHDR: false, height: 1080, grain: 0.82, dark: 0.80,
			wantName: "film-grain", wantCRF: 20,
		},
		{
			name:        "dark 4K digital cinema (Blade Runner 2049)",
			isAnimation: false, isHDR: true, height: 2160, grain: 0.25, dark: 0.55,
			wantName: "digital-dark", wantCRF: 22,
		},
		{
			name:        "modern bright 1080p digital",
			isAnimation: false, isHDR: false, height: 1080, grain: 0.18, dark: 0.15,
			wantName: "digital-clean", wantCRF: 22,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := chooseArchiveProfile(tc.isAnimation, tc.isHDR, tc.height, tc.grain, tc.dark, 60)
			if got.Name != tc.wantName || got.CRF != tc.wantCRF || got.FilmGrain != 0 || got.GrainDenoise != 0 || got.Preset != 4 {
				t.Fatalf("got %+v, want name=%s crf=%d fg=0 denoise=0 preset=4", got, tc.wantName, tc.wantCRF)
			}
		})
	}
}

func TestParseVMAFScore(t *testing.T) {
	raw := []byte("[Parsed_libvmaf_3 @ 0x7f45cc004740] VMAF score: 97.898232\n")
	got, ok := parseVMAFScore(raw)
	if !ok || got < 97.89 || got > 97.90 {
		t.Fatalf("parseVMAFScore = %v, %v", got, ok)
	}
}
