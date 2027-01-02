package main

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Indexed by the local attempt token, which includes origin and generation.
// Workers only publish counters. The single Rutter sender owns sampling,
// throttling and acknowledgements, including while catching up on fast jobs.
var liveProgress sync.Map // string -> *attemptProgress

const (
	downloading = 1 + iota
	verifying
	packagingStage
	uploading
)

// A nil preview means the sealed playlist is not yet safe to expose.
// Only a contiguous verified range can be advertised to players.
type preview struct {
	Prefix string `json:"prefix"`
	Ready  int    `json:"ready"`
	Total  int    `json:"total"`
}

type attemptProgress struct {
	preview atomic.Pointer[preview]
	// Store percent + 1 so zero means unknown.
	values       [len(agentStages)]atomic.Int32
	segments     atomic.Int64
	next         time.Time
	acknowledged [len(agentStages)]int
}

func (j job) downloadProgress(n int64) {
	if j.progress != nil && j.slot < 1024 && j.decoded != nil {
		*j.decoded += n
		j.progress.update(downloading, *j.decoded, j.contentBytes)
	}
}

func (p *attemptProgress) update(stage int, done, total int64) {
	if p == nil || total <= 0 {
		return
	}
	value := int32(min(99, max(0, done*100/total))) + 1
	v := &p.values[stage]
	for old := v.Load(); old < value; old = v.Load() {
		if v.CompareAndSwap(old, value) {
			break
		}
	}
}

func (p *attemptProgress) sample(stage, jobID int) *int {
	if p == nil {
		return nil
	}
	if expected := p.segments.Load(); stage == packagingStage && expected > 0 {
		// FFmpeg creates the VOD playlist only at the end. Count the segment
		// files directly, outside both the pipeline and the database connection.
		entries, e := os.ReadDir(fmt.Sprintf("scratch/%d/building", jobID))
		if e == nil {
			var written int64
			for _, entry := range entries {
				if strings.HasSuffix(entry.Name(), ".m4s") {
					written++
				}
			}
			p.update(stage, written, expected)
		}
	}
	n := int(p.values[stage].Load()) - 1
	if n < 0 {
		return nil
	}
	return &n
}
