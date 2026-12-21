package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"syscall"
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
	detail   downloadDetail
	cause    error
	reported bool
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

func (j *job) download(m manifest, f *os.File) error {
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
		failure := &downloadFailure{detail: stats, cause: e}
		if stats.Missing == 0 || (e != missing && e != corrupt) {
			return failure
		}
		if err := j.materialize(f); err != nil {
			if err == corrupt {
				return failure
			}
			return err
		}
		if !m.hasParityCandidate() {
			return failure
		}
		// Retain the original classification until PAR2 proves this file
		// whole. Its normal detail event is emitted now, even on success.
		failure.reported = true
		j.incomplete = append(j.incomplete, failure)
		e = nil
	}
	// Optional parity volume errors retain their original classification so
	// recovery can still skip a bad volume and try an alternate.
	if _, err := db.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'download_detail',?)", j.id, stats.json()); err != nil {
		return err
	}
	return e
}

// Even a one-slice set needs Main, FileDesc and IFSC in one posting.
// NZB byte counts include yEnc overhead.
func (m manifest) hasParityCandidate() bool {
	for _, parts := range m.pars {
		var size int64
		for _, a := range parts {
			size += int64(a.Bytes)
		}
		if size >= 3*64+28+56+36 {
			return true
		}
	}
	return false
}

// Only checkpointed ranges survived transfer's CRC checks. Clear stale
// bytes from interrupted writes or a previous repair, including the tail.
// With no surviving yEnc header the FileDesc must supply the size.
func (j job) materialize(f *os.File) error {
	rows, e := db.Query("SELECT start,end,total FROM parts WHERE job=? ORDER BY start", j.fileID())
	if e != nil {
		return e
	}
	defer rows.Close()
	var pos, size int64
	for rows.Next() {
		var start, end, total int64
		if e = rows.Scan(&start, &end, &total); e != nil {
			return e
		}
		if start < pos || end <= start || end > total || size != 0 && size != total {
			return corrupt
		}
		if start > pos {
			if e = clearGap(f, pos, start); e != nil {
				return e
			}
		}
		pos, size = end, total
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if e = f.Truncate(pos); e != nil {
		return e
	}
	return f.Truncate(size)
}

// Keep large gaps sparse on Linux. Fall back to explicit zeros on
// filesystems that don't support punching holes.
func clearGap(f *os.File, start, end int64) error {
	const keepSize, punchHole = 0x01, 0x02
	e := syscall.Fallocate(int(f.Fd()), keepSize|punchHole, start, end-start)
	if e != syscall.EOPNOTSUPP && e != syscall.ENOSYS && e != syscall.EINVAL {
		return e
	}
	if e = disk(end - start); e != nil {
		return e
	}
	var zeros [64 << 10]byte
	for start < end {
		n := min(end-start, int64(len(zeros)))
		if _, e = f.WriteAt(zeros[:n], start); e != nil {
			return e
		}
		start += n
	}
	return nil
}
