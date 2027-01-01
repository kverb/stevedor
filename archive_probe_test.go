package main

import "testing"

func TestChooseArchiveProfile(t *testing.T) {
	cases := []struct {
		name        string
		isAnimation bool
		isHDR       bool
		grain       float64
		dark        float64
		wantName    string
		wantCRF     int
		wantFG      int
		wantDenoise int
	}{
		{
			name:        "clean animation uses animation profile",
			isAnimation: true, isHDR: false, grain: 0.12, dark: 0.10,
			wantName: "animation", wantCRF: 28, wantFG: 0, wantDenoise: 0,
		},
		{
			name:        "heavy 65mm film grain (Lawrence of Arabia)",
			isAnimation: false, isHDR: true, grain: 1.45, dark: 0.25,
			wantName: "film-grain-heavy", wantCRF: 27, wantFG: 14, wantDenoise: 1,
		},
		{
			name:        "medium 35mm film grain (Dune / cel animation)",
			isAnimation: false, isHDR: true, grain: 0.72, dark: 0.30,
			wantName: "film-grain", wantCRF: 26, wantFG: 10, wantDenoise: 1,
		},
		{
			name:        "dark digital cinema (Blade Runner 2049)",
			isAnimation: false, isHDR: true, grain: 0.25, dark: 0.55,
			wantName: "digital-dark", wantCRF: 24, wantFG: 4, wantDenoise: 0,
		},
		{
			name:        "modern bright digital",
			isAnimation: false, isHDR: false, grain: 0.18, dark: 0.15,
			wantName: "digital-clean", wantCRF: 26, wantFG: 0, wantDenoise: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := chooseArchiveProfile(tc.isAnimation, tc.isHDR, tc.grain, tc.dark, 60)
			if got.Name != tc.wantName || got.CRF != tc.wantCRF || got.FilmGrain != tc.wantFG || got.GrainDenoise != tc.wantDenoise || got.Preset != 4 {
				t.Fatalf("got %+v, want name=%s crf=%d fg=%d denoise=%d preset=4", got, tc.wantName, tc.wantCRF, tc.wantFG, tc.wantDenoise)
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
