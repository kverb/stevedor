package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"strconv"
)

type object struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}
type output struct {
	Probe       json.RawMessage `json:"probe,omitempty"`
	Chapters    json.RawMessage `json:"chapters,omitempty"`
	Streams     streamPlan      `json:"streams"`
	Agent       string          `json:"agent_id"`
	Attempt     string          `json:"attempt_id"`
	Acquisition string          `json:"acquisition_id"`
	Generation  int             `json:"generation"`
	Fingerprint string          `json:"release_fingerprint"`
	Prefix      string          `json:"prefix"`
	Files       []object        `json:"files"`
}

func (j job) seal(dir string) error {
	raw, e := os.ReadFile(dir + "/package.json")
	if e != nil {
		return processingAt("seal.read_metadata")
	}
	var p struct {
		Format        struct{ Duration string }
		Probe         json.RawMessage `json:"probe"`
		Chapters      json.RawMessage `json:"chapters"`
		VideoDuration float64         `json:"video_duration"`
		Selection     streamPlan      `json:"stream_selection"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return processingAt("seal.metadata_json")
	}
	duration, e := strconv.ParseFloat(p.Format.Duration, 64)
	if e != nil || !(duration > 0 && duration <= 86400) {
		return processingAt("seal.duration")
	}
	if p.VideoDuration > 0 && p.VideoDuration < duration {
		duration = p.VideoDuration
	}
	names, e := files(dir, duration)
	if e != nil {
		return e
	}
	if len(p.Selection.Kept) != 2 {
		return processingAt("seal.stream_count")
	}
	var sidecars []string
	for _, sub := range p.Selection.Sidecars {
		if sub.Name != sidecarName(sub.Language, sub.Index) {
			return processingAt("seal.sidecar_name")
		}
		sidecars = append(sidecars, sub.Name)
	}
	names = append(sidecars, names...)
	m := output{Probe: p.Probe, Chapters: p.Chapters, Streams: p.Selection, Agent: os.Getenv("AGENT_ID"), Attempt: j.attempt, Acquisition: j.acq, Generation: j.gen, Prefix: j.prefix}
	if m.Agent == "" {
		m.Agent = "local"
	}
	if e = db.QueryRow("SELECT fingerprint FROM jobs WHERE id=?", j.id).Scan(&m.Fingerprint); e != nil {
		return e
	}
	for _, name := range names {
		hash, n, e := fileSHA256(dir + "/" + name)
		if e != nil || n <= 0 {
			return processingAt("seal.empty_or_missing_file")
		}
		m.Files = append(m.Files, object{name, hash, n})
	}
	b, e := json.Marshal(m)
	if e != nil {
		return e
	}
	_, e = db.Exec("INSERT OR REPLACE INTO packaged VALUES(?,?)", j.id, string(b))
	return e
}
func (j job) cached() (output, bool, error) {
	var m output
	var raw string
	e := db.QueryRow("SELECT manifest FROM packaged WHERE job=?", j.id).Scan(&raw)
	if e == sql.ErrNoRows {
		return m, false, nil
	}
	if e != nil {
		return m, false, e
	}
	if json.Unmarshal([]byte(raw), &m) != nil || len(m.Files) == 0 || m.Prefix != j.prefix {
		return m, false, processingAt("cache.manifest")
	}
	for _, o := range m.Files {
		if e = j.active(); e != nil {
			return m, false, e
		}
		hash, n, e := fileSHA256(j.dir + "/package/" + o.Name)
		if e != nil || hash != o.SHA256 || n != o.Bytes {
			return m, false, nil
		}
	}
	return m, true, nil
}
