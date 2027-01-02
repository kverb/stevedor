package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const archiveRecipe = "svt-hdr-10-adaptive-v4"

func archiveWorker() bool { return os.Getenv("ARCHIVE_WORKER_ID") != "" }

func archiveHeaders(req *http.Request) error {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(".", &fs); err != nil {
		return err
	}
	req.Header.Set("X-Archive-Worker", os.Getenv("ARCHIVE_WORKER_ID"))
	req.Header.Set("X-Archive-Recipe", archiveRecipe)
	req.Header.Set("X-Archive-Free", fmt.Sprint(fs.Bavail*uint64(fs.Bsize)))
	req.Header.Set("X-Archive-CPUs", fmt.Sprint(runtime.NumCPU()))
	t := collectHostTelemetry()
	if t.MemBytes > 0 {
		req.Header.Set("X-Archive-Mem-Bytes", fmt.Sprint(t.MemBytes))
	}
	if t.MemLimitBytes > 0 {
		req.Header.Set("X-Archive-Mem-Limit", fmt.Sprint(t.MemLimitBytes))
	}
	if t.HasOOM {
		req.Header.Set("X-Archive-OOM-Kills", fmt.Sprint(t.OOMKills))
	}
	if t.HasLoad {
		req.Header.Set("X-Archive-Load-1m", formatLoad1m(t.Load1m))
	}
	if t.HasCPU {
		req.Header.Set("X-Archive-CPU-Pct", fmt.Sprint(t.CPUPct))
	}
	return nil
}

func packageTimeout() time.Duration {
	if archiveWorker() {
		// Safety ceiling only; Rutter's 2-hour no-progress lease reaper handles real stalls.
		return 14 * 24 * time.Hour
	}
	return 4 * time.Hour
}

func archiveVideo(ctx context.Context, input []string, src string, duration float64, isAnimation bool, streams []sourceStream, plan *streamPlan) ([]string, archiveProfile, error) {
	v := &plan.Kept[0]
	var colorArgs []string
	var isHDR bool
	var height int
	for _, s := range streams {
		if s.Index == plan.Kept[1].Index && s.alternateAudio() {
			return nil, archiveProfile{}, errors.New("archive_alternate_audio")
		}
		if s.Index != v.Index {
			continue
		}
		height = s.Height
		if s.Interlaced != "progressive" && s.Interlaced != "" {
			return nil, archiveProfile{}, errors.New("archive_unsupported_video")
		}
		for _, d := range s.SideData {
			if d.Type == "DOVI configuration record" {
				return nil, archiveProfile{}, errors.New("archive_dolby_vision")
			}
		}
		switch s.Transfer {
		case "smpte2084":
			isHDR = true
			colorArgs = []string{"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc"}
		case "arib-std-b67":
			isHDR = true
			colorArgs = []string{"-color_primaries", "bt2020", "-color_trc", "arib-std-b67", "-colorspace", "bt2020nc"}
		case "bt709", "smpte170m":
			// SDR: keep existing behavior.
		case "":
			if s.Pixel != "yuv420p" && s.Primaries == "bt2020" {
				return nil, archiveProfile{}, errors.New("archive_unsupported_video")
			}
		default:
			return nil, archiveProfile{}, errors.New("archive_unsupported_video")
		}
	}
	prof := probeArchiveProfile(ctx, input, src, duration, isAnimation, isHDR, height)
	v.SourceCodec, v.Codec = v.Codec, "av1"
	svtParams := fmt.Sprintf("lp=%d:tune=0:enable-variance-boost=1:enable-qm=1:qm-min=0", min(runtime.NumCPU(), 6))
	args := []string{
		"-c:v", "libsvtav1",
		"-preset", fmt.Sprint(prof.Preset),
		"-crf", fmt.Sprint(prof.CRF),
		"-pix_fmt", "yuv420p10le",
		"-g", "144",
		"-svtav1-params", svtParams,
	}
	return append(args, colorArgs...), prof, nil
}

func archiveAudio(streams []sourceStream, plan *streamPlan) []string {
	a := &plan.Kept[1]
	src := a.SourceCodec
	if src == "" {
		src = a.Codec
	}
	var channels int
	for _, s := range streams {
		if s.Index == a.Index {
			channels = s.Channels
			break
		}
	}
	shouldTranscode := src == "truehd" || src == "dts" || src == "flac" || src == "ac3" || src == "alac" || src == "mlp" || strings.HasPrefix(src, "pcm_")
	if !shouldTranscode {
		return []string{"-c:a", "copy"}
	}
	a.SourceCodec, a.Codec = src, "eac3"
	if channels > 6 {
		return []string{"-c:a", "eac3", "-b:a", "640k", "-ac", "6"}
	}
	if channels > 0 && channels <= 2 {
		return []string{"-c:a", "eac3", "-b:a", "256k"}
	}
	return []string{"-c:a", "eac3", "-b:a", "640k"}
}

func verifyArchive(ctx context.Context, out string) error {
	// Read every frame from the actual local playlist before sealing or uploading.
	if tool(ctx, "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file", "-i", out+"/playlist.m3u8", "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-").Run() != nil {
		return errors.New("archive_decode_failed")
	}
	return nil
}
