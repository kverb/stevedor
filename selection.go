package main

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// Input order is Rutter's order. Only explicitly eligible alternatives can run.
type candidate struct {
	Attempt                 string `json:"attempt_id"`
	Indexer, NZB, Rejection string
	Eligible                bool
	Features                json.RawMessage
}

func record(tx *sql.Tx, c command) error {
	if len(c.Alternatives) > 19 {
		return errors.New("candidate_limit")
	}
	var base int
	if e := tx.QueryRow("SELECT coalesce(max(rank),0) FROM decisions WHERE acquisition=?", c.Acquisition).Scan(&base); e != nil {
		return e
	}
	all := append([]candidate{{Attempt: c.Attempt, Indexer: c.Indexer, NZB: c.NZB, Eligible: true, Features: c.Features}}, c.Alternatives...)
	for i, a := range all {
		if !safe.MatchString(a.Attempt) {
			return invalid
		}
		if !a.Eligible && a.Rejection == "" {
			a.Rejection = "quality_gate"
		}
		var m manifest
		if a.NZB != "" || a.Rejection == "" {
			var e error
			m, e = parse(a.NZB)
			if e != nil && a.Rejection == "" {
				a.Rejection = e.Error()
			}
		}
		// Compatibility-only estimate. Infrastructure and untried rows are censored.
		_, e := tx.Exec(`INSERT INTO decisions
 SELECT ?,?,?,?,?,?,?,?,?,(1.0+count(*) FILTER(WHERE state='complete'))/(2+count(*))
 FROM history WHERE indexer=? AND (state='complete' OR (state='failed' AND reason IN ('unsupported_format','par2_unsupported','password_required','unsupported_video_codec','unsupported_audio_codec')))
 ON CONFLICT(attempt) DO NOTHING`, c.Acquisition, base+i+1, a.Attempt, a.Indexer, string(a.Features), a.Rejection, m.digest, m.parity, a.NZB, a.Indexer)
		if e != nil {
			return e
		}
		var owner string
		if e = tx.QueryRow("SELECT acquisition FROM decisions WHERE attempt=?", a.Attempt).Scan(&owner); e != nil || owner != c.Acquisition {
			return invalid
		}
	}
	return nil
}
func (j job) fail(state string, cause error) error {
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.Exec("UPDATE jobs SET state=?,reason=? WHERE id=? AND state NOT IN ('paused','cancelled','complete')", state, cause.Error(), j.id)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if download, ok := cause.(*downloadFailure); ok && !download.reported && n == 1 {
		if _, e = tx.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'download_detail',?)", j.id, download.detail.json()); e != nil {
			return e
		}
	}
	codec, blocked := cause.(*codecFailure)
	if n == 1 && blocked {
		// The events schema has no detail column. Keep the terminal reason
		// machine-readable and persist the observed codecs in a companion event.
		detail, _ := json.Marshal(map[string]any{"role": codec.role, "codecs": codec.found})
		if _, e = tx.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'codec_detail',?)", j.id, string(detail)); e != nil {
			return e
		}
	}
	parity, outside := cause.(*parityFailure)
	if n == 1 && outside {
		detail, _ := json.Marshal(parity)
		if _, e = tx.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'par2_detail',?)", j.id, string(detail)); e != nil {
			return e
		}
	}
	var uf *uploadFailure
	if n == 1 && errors.As(cause, &uf) {
		detail, _ := json.Marshal(uf.detail)
		if _, e = tx.Exec("INSERT INTO events(job,kind,reason) VALUES(?,'upload_detail',?)", j.id, string(detail)); e != nil {
			return e
		}
	}
	if n == 1 && (errors.Is(cause, unsupported) || cause == password || blocked || outside) {
		if _, e = tx.Exec(`UPDATE decisions AS d SET rejection='duplicate_payload'
 WHERE d.acquisition=? AND rejection='' AND NOT EXISTS(SELECT 1 FROM jobs WHERE attempt=d.attempt)
 AND EXISTS(SELECT 1 FROM jobs WHERE acquisition=d.acquisition AND fingerprint=d.fingerprint AND parity=d.parity AND state='failed')`, j.acq); e != nil {
			return e
		}
		r, e = tx.Exec(`INSERT INTO jobs(acquisition,attempt,generation,revision,priority,fingerprint,parity,nzb)
 SELECT d.acquisition,d.attempt,1,1,j.priority,d.fingerprint,d.parity,d.nzb FROM decisions d JOIN jobs j ON j.id=?
 WHERE d.acquisition=j.acquisition AND d.rejection='' AND NOT EXISTS(SELECT 1 FROM jobs WHERE attempt=d.attempt)
 AND (SELECT count(*) FROM jobs WHERE acquisition=j.acquisition)<3
 AND (SELECT min(created) FROM jobs WHERE acquisition=j.acquisition)>unixepoch()-14400
 AND (SELECT coalesce(sum(wire),0) FROM counters JOIN jobs ON id=job WHERE acquisition=j.acquisition)<137438953472
 ORDER BY rank LIMIT 1`, j.id)
		if e != nil {
			return e
		}
		if n, _ := r.RowsAffected(); n == 1 {
			id, _ := r.LastInsertId()
			if _, e = tx.Exec("INSERT INTO events(job,kind) VALUES(?,'queued')", id); e != nil {
				return e
			}
		}
	}
	return tx.Commit()
}
