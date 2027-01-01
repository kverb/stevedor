package main

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"
)

type archiveProfile struct {
	Name         string  `json:"name"`
	Preset       int     `json:"preset"`
	CRF          int     `json:"crf"`
	FilmGrain    int     `json:"film_grain"`
	GrainDenoise int     `json:"film_grain_denoise"`
	GrainScore   float64 `json:"grain_score"`
	DarkRatio    float64 `json:"dark_ratio"`
	IsAnimation  bool    `json:"is_animation"`
	IsHDR        bool    `json:"is_hdr"`
	Sampled      int     `json:"sampled_frames"`
}

var yavgPattern = regexp.MustCompile(`YAVG=([0-9]+(?:\.[0-9]+)?)`)

// chooseArchiveProfile maps measured pixel grain, dark-scene ratio, and
// animation hint into one of 5 named SVT-AV1 profiles at preset 4 (~0.15-0.2x
// realtime on 12 cores).
func chooseArchiveProfile(isAnimation, isHDR bool, grainScore, darkRatio float64, sampled int) archiveProfile {
	p := archiveProfile{
		Preset:      4,
		GrainScore:  math.Round(grainScore*1000) / 1000,
		DarkRatio:   math.Round(darkRatio*1000) / 1000,
		IsAnimation: isAnimation,
		IsHDR:       isHDR,
		Sampled:     sampled,
	}
	switch {
	case isAnimation && grainScore < 0.45:
		p.Name = "animation"
		p.CRF = 28
		p.FilmGrain = 0
		p.GrainDenoise = 0
	case grainScore >= 1.20:
		p.Name = "film-grain-heavy"
		p.CRF = 27
		p.FilmGrain = 14
		p.GrainDenoise = 1
	case grainScore >= 0.45:
		p.Name = "film-grain"
		p.CRF = 26
		p.FilmGrain = 10
		p.GrainDenoise = 1
	case darkRatio >= 0.40:
		p.Name = "digital-dark"
		p.CRF = 24
		p.FilmGrain = 4
		p.GrainDenoise = 0
	default:
		p.Name = "digital-clean"
		p.CRF = 26
		p.FilmGrain = 0
		p.GrainDenoise = 0
	}
	return p
}

// probeArchiveProfile samples up to 5 windows across the video (15%, 30%, 50%,
// 70%, 85% of duration), cropping a central 1280x720 1:1 native-pixel region
// to measure luma darkness and hqdn3d high-frequency film grain energy.
// Falls back cleanly to a safe default profile if probing fails.
func probeArchiveProfile(ctx context.Context, input []string, src string, duration float64, isAnimation, isHDR bool) archiveProfile {
	probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	points := []float64{0.15, 0.30, 0.50, 0.70, 0.85}
	if duration < 30 {
		points = []float64{0.25}
	} else if duration < 120 {
		points = []float64{0.25, 0.50, 0.75}
	}

	// PQ HDR10 maps typical scenes to lower 8-bit luma values than BT.709 SDR.
	darkThreshold := 55.0
	if isHDR {
		darkThreshold = 35.0
	}

	var lumaTotal, grainTotal float64
	var lumaCount, grainCount, darkFrames int

	for _, frac := range points {
		ts := fmt.Sprintf("%.2f", duration*frac)

		lumaArgs := append([]string{"-nostdin", "-v", "error", "-ss", ts}, input...)
		lumaArgs = append(lumaArgs, "-i", src, "-frames:v", "12",
			"-vf", `crop=min(iw\,1280):min(ih\,720),format=gray,signalstats,metadata=print:key=lavfi.signalstats.YAVG:file=-`,
			"-f", "null", "-")
		if out, err := tool(probeCtx, "ffmpeg", lumaArgs...).Output(); err == nil {
			for _, m := range yavgPattern.FindAllSubmatch(out, -1) {
				if v, err := strconv.ParseFloat(string(m[1]), 64); err == nil {
					lumaTotal += v
					lumaCount++
					if v < darkThreshold {
						darkFrames++
					}
				}
			}
		}

		grainArgs := append([]string{"-nostdin", "-v", "error", "-ss", ts}, input...)
		grainArgs = append(grainArgs, "-i", src, "-frames:v", "12",
			"-vf", `crop=min(iw\,1280):min(ih\,720),format=gray,split[a][b];[b]hqdn3d=3:0:4:0[d];[a][d]blend=all_mode=difference,signalstats,metadata=print:key=lavfi.signalstats.YAVG:file=-`,
			"-f", "null", "-")
		if out, err := tool(probeCtx, "ffmpeg", grainArgs...).Output(); err == nil {
			for _, m := range yavgPattern.FindAllSubmatch(out, -1) {
				if v, err := strconv.ParseFloat(string(m[1]), 64); err == nil {
					grainTotal += v
					grainCount++
				}
			}
		}
	}

	if lumaCount == 0 || grainCount == 0 {
		return chooseArchiveProfile(isAnimation, isHDR, 0, 0, 0)
	}
	_ = lumaTotal
	grainScore := grainTotal / float64(grainCount)
	darkRatio := float64(darkFrames) / float64(lumaCount)
	return chooseArchiveProfile(isAnimation, isHDR, grainScore, darkRatio, min(lumaCount, grainCount))
}
