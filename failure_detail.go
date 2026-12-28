package main

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"unicode/utf8"
)

type candidateFile struct {
	Name    string `json:"name"`
	Bytes   int64  `json:"bytes"`
	Feature bool   `json:"feature,omitempty"`
	Trigger bool   `json:"trigger,omitempty"`
}

// Only the original reason crosses the reporting boundary.
type failureDetail struct {
	cause           error
	Reason          string          `json:"reason"`
	Site            string          `json:"site"`
	Attempt         string          `json:"attempt,omitempty"`
	Generation      int             `json:"generation,omitempty"`
	RemoteID        int64           `json:"rutter_attempt_id,omitempty"`
	Candidates      []candidateFile `json:"candidates,omitempty"`
	Total           int             `json:"total,omitempty"`
	Name            string          `json:"name,omitempty"`
	Extension       string          `json:"extension"`
	Key             string          `json:"key,omitempty"`
	Size            int64           `json:"size,omitempty"`
	Attempts        int             `json:"attempts,omitempty"`
	FirstBytes      string          `json:"first_bytes_hex,omitempty"`
	Message         string          `json:"error,omitempty"`
	ExpectedSeconds float64         `json:"expected_seconds,omitempty"`
	PlaylistSeconds float64         `json:"playlist_seconds,omitempty"`
	Segments        int             `json:"segments,omitempty"`
	ExpectedBytes   int64           `json:"expected_bytes,omitempty"`
	Volume          int             `json:"volume,omitempty"`
	Truncated       bool            `json:"truncated,omitempty"`
}

func (d *failureDetail) Error() string { return d.cause.Error() }
func (d *failureDetail) Unwrap() error { return d.cause }

func refused(site, name string, sig []byte) *failureDetail {
	return &failureDetail{cause: unsupported, Site: site, Name: name, Extension: filepath.Ext(name), FirstBytes: hex.EncodeToString(sig)}
}

func ambiguous(files []mediaFile, best, trigger int) error {
	d := &failureDetail{cause: errors.New("ambiguous_media"), Site: "selectFeature", Total: len(files)}
	// Reserve space for both decisive entries even when they occur late.
	remaining := 30
	for i, f := range files {
		if i != best && i != trigger {
			if remaining == 0 {
				d.Truncated = true
				continue
			}
			remaining--
		}
		d.Candidates = append(d.Candidates, candidateFile{f.Name, f.Bytes, i == best, i == trigger})
	}
	return d
}

func (d *failureDetail) limit(s string, n int) string {
	if len(s) <= n {
		return s
	}
	d.Truncated = true
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (d failureDetail) json() string {
	d.Reason = d.Error()
	d.Name = d.limit(d.Name, 256)
	d.Extension = d.limit(d.Extension, 64)
	d.Key = d.limit(d.Key, 256)
	d.Candidates = slices.Clone(d.Candidates)
	for i, f := range d.Candidates {
		d.Candidates[i].Name = d.limit(f.Name, 256)
	}
	d.Message = d.limit(d.Message, 3072)
	// Measure after JSON escaping. Drop ordinary candidates first.
	for {
		b, _ := json.Marshal(d)
		if len(b) <= 4096 {
			return string(b)
		}
		d.Truncated = true
		if d.Message != "" {
			d.Message = d.limit(d.Message, len(d.Message)/2)
			continue
		}
		i := slices.IndexFunc(d.Candidates, func(f candidateFile) bool { return !f.Feature && !f.Trigger })
		if i < 0 {
			// Defensive fallback if new fields ever exceed the budget on their own.
			b, _ = json.Marshal(failureDetail{Reason: d.Reason, Site: d.Site, Truncated: true})
			return string(b)
		}
		d.Candidates = slices.Delete(d.Candidates, i, i+1)
	}
}

func (d *failureDetail) record(tx *sql.Tx, jobID any) error {
	_, err := tx.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'failure_detail',?)", jobID, d.json())
	return err
}

// Sites are constants. Keep tool stderr, private input URLs and paths
// out of the queue database and the remote failure report.
func processingAt(site string) *failureDetail {
	return &failureDetail{cause: processing, Site: site}
}
