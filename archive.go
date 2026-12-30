package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"syscall"
	"time"
)

const archiveRecipe = "svt-sdr-10-crf22-p5-v1"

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
	return nil
}

func packageTimeout() time.Duration {
	if archiveWorker() {
		return 72 * time.Hour
	}
	return 4 * time.Hour
}

func archiveVideo(streams []sourceStream, plan *streamPlan) ([]string, error) {
	v := &plan.Kept[0]
	for _, s := range streams {
		if s.Index == plan.Kept[1].Index && s.alternateAudio() {
			return nil, errors.New("archive_alternate_audio")
		}
		if s.Index != v.Index {
			continue
		}
		// Fail closed on untagged high bit depth and HDR. No tone mapping in v1.
		if s.Transfer != "bt709" && s.Transfer != "smpte170m" && !(s.Transfer == "" && s.Pixel == "yuv420p") || s.Primaries == "bt2020" || s.Interlaced != "progressive" && s.Interlaced != "" {
			return nil, errors.New("archive_unsupported_video")
		}
		for _, d := range s.SideData {
			if d.Type == "DOVI configuration record" || d.Type == "Mastering display metadata" {
				return nil, errors.New("archive_hdr")
			}
		}
	}
	v.SourceCodec, v.Codec = v.Codec, "av1"
	return []string{"-c:v", "libsvtav1", "-preset", "5", "-crf", "22", "-pix_fmt", "yuv420p10le", "-g", "144", "-svtav1-params", fmt.Sprintf("lp=%d", min(runtime.NumCPU(), 8))}, nil
}

func verifyArchive(ctx context.Context, out string) error {
	// Read every frame from the actual local playlist before sealing or uploading.
	if tool(ctx, "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file", "-i", out+"/playlist.m3u8", "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-").Run() != nil {
		return errors.New("archive_decode_failed")
	}
	return nil
}
