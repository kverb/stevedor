package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"os"
	"strings"
	"time"
)

func stevedorWorkerID() string {
	if v := strings.TrimSpace(os.Getenv("STEVEDOR_WORKER")); v != "" {
		return v
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "stevedor"
}

// Rutter owns desired ordering. The daemon owns actual state and checkpoints.
type queueControl struct {
	attemptKey
	Version   int64 `json:"version"`
	Rank      int64 `json:"rank"`
	Paused    bool  `json:"paused"`
	Immediate bool  `json:"immediate"`
}

type queueStatus struct {
	Preview *preview `json:"preview,omitempty"`
	attemptKey
	Local   int    `json:"local"`
	State   string `json:"state"`
	Version int64  `json:"version"`
}

func storeControl(tx *sql.Tx, origin string, c queueControl) error {
	_, err := tx.Exec(`INSERT INTO queue_control(remote_id,version,rank,paused,immediate)
 SELECT id,?,?,?,? FROM rutter_attempts WHERE origin=? AND attempt=? AND generation=?
 AND phase NOT IN ('done','fenced')
 ON CONFLICT(remote_id) DO UPDATE SET version=excluded.version,rank=excluded.rank,
 paused=excluded.paused,immediate=excluded.immediate WHERE excluded.version>queue_control.version`,
		c.Version, c.Rank, c.Paused, c.Immediate, origin, c.Attempt, c.Generation)
	return err
}

func (r *rutterClient) queueSync() error {
	rows, err := db.Query(`SELECT a.attempt,a.generation,j.id,j.state,coalesce(q.version,0),j.attempt
 FROM rutter_attempts a JOIN jobs j ON j.id=a.job LEFT JOIN queue_control q ON q.remote_id=a.id
 WHERE a.origin=? AND a.phase='active'`, r.origin)
	if err != nil {
		return err
	}
	defer rows.Close()
	list := []queueStatus{}
	for rows.Next() {
		var s queueStatus
		var token string
		if err = rows.Scan(&s.Attempt, &s.Generation, &s.Local, &s.State, &s.Version, &token); err != nil {
			return err
		}
		if s.State == "upload" || s.State == "committing" {
			if v, ok := liveProgress.Load(token); ok {
				s.Preview = v.(*attemptProgress).preview.Load()
			}
		}
		list = append(list, s)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	var response struct{ Controls []queueControl }
	err = r.call("queue", map[string]any{"worker": stevedorWorkerID(), "jobs": list, "slots": activeSlots()}, func(d *json.Decoder) error { return d.Decode(&response) })
	if err != nil || len(response.Controls) == 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range response.Controls {
		if err = storeControl(tx, r.origin, c); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *rutterClient) watchQueue() {
	for {
		if err := r.queueSync(); err != nil {
			log.Printf("Queue sync: %v", err)
		}
		time.Sleep(5 * time.Second)
	}
}

// Only the scheduler knows when the previous goroutine has released its
// files. Never undo a pause before that happens, even after a rapid resume.
func reconcileQueue(origin string, running map[int]bool, slots int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`UPDATE jobs SET state='paused',reason='operator'
 WHERE state IN ('queued','download','waiting') AND id IN (
 SELECT a.job FROM rutter_attempts a JOIN queue_control q ON q.remote_id=a.id
 WHERE a.origin=? AND a.phase='active' AND q.paused=1)`, origin)
	if err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT j.id FROM jobs j JOIN rutter_attempts a ON a.job=j.id
 LEFT JOIN queue_control q ON q.remote_id=a.id WHERE a.origin=? AND a.phase='active'
 AND j.state='paused' AND j.reason IN ('operator','yield') AND coalesce(q.paused,0)=0`, origin)
	if err != nil {
		return err
	}
	var resume []int
	for rows.Next() {
		var id int
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if !running[id] {
			resume = append(resume, id)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range resume {
		if _, err = tx.Exec("UPDATE jobs SET state='queued',reason='' WHERE id=?", id); err != nil {
			return err
		}
	}
	if len(running) >= slots {
		// Stop at most one lower-ranked download. A normal move to front waits
		// for a free slot. Verification, packaging and uploads finish intact.
		var lowest int
		var target int64
		err = tx.QueryRow(`SELECT CASE WHEN q.immediate THEN q.rank ELSE 0 END FROM queue_control q JOIN rutter_attempts a ON a.id=q.remote_id JOIN jobs j ON j.id=a.job
 WHERE a.origin=? AND a.phase='active' AND j.state='queued' AND q.paused=0
 ORDER BY q.rank DESC LIMIT 1`, origin).Scan(&target)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if target > 0 {
			for id := range running {
				var state string
				var rank int64
				if err = tx.QueryRow(`SELECT j.state,coalesce(q.rank,0) FROM jobs j LEFT JOIN rutter_attempts a ON a.job=j.id
 LEFT JOIN queue_control q ON q.remote_id=a.id WHERE j.id=?`, id).Scan(&state, &rank); err != nil {
					return err
				}
				if state == "paused" {
					return tx.Commit()
				}
				if state == "download" && rank < target {
					lowest = id
					target = rank
				}
			}
			if lowest != 0 {
				_, err = tx.Exec(`UPDATE jobs SET state='paused',reason='yield' WHERE id=? AND id IN
 (SELECT job FROM rutter_attempts WHERE origin=? AND phase='active')`, lowest, origin)
				if err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}
