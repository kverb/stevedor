package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
)

// One result per logical file and pass. The wire counters include retries;
// this report counts each NZB segment once, after the last attempt.
type downloadDetail struct {
	File        string `json:"file"`
	Expected    int    `json:"segments_expected"`
	Resumed     int    `json:"segments_resumed"`
	Fetched     int    `json:"segments_fetched"`
	Missing     int    `json:"segments_missing"`
	Misses      int    `json:"missing_uncertain"`
	Corrupt     int    `json:"integrity_failures"`
	Other       int    `json:"other_failures"`
	Unattempted int    `json:"unattempted"`
	ShortCRC    int    `json:"unpadded_crc_articles"`
	Decoded     int64  `json:"decoded_bytes"`
	Sample      []int  `json:"failed_segment_sample,omitempty"`
}

func (d *downloadDetail) failed(num int, e error) {
	switch e {
	case missing:
		d.Misses++
	case corrupt:
		d.Corrupt++
	default:
		d.Other++
	}
	if len(d.Sample) < 32 {
		d.Sample = append(d.Sample, num)
	}
}
func (d downloadDetail) json() string {
	sort.Ints(d.Sample)
	b, _ := json.Marshal(d)
	return string(b)
}

type downloadFailure struct {
	detail downloadDetail
	cause  error
}

func (f *downloadFailure) Unwrap() error { return f.cause }
func (f *downloadFailure) Error() string {
	switch f.cause {
	case missing:
		return "download_missing_articles"
	case corrupt:
		if f.detail.Corrupt > 0 {
			return "download_corrupt_articles"
		}
		return "download_invalid_assembly"
	default:
		return f.cause.Error()
	}
}

func (j job) download(m manifest, f *os.File) error {
	stats := downloadDetail{File: filepath.Base(f.Name()), Expected: len(m.segments)}
	e := j.transfer(m.segments, f, &stats)
	stats.Missing = stats.Expected - stats.Resumed - stats.Fetched
	stats.Unattempted = stats.Missing - stats.Misses - stats.Corrupt - stats.Other
	if e == nil && stats.Missing != 0 {
		e = missing
	}
	// Counts alone cannot prove coverage: verify sorted ranges, file length
	// and any whole-file CRC before allowing a payload into PAR2.
	if e == nil {
		e = j.verify(f, stats.Expected)
	}
	if e == low || e == stopped {
		return e
	}
	if e != nil && j.slot < 1024 {
		return &downloadFailure{stats, e}
	}
	// Optional parity volume errors retain their original classification so
	// recovery can still skip a bad volume and try an alternate.
	if _, err := db.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'download_detail',?)", j.id, stats.json()); err != nil {
		return err
	}
	return e
}
