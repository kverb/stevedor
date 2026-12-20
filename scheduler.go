package main

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

var packaging, repairSlot sync.Mutex
var gateway *pool

type waiter struct {
	id, weight int
	ready      chan *session
}
type pool struct {
	waiting chan waiter
	free    chan *session
	done    chan struct{}
}

func connections() int {
	n := number(os.Getenv("CONNECTIONS"))
	if n < 1 || n > 32 {
		return 4
	}
	return int(n)
}

// One owner assigns reusable sockets. Weighted round robin is work conserving
// when only one job has pending articles.
func newPool(n int) *pool {
	p := &pool{make(chan waiter), make(chan *session, n), make(chan struct{})}
	for range n {
		p.free <- new(session)
	}
	go func() {
		var queue []waiter
		var last, remaining int
		for {
			var available chan *session
			if len(queue) > 0 {
				available = p.free
			}
			select {
			case <-p.done:
				return
			case w := <-p.waiting:
				queue = append(queue, w)
			case s := <-available:
				i := 0
				if remaining > 0 {
					for k, w := range queue {
						if w.id == last {
							i = k
							break
						}
					}
				}
				w := queue[i]
				queue = append(queue[:i], queue[i+1:]...)
				if last != w.id || remaining == 0 {
					remaining = w.weight
					last = w.id
				}
				remaining--
				w.ready <- s
			}
		}
	}()
	return p
}
func (p *pool) take(id int) (*session, error) {
	var weight int
	if e := db.QueryRow("SELECT priority FROM jobs WHERE id=?", id).Scan(&weight); e != nil {
		return nil, e
	}
	w := waiter{id, weight, make(chan *session, 1)}
	p.waiting <- w
	return <-w.ready, nil
}
func pick(running map[int]bool, origin string) (job, error) {
	var j job
	var skip []string
	for id := range running {
		skip = append(skip, fmt.Sprint(id))
	}
	q := `SELECT id,generation,attempt,acquisition,nzb,EXISTS(SELECT 1 FROM rutter_attempts WHERE job=jobs.id)
 FROM jobs WHERE state NOT IN ('complete','cancelled','failed','paused','committing')
 AND NOT EXISTS(SELECT 1 FROM rutter_attempts WHERE job=jobs.id AND (origin<>? OR phase<>'active'))`
	if len(skip) > 0 {
		q += " AND id NOT IN (" + strings.Join(skip, ",") + ")"
	}
	e := db.QueryRow(q+" ORDER BY state='waiting',priority DESC,id LIMIT 1", origin).Scan(&j.id, &j.gen, &j.attempt, &j.acq, &j.nzb, &j.remote)
	if e == nil && j.remote {
		v, _ := liveProgress.LoadOrStore(j.attempt, &attemptProgress{})
		j.progress = v.(*attemptProgress)
		j.progress.update(downloading, 0, 1)
	}
	return j, e
}
func daemon() {
	gateway = newPool(connections())
	var origin string
	r, err := configuredRutter()
	check(err)
	if r != nil {
		if r.sinkReady {
			origin = r.origin
		}
		go r.run()
	}
	maxJobs := number(os.Getenv("ACTIVE_JOBS"))
	if maxJobs <= 0 || maxJobs > 8 {
		maxJobs = 3
	}
	running := map[int]bool{}
	done := make(chan int)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	cleaner := time.NewTicker(time.Minute)
	defer cleaner.Stop()
	if e := cleanup(running); e != nil {
		log.Print(e)
	}
	for {
		for len(running) < int(maxJobs) {
			j, e := pick(running, origin)
			if e == sql.ErrNoRows {
				break
			}
			if e != nil {
				log.Print(e)
				break
			}
			running[j.id] = true
			go func() {
				if e := j.execute(); e != nil {
					log.Printf("job %d: %v", j.id, e)
					time.Sleep(time.Second)
				}
				done <- j.id
			}()
		}
		select {
		case id := <-done:
			delete(running, id)
		case <-tick.C:
		case <-cleaner.C:
			if e := cleanup(running); e != nil {
				log.Print(e)
			}
		}
	}
}

// Only the scheduler can start a job. It skips running IDs and holds the
// writer lock while retiring a directory, fencing a concurrent retry.
func cleanup(running map[int]bool) error {
	entries, e := os.ReadDir("scratch")
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	for _, entry := range entries {
		id := int(number(entry.Name()))
		if id <= 0 || fmt.Sprint(id) != entry.Name() || !entry.IsDir() || running[id] {
			continue
		}
		if e = retire(id); e != nil {
			return e
		}
	}
	return nil
}
func retire(id int) error {
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var state string
	e = tx.QueryRow(`SELECT state FROM jobs WHERE id=? AND (state IN ('cancelled','complete') OR
 (state='failed' AND (SELECT max(utc) FROM events WHERE job=jobs.id)<unixepoch()-604800))`, id).Scan(&state)
	if e == sql.ErrNoRows {
		return nil
	}
	if e != nil {
		return e
	}
	if e = os.RemoveAll(fmt.Sprintf("scratch/%d", id)); e != nil {
		return e
	}
	return tx.Commit()
}
