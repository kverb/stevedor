package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const agentHeader = "X-Rutter-Agent-Token"

type attemptKey struct {
	Attempt    string `json:"attempt_id"`
	Generation int    `json:"generation"`
}
type assignment struct {
	attemptKey
	Request          int64  `json:"request_id"`
	Name             string `json:"nzb_name"`
	XML              string `json:"nzb_xml"`
	OriginalLanguage string `json:"original_language,omitempty"`
}
type agentReport struct {
	attemptKey
	Progress       *int              `json:"progress,omitempty"`
	State          string            `json:"state,omitempty"`
	Reason         string            `json:"reason,omitempty"`
	Commit         *agentCommit      `json:"commit,omitempty"`
	DownloadDetail []json.RawMessage `json:"download_detail,omitempty"`
}
type agentCommit struct {
	Prefix   string        `json:"prefix"`
	Manifest agentManifest `json:"manifest"`
}
type agentManifest struct {
	Files    []agentFile     `json:"files"`
	Probe    json.RawMessage `json:"probe"`
	Chapters json.RawMessage `json:"chapters,omitempty"`
	Sidecars []agentFile     `json:"sidecars"`
	Format   string          `json:"format"`
	Size     int64           `json:"size_bytes"`
}
type agentFile struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Digest   string `json:"digest"`
	Language string `json:"language,omitempty"`
}

var agentStages = [...]string{"claimed", "downloading", "verifying", "packaging", "uploading", "committing"}

type rutterClient struct {
	origin, token string
	interval      time.Duration
	sinkReady     bool
	http          *http.Client
}

func configuredRutter() (*rutterClient, error) {
	origin := strings.TrimRight(os.Getenv("RUTTER_URL"), "/")
	token := os.Getenv("RUTTER_AGENT_TOKEN")
	if origin == "" || token == "" {
		return nil, nil
	}
	u, e := url.Parse(origin)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid RUTTER_URL")
	}
	local := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(local && u.Scheme == "http") {
		return nil, errors.New("RUTTER_URL requires HTTPS outside loopback")
	}
	seconds := number(os.Getenv("RUTTER_POLL_SECONDS"))
	if seconds < 0 || seconds > int64((1<<63-1)/time.Second) {
		seconds = 30
	}
	return &rutterClient{
		origin: origin, token: token, sinkReady: local || os.Getenv("S3_ENDPOINT") != "", interval: time.Duration(max(seconds, 10)) * time.Second,
		http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

var superseded = errors.New("attempt superseded")

func (r *rutterClient) call(route string, body any, decode func(*json.Decoder) error) error {
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		data, e := json.Marshal(body)
		if e != nil {
			return e
		}
		reader = bytes.NewReader(data)
		method = http.MethodPost
	}
	req, e := http.NewRequest(method, r.origin+"/api/agent/"+route, reader)
	if e != nil {
		return e
	}
	req.Header.Set(agentHeader, r.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, e := r.http.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode == 409 && body != nil {
		return superseded
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s HTTP %d", route, resp.StatusCode)
	}
	limit := int64(65536)
	if route == "queue" {
		limit = 2 << 20
	}
	if body == nil {
		// Up to 25 offers, allowing six bytes per escaped input byte.
		limit = 25*(6*8<<20) + 65536
	}
	return decode(json.NewDecoder(io.LimitReader(resp.Body, limit)))
}

func localInflightCount(origin string) (int, error) {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM rutter_attempts a LEFT JOIN jobs j ON j.id=a.job
 WHERE a.origin=? AND (a.phase='claimed' OR (a.phase='active' AND coalesce(j.state,'') NOT IN ('complete','failed','cancelled','paused')))`, origin).Scan(&n)
	return n, err
}

func (r *rutterClient) poll() error {
	inflight, err := localInflightCount(r.origin)
	if err != nil {
		return err
	}
	slots := activeSlots()
	if inflight >= slots {
		return nil
	}
	budget := (slots - inflight) + 2
	return r.call("assignments", nil, func(d *json.Decoder) error {
		// Decode one payload at a time. Only a successful claim can create a job.
		for _, want := range []any{json.Delim('{'), "assignments", json.Delim('[')} {
			if tok, e := d.Token(); e != nil || tok != want {
				return errors.New("invalid assignments")
			}
		}
		var seen []string
		stored := 0
		for d.More() {
			var a assignment
			if e := d.Decode(&a); e != nil {
				return e
			}
			if a.Attempt == "" || len(a.Attempt) > 256 || a.Generation <= 0 || a.Request <= 0 {
				return errors.New("invalid assignment identity")
			}
			if stored < budget {
				if _, e := db.Exec(`INSERT INTO rutter_attempts(origin,attempt,generation,request_id,nzb,original_language)
    VALUES(?,?,?,?,?,?) ON CONFLICT(origin,attempt,generation) DO NOTHING`, r.origin, a.Attempt, a.Generation, a.Request, a.XML, a.OriginalLanguage); e != nil {
					return e
				}
				seen = append(seen, a.Attempt)
				stored++
			}
		}
		for _, want := range []json.Delim{']', '}'} {
			if tok, e := d.Token(); e != nil || tok != want {
				return errors.New("incomplete assignments")
			}
		}
		// Drop stale un-claimed rows that are no longer at the front of the remote queue.
		if len(seen) == 0 {
			_, _ = db.Exec("DELETE FROM rutter_attempts WHERE origin=? AND phase='claim'", r.origin)
		} else {
			args := []any{r.origin}
			holders := make([]string, len(seen))
			for i, s := range seen {
				holders[i] = "?"
				args = append(args, s)
			}
			_, _ = db.Exec("DELETE FROM rutter_attempts WHERE origin=? AND phase='claim' AND attempt NOT IN ("+strings.Join(holders, ",")+")", args...)
		}
		return nil
	})
}

func retryDelay(n int) time.Duration { return time.Second << min(n, 8) }

func (r *rutterClient) run() {
	go r.watchQueue()
	go func() {
		for failures := 0; ; {
			delay := r.interval
			if e := r.poll(); e != nil {
				log.Printf("Rutter poll: %v", e)
				delay = max(delay, retryDelay(failures+4))
				failures++
			} else {
				failures = 0
			}
			time.Sleep(delay)
		}
	}()
	for {
		if e := r.sync(); e != nil {
			log.Printf("Rutter sync: %v", e)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// A single sender owns the acknowledgement cursor. Never hold SQLite
// rows or a transaction while waiting for the Worker.
func (r *rutterClient) sync() error {
	inflight, e := localInflightCount(r.origin)
	if e != nil {
		return e
	}
	slots := activeSlots()
	rows, e := db.Query(`SELECT a.id,a.retries,a.phase FROM rutter_attempts a LEFT JOIN jobs j ON j.id=a.job
 WHERE origin=? AND phase NOT IN ('done','fenced') AND due<=unixepoch()
 AND (phase!='active' OR reached>sent OR j.state IN ('failed','cancelled','committing',
 'download','verify','par2_verify','extract','package','upload'))
 ORDER BY (phase='active' AND reached=sent AND j.state NOT IN ('failed','cancelled','committing')),a.id LIMIT 50`, r.origin)
	if e != nil {
		return e
	}
	defer rows.Close()
	type pending struct {
		id      int64
		retries int
		phase   string
	}
	var todo []pending
	for rows.Next() {
		var p pending
		if e = rows.Scan(&p.id, &p.retries, &p.phase); e != nil {
			return e
		}
		todo = append(todo, p)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	for _, p := range todo {
		if p.phase == "claim" && inflight >= slots {
			continue
		}
		if e = r.advance(p.id); e != nil {
			log.Printf("Rutter delivery %d: %v", p.id, e)
			if _, e = db.Exec("UPDATE rutter_attempts SET retries=retries+1,due=? WHERE id=?", time.Now().Add(retryDelay(p.retries)).Unix(), p.id); e != nil {
				return e
			}
		} else if p.phase == "claim" {
			var newPhase string
			if err := db.QueryRow("SELECT phase FROM rutter_attempts WHERE id=?", p.id).Scan(&newPhase); err == nil && newPhase == "claimed" {
				inflight++
			}
		}
	}
	return nil
}

func (r *rutterClient) advance(id int64) error {
	var a assignment
	var phase, state, reason, token string
	var sent, reached, jobID int
	e := db.QueryRow(`SELECT a.attempt,a.generation,request_id,phase,coalesce(a.job,0),sent,reached,
 coalesce(j.state,''),coalesce(j.reason,a.reason),coalesce(j.attempt,'') FROM rutter_attempts a LEFT JOIN jobs j ON j.id=a.job
 WHERE a.id=? AND origin=?`, id, r.origin).Scan(&a.Attempt, &a.Generation, &a.Request, &phase, &jobID, &sent, &reached, &state, &reason, &token)
	if e != nil {
		return e
	}
	if phase == "claimed" {
		if e = db.QueryRow("SELECT nzb FROM rutter_attempts WHERE id=?", id).Scan(&a.XML); e != nil {
			return e
		}
		// Keep opaque Worker IDs out of filesystem paths and local command tokens.
		key := "rutter-" + sha256Hex([]byte(fmt.Sprintf("%s\x00%s\x00%d", r.origin, a.Attempt, a.Generation)))
		_, e = enqueue(command{CommandID: key, Op: "assign", Acquisition: key, Attempt: key, Generation: a.Generation, Revision: 1, NZB: a.XML}, id)
		return e
	}
	v, _ := liveProgress.Load(token)
	p, _ := v.(*attemptProgress)
	route := "report"
	stage := sent
	report := agentReport{attemptKey: a.attemptKey}
	switch {
	case phase == "claim":
		if !r.sinkReady {
			return errors.New("remote claim requires S3_ENDPOINT")
		}
		route = "claim"
	case sent < reached:
		stage++
		report.State = agentStages[stage]
		report.Progress = p.sample(stage, jobID)
	case phase == "failure" || state == "failed" || state == "cancelled":
		if reason == "" {
			reason = "cancelled"
		}
		report.State, report.Reason = "failed", reason
		report.DownloadDetail = loadDownloadDetails(jobID)
	case state == "committing":
		report.Commit, e = sealedCommit(jobID)
		if e != nil {
			return e
		}
		report.DownloadDetail = loadDownloadDetails(jobID)
	default:
		if p == nil || time.Now().Before(p.next) {
			return nil
		}
		p.next = time.Now().Add(10 * time.Second)
		report.Progress = p.sample(stage, jobID)
		if report.Progress == nil || *report.Progress+1 <= p.acknowledged[stage] {
			return nil
		}
		report.State = agentStages[stage]
	}
	e = r.call(route, report, func(d *json.Decoder) error {
		var ack struct {
			Control *queueControl
			attemptKey
			OK, Ignored bool
			Request     int64 `json:"request_id"`
			State       string
		}
		if e := d.Decode(&ack); e != nil {
			return e
		}
		if !ack.OK {
			return errors.New("missing Worker acknowledgement")
		}
		if ack.Ignored {
			return superseded
		}
		if route == "claim" && (ack.attemptKey != a.attemptKey || ack.Request != a.Request || ack.State != "claimed") {
			return errors.New("claim identity mismatch")
		}
		if route == "claim" && ack.Control != nil {
			tx, err := db.Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err = storeControl(tx, r.origin, *ack.Control); err != nil {
				return err
			}
			return tx.Commit()
		}
		return nil
	})
	if e == superseded {
		log.Printf("Rutter delivery %d fenced during %s", id, route)
		liveProgress.Delete(token)
		return finishRemote(id, jobID, true)
	}
	if e != nil {
		return e
	}
	switch {
	case route == "claim":
		_, e = db.Exec("UPDATE rutter_attempts SET phase='claimed',retries=0,due=0 WHERE id=?", id)
	case report.Commit != nil || report.State == "failed":
		liveProgress.Delete(token)
		return finishRemote(id, jobID, false)
	default:
		if report.Progress != nil {
			p.acknowledged[stage] = *report.Progress + 1
			p.next = time.Now().Add(10 * time.Second)
		}
		_, e = db.Exec("UPDATE rutter_attempts SET sent=?,retries=0,due=0 WHERE id=?", stage, id)
	}
	return e
}

func finishRemote(id int64, jobID int, fenced bool) error {
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	phase := "done"
	if fenced {
		phase = "fenced"
		_, e = tx.Exec("UPDATE jobs SET state='cancelled',reason='superseded' WHERE id=? AND state NOT IN ('failed','cancelled','complete')", jobID)
	} else {
		_, e = tx.Exec("UPDATE jobs SET state='complete' WHERE id=? AND state='committing'", jobID)
	}
	if e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE rutter_attempts SET phase=?,nzb=NULL WHERE id=?", phase, id); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE events SET acked=1 WHERE job=?", jobID); e != nil {
		return e
	}
	return tx.Commit()
}

func sealedCommit(jobID int) (*agentCommit, error) {
	var raw string
	if e := db.QueryRow("SELECT manifest FROM packaged WHERE job=?", jobID).Scan(&raw); e != nil {
		return nil, e
	}
	var out output
	if e := json.Unmarshal([]byte(raw), &out); e != nil {
		return nil, e
	}
	m := agentManifest{Probe: out.Probe, Chapters: out.Chapters, Format: "cmaf", Sidecars: []agentFile{}}
	for _, f := range out.Files {
		file := agentFile{Path: f.Name, Size: f.Bytes, Digest: f.SHA256}
		m.Files = append(m.Files, file)
		m.Size += f.Bytes
		for _, sub := range out.Streams.Sidecars {
			if sub.Name == f.Name {
				file.Language = sub.Language
				m.Sidecars = append(m.Sidecars, file)
			}
		}
	}
	return &agentCommit{out.Prefix, m}, nil
}

func loadDownloadDetails(jobID int) []json.RawMessage {
	if jobID <= 0 {
		return nil
	}
	rows, e := db.Query("SELECT reason FROM events WHERE job=? AND kind='download_detail' ORDER BY id ASC LIMIT 64", jobID)
	if e != nil {
		return nil
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) == nil && json.Valid([]byte(raw)) {
			out = append(out, json.RawMessage(raw))
		}
	}
	return out
}
