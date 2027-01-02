package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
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

var (
	commentaryTitle = regexp.MustCompile(`(?i)\bcommentary\b`)
	audioDescTitle  = regexp.MustCompile(`(?i)\b(audio[ ._-]*description|descriptive[ ._-]*audio)\b`)
)

func (s sourceStream) isAudioDescription() bool {
	return s.Disposition.VisualImpaired != 0 || s.Disposition.Descriptions != 0 || audioDescTitle.MatchString(s.Tags.Title)
}

func (s sourceStream) isCommentary() bool {
	return s.Disposition.Comment != 0 || commentaryTitle.MatchString(s.Tags.Title)
}

// selectArchiveExtraAudio appends secondary English, original-language, and
// commentary audio tracks to plan.Kept while dropping foreign dubs and audio
// description tracks.
func selectArchiveExtraAudio(streams []sourceStream, plan *streamPlan, original string) {
	origLang := audioLanguage(original)
	primaryLang := plan.Kept[1].Language
	primaryIdx := plan.Kept[1].Index
	keepIdx := map[int]bool{}
	for _, s := range streams {
		if s.Type != "audio" || s.Index == primaryIdx {
			continue
		}
		if s.isAudioDescription() {
			continue
		}
		if !(s.Codec == "flac" || s.Codec == "alac" || s.Codec == "mlp" || strings.HasPrefix(s.Codec, "pcm_") || slices.Contains(copyAudioCodecs, s.Codec)) {
			continue
		}
		lang := audioLanguage(s.Tags.Language)
		isAllowedLang := lang == "en" || (origLang != "" && lang == origLang) || (primaryLang != "" && lang == primaryLang)
		isComment := s.isCommentary()
		// Keep English/original-language tracks and untagged commentaries; drop clear foreign dubs.
		if !isAllowedLang && !(isComment && lang == "") {
			continue
		}
		t := track{
			Index:    s.Index,
			Codec:    s.Codec,
			Role:     "audio",
			Language: lang,
			Name:     strings.TrimSpace(s.Tags.Title),
			Comment:  isComment,
		}
		if s.Codec == "flac" {
			t.SourceCodec = "flac"
			t.Codec = "aac"
		}
		plan.Kept = append(plan.Kept, t)
		keepIdx[s.Index] = true
	}
	if len(keepIdx) > 0 {
		filtered := plan.Dropped[:0]
		for _, d := range plan.Dropped {
			if !keepIdx[d.Index] {
				filtered = append(filtered, d)
			}
		}
		plan.Dropped = filtered
	}
}

func archiveAudioTrack(outIdx int, streams []sourceStream, a *track) []string {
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
	cFlag := fmt.Sprintf("-c:a:%d", outIdx)
	bFlag := fmt.Sprintf("-b:a:%d", outIdx)
	acFlag := fmt.Sprintf("-ac:a:%d", outIdx)
	if a.Comment {
		a.SourceCodec, a.Codec = src, "aac"
		args := []string{cFlag, "aac", bFlag, "128k"}
		if channels > 2 {
			args = append(args, acFlag, "2")
		}
		return args
	}
	shouldTranscode := src == "truehd" || src == "dts" || src == "flac" || src == "ac3" || src == "alac" || src == "mlp" || strings.HasPrefix(src, "pcm_")
	if !shouldTranscode {
		return []string{cFlag, "copy"}
	}
	a.SourceCodec, a.Codec = src, "eac3"
	if channels > 6 {
		return []string{cFlag, "eac3", bFlag, "640k", acFlag, "6"}
	}
	if channels > 0 && channels <= 2 {
		return []string{cFlag, "eac3", bFlag, "256k"}
	}
	return []string{cFlag, "eac3", bFlag, "640k"}
}

func archiveAudio(streams []sourceStream, plan *streamPlan) []string {
	var args []string
	for i := 1; i < len(plan.Kept); i++ {
		args = append(args, archiveAudioTrack(i-1, streams, &plan.Kept[i])...)
	}
	return args
}

func archiveVarStreamMap(plan streamPlan) string {
	var parts []string
	for i := 1; i < len(plan.Kept); i++ {
		a := plan.Kept[i]
		idx := i - 1
		def := "no"
		if idx == 0 {
			def = "yes"
		}
		lang := a.Language
		if lang == "" {
			lang = "und"
		}
		parts = append(parts, fmt.Sprintf("a:%d,agroup:aud,default:%s,language:%s,name:audio-%d", idx, def, lang, idx))
	}
	parts = append(parts, "v:0,agroup:aud,name:video")
	return strings.Join(parts, " ")
}

func labelMasterPlaylist(dir string, plan streamPlan) error {
	if len(plan.Kept) <= 2 {
		return nil
	}
	plPath := filepath.Join(dir, "playlist.m3u8")
	raw, err := os.ReadFile(plPath)
	if err != nil {
		return err
	}
	text := string(raw)
	for i := 1; i < len(plan.Kept); i++ {
		a := plan.Kept[i]
		idx := i - 1
		label := a.Name
		if label == "" {
			if a.Comment {
				label = fmt.Sprintf("Commentary %d", idx)
			} else if a.Language != "" {
				label = strings.ToUpper(a.Language)
			} else {
				label = fmt.Sprintf("Audio %d", idx+1)
			}
		}
		label = strings.NewReplacer(`"`, "", "\r", "", "\n", "").Replace(label)
		oldToken := fmt.Sprintf(`NAME="audio_%d"`, idx)
		newToken := fmt.Sprintf(`NAME="%s"`, label)
		if idx == 0 {
			newToken += ",AUTOSELECT=YES"
		} else {
			newToken += ",AUTOSELECT=NO"
		}
		text = strings.Replace(text, oldToken, newToken, 1)
	}
	return os.WriteFile(plPath, []byte(text), 0600)
}

func verifyArchive(ctx context.Context, out string) error {
	// Read every frame from the actual local playlist before sealing or uploading.
	if tool(ctx, "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file", "-i", out+"/playlist.m3u8", "-map", "0:v:0", "-map", "0:a", "-f", "null", "-").Run() != nil {
		return errors.New("archive_decode_failed")
	}
	return nil
}
