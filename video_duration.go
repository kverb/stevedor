package main

import (
	"bufio"
	"context"
	"io"
	"math"
	"strconv"
	"strings"
)

// The container can end on a different audio track. Only shorten the
// packaging target when the selected video ends earlier and an audio
// track accounts for the tail. Missing or inconclusive evidence keeps
// the original truncation check. Matroska often omits stream durations.
func videoDuration(ctx context.Context, input []string, src string, streams []sourceStream, video int, duration float64) float64 {
	return probeTail(ctx, input, src, streams, video, -1, duration, duration)
}

// For an unexpectedly short playlist, seek relative to its observed end.
// A subtitle can outlast both media tracks by several minutes. Require
// independent packet evidence from all three tracks before accepting it.
func probeTail(ctx context.Context, input []string, src string, streams []sourceStream, video, selectedAudio int, duration, end float64) float64 {
	const tail = 120
	args := []string{"-v", "error", "-read_intervals", strconv.FormatFloat(max(0, end-tail), 'f', 6, 64) + "%", "-show_entries", "packet=stream_index,pts_time,duration_time", "-of", "csv=p=0"}
	args = append(args, input...)
	cmd := tool(ctx, "ffprobe", append(args, src)...)
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return duration
	}
	r := &io.LimitedReader{R: pipe, N: 4 << 20}
	scan := bufio.NewScanner(r)
	audio := map[int]bool{}
	subtitles := map[int]bool{}
	for _, s := range streams {
		if s.Type == "subtitle" {
			subtitles[s.Index] = true
		}
		if s.Type == "audio" {
			audio[s.Index] = true
		}
	}
	var videoEnd, audioEnd, selectedEnd, subtitleEnd float64
	for scan.Scan() {
		fields := strings.SplitN(scan.Text(), ",", 4)
		if len(fields) < 3 {
			continue
		}
		i, e1 := strconv.Atoi(fields[0])
		pts, e2 := strconv.ParseFloat(fields[1], 64)
		d, e3 := strconv.ParseFloat(fields[2], 64)
		if e1 != nil || e2 != nil {
			continue
		}
		if e3 != nil {
			d = 0
		}
		if i == video {
			videoEnd = max(videoEnd, pts+d)
		} else if audio[i] {
			audioEnd = max(audioEnd, pts+d)
			if i == selectedAudio {
				selectedEnd = max(selectedEnd, pts+d)
			}
		} else if subtitles[i] && pts <= end && d > 0 {
			subtitleEnd = max(subtitleEnd, pts+d)
		}
	}
	pipe.Close()
	if cmd.Wait() != nil || r.N == 0 || scan.Err() != nil {
		return duration
	}
	explained := math.Abs(audioEnd-duration) <= 1
	if selectedAudio >= 0 {
		explained = math.Abs(subtitleEnd-duration) <= 1 && math.Abs(selectedEnd-videoEnd) <= 1 && math.Abs(end-videoEnd) <= 1
	}
	if videoEnd > 0 && videoEnd >= end-tail && duration-videoEnd > 1 && explained {
		// A stated video length longer than the observed packets may
		// indicate a damaged tail, even if audio continues to the end.
		for _, s := range streams {
			if s.Index != video {
				continue
			}
			stated, _ := strconv.ParseFloat(s.Duration, 64)
			if stated > videoEnd+1 {
				return duration
			}
			if parts := strings.Split(s.Tags.Duration, ":"); len(parts) == 3 {
				hours, _ := strconv.ParseFloat(parts[0], 64)
				minutes, _ := strconv.ParseFloat(parts[1], 64)
				seconds, _ := strconv.ParseFloat(parts[2], 64)
				if hours*3600+minutes*60+seconds > videoEnd+1 {
					return duration
				}
			}
		}
		return videoEnd
	}
	return duration
}
