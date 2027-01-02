package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type archiveProfile struct {
	Name         string   `json:"name"`
	Preset       int      `json:"preset"`
	CRF          int      `json:"crf"`
	FilmGrain    int      `json:"film_grain"`
	GrainDenoise int      `json:"film_grain_denoise"`
	GrainScore   float64  `json:"grain_score"`
	DarkRatio    float64  `json:"dark_ratio"`
	IsAnimation  bool     `json:"is_animation"`
	IsHDR        bool     `json:"is_hdr"`
	Sampled      int      `json:"sampled_frames"`
	VMAF         *float64 `json:"vmaf,omitempty"`
	VMAFMin      *float64 `json:"vmaf_min,omitempty"`
}

var (
	yavgPattern = regexp.MustCompile(`YAVG=([0-9]+(?:\.[0-9]+)?)`)
	vmafPattern = regexp.MustCompile(`VMAF score:\s*([0-9]+(?:\.[0-9]+)?)`)
)

// chooseArchiveProfile maps measured pixel grain, dark-scene ratio, resolution,
// and animation hint into a named SVT-AV1 profile at preset 4 using tune=0 (VQ)
// + variance boost (film-grain-denoise=0, no destructive pre-denoising).
func chooseArchiveProfile(isAnimation, isHDR bool, height int, grainScore, darkRatio float64, sampled int) archiveProfile {
	p := archiveProfile{
		Preset:       4,
		FilmGrain:    0,
		GrainDenoise: 0,
		GrainScore:   math.Round(grainScore*1000) / 1000,
		DarkRatio:    math.Round(darkRatio*1000) / 1000,
		IsAnimation:  isAnimation,
		IsHDR:        isHDR,
		Sampled:      sampled,
	}
	is4K := height > 1080
	switch {
	case isAnimation && grainScore < 0.45:
		p.Name = "animation"
		p.CRF = 24
		if is4K {
			p.CRF = 26
		}
	case grainScore >= 1.20:
		p.Name = "film-grain-heavy"
		p.CRF = 20
		if is4K {
			p.CRF = 22
		}
	case grainScore >= 0.45:
		p.Name = "film-grain"
		p.CRF = 20
		if is4K {
			p.CRF = 22
		}
	case darkRatio >= 0.40:
		p.Name = "digital-dark"
		p.CRF = 20
		if is4K {
			p.CRF = 22
		}
	default:
		p.Name = "digital-clean"
		p.CRF = 22
		if is4K {
			p.CRF = 24
		}
	}
	return p
}

// probeArchiveProfile samples up to 5 windows across the video (15%, 30%, 50%,
// 70%, 85% of duration), cropping a central 1280x720 1:1 native-pixel region
// to measure luma darkness and hqdn3d high-frequency film grain energy.
// Falls back cleanly to a safe default profile if probing fails.
func probeArchiveProfile(ctx context.Context, input []string, src string, duration float64, isAnimation, isHDR bool, height int) archiveProfile {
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
		return chooseArchiveProfile(isAnimation, isHDR, height, 0, 0, 0)
	}
	_ = lumaTotal
	grainScore := grainTotal / float64(grainCount)
	darkRatio := float64(darkFrames) / float64(lumaCount)
	return chooseArchiveProfile(isAnimation, isHDR, height, grainScore, darkRatio, min(lumaCount, grainCount))
}

func firstVideoFramePTS(ctx context.Context, args ...string) (float64, bool) {
	cmdArgs := append([]string{"-v", "error", "-select_streams", "v:0", "-show_entries", "frame=pts_time", "-read_intervals", "%+#1", "-of", "csv=p=0"}, args...)
	out, err := tool(ctx, "ffprobe", cmdArgs...).Output()
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(string(out)), ","))
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func parseVMAFScore(output []byte) (float64, bool) {
	m := vmafPattern.FindSubmatch(output)
	if len(m) < 2 {
		return 0, false
	}
	v, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// measureArchiveVMAF runs a fast 3-point frame-aligned Netflix VMAF check
// (at ~20%, ~50%, ~80% of segments, 10s each, n_subsample=2) comparing the
// encoded HLS segments against the untouched source file. Non-fatal on error.
func measureArchiveVMAF(ctx context.Context, input []string, src, outDir string) (mean, minScore float64, ok bool) {
	vmafCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()

	initPath := filepath.Join(outDir, "video-init.mp4")
	segPattern := filepath.Join(outDir, "video-seg*.m4s")
	if _, err := os.Stat(initPath); err != nil {
		initPath = filepath.Join(outDir, "init.mp4")
		segPattern = filepath.Join(outDir, "seg*.m4s")
	}
	initBytes, err := os.ReadFile(initPath)
	if err != nil || len(initBytes) == 0 {
		return 0, 0, false
	}
	segs, err := filepath.Glob(segPattern)
	if err != nil || len(segs) < 3 {
		return 0, 0, false
	}

	// Measure exact frame-0 PTS offset between encoded stream and source file.
	seg0Bytes, err := os.ReadFile(segs[0])
	if err != nil {
		return 0, 0, false
	}
	clip0 := filepath.Join(outDir, ".vmaf_clip0.mp4")
	defer os.Remove(clip0)
	if err := os.WriteFile(clip0, append(append([]byte(nil), initBytes...), seg0Bytes...), 0600); err != nil {
		return 0, 0, false
	}
	enc0, ok1 := firstVideoFramePTS(vmafCtx, clip0)
	ref0, ok2 := firstVideoFramePTS(vmafCtx, append(append([]string(nil), input...), src)...)
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	offset := enc0 - ref0

	indices := []int{len(segs) / 5, len(segs) / 2, (len(segs) * 4) / 5}
	if len(segs) < 10 {
		indices = []int{0}
	}

	var scores []float64
	clipPath := filepath.Join(outDir, ".vmaf_clip.mp4")
	defer os.Remove(clipPath)

	for _, idx := range indices {
		if idx < 0 || idx+1 >= len(segs) {
			continue
		}
		b1, e1 := os.ReadFile(segs[idx])
		b2, e2 := os.ReadFile(segs[idx+1])
		if e1 != nil || e2 != nil {
			continue
		}
		buf := make([]byte, 0, len(initBytes)+len(b1)+len(b2))
		buf = append(buf, initBytes...)
		buf = append(buf, b1...)
		buf = append(buf, b2...)
		if err := os.WriteFile(clipPath, buf, 0600); err != nil {
			continue
		}
		startPTS, ok := firstVideoFramePTS(vmafCtx, clipPath)
		if !ok {
			continue
		}
		refStart := math.Max(0, startPTS-offset-0.015)
		preSeek := math.Max(0, refStart-10)
		lavfi := fmt.Sprintf("[0:v]setpts=N/FRAME_RATE/TB[dist];[1:v]trim=start=%.6f,setpts=N/FRAME_RATE/TB[ref];[dist][ref]libvmaf=n_threads=4:n_subsample=2", refStart)
		args := []string{"-nostdin", "-v", "info", "-i", clipPath, "-copyts", "-ss", fmt.Sprintf("%.2f", preSeek)}
		args = append(args, input...)
		args = append(args, "-i", src, "-lavfi", lavfi, "-t", "10", "-f", "null", "-")
		out, err := tool(vmafCtx, "ffmpeg", args...).CombinedOutput()
		if err != nil {
			continue
		}
		if s, ok := parseVMAFScore(out); ok && s > 0 && s <= 100 {
			scores = append(scores, s)
		}
	}

	if len(scores) == 0 {
		return 0, 0, false
	}
	var sum float64
	minScore = scores[0]
	for _, s := range scores {
		sum += s
		if s < minScore {
			minScore = s
		}
	}
	mean = math.Round((sum/float64(len(scores)))*100) / 100
	minScore = math.Round(minScore*100) / 100
	return mean, minScore, true
}
