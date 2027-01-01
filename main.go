package main

import (
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	_ "modernc.org/sqlite"
	"net/http"
	"os"
	"regexp"
	"syscall"
	"time"
)

//go:embed 001.sql
var schema string

//go:embed 002.sql
var remoteSchema string
var db *sql.DB
var safe = regexp.MustCompile("^[a-zA-Z0-9_-]{1,80}$")

type command struct {
	Name, Category             string
	Parameters                 map[string]string
	NZBPriority                int
	AddToTop                   bool
	Indexer                    string
	Features                   json.RawMessage
	Alternatives               []candidate
	CommandID                  string `json:"command_id"`
	Acquisition                string `json:"acquisition_id"`
	Attempt                    string `json:"attempt_id"`
	Op, Priority, NZB, Profile string
	Generation, Revision       int
}

func open() error {
	var err error
	db, err = sql.Open("sqlite", "queue.db?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema + "\n" + remoteSchema); err != nil {
		return err
	}
	// Existing agents retain their queue and outstanding assignments.
	var hasLanguage bool
	if err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('rutter_attempts') WHERE name='original_language')").Scan(&hasLanguage); err != nil {
		return err
	}
	if !hasLanguage {
		_, err = db.Exec("ALTER TABLE rutter_attempts ADD COLUMN original_language TEXT NOT NULL DEFAULT ''")
		if err != nil {
			return err
		}
	}
	var hasAnim bool
	if err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('rutter_attempts') WHERE name='is_animation')").Scan(&hasAnim); err != nil {
		return err
	}
	if !hasAnim {
		_, err = db.Exec("ALTER TABLE rutter_attempts ADD COLUMN is_animation INTEGER NOT NULL DEFAULT 0")
	}
	return err
}
func apply(c command) (string, error) {
	return enqueue(c, 0)
}
func enqueue(c command, remoteID int64) (string, error) {
	if !safe.MatchString(c.CommandID) || !safe.MatchString(c.Attempt) || c.Revision < 1 || c.Generation < 1 {
		return "", errors.New("invalid command")
	}
	tx, e := db.Begin()
	if e != nil {
		return "", e
	}
	defer tx.Rollback()
	var result string
	e = tx.QueryRow("SELECT result FROM commands WHERE token=?", c.CommandID).Scan(&result)
	if e == nil {
		return result, nil
	}
	if e != sql.ErrNoRows {
		return "", e
	}
	priority := map[string]int{"": 3, "normal": 3, "idle": 1, "background": 2, "high": 4, "immediate": 5}[c.Priority]
	if priority == 0 {
		return "", errors.New("invalid priority")
	}
	var res sql.Result
	if c.Op == "assign" {
		if !safe.MatchString(c.Acquisition) || (c.Profile != "" && c.Profile != "hls-copy") {
			return "", errors.New("unsupported assignment")
		}
		m, e := parse(c.NZB)
		if e != nil {
			// Parse rejections precede job creation. Correlate by attempt instead.
			if detail, ok := e.(*failureDetail); ok {
				detail.Attempt, detail.Generation, detail.RemoteID = c.Attempt, c.Generation, remoteID
				if remoteID == 0 {
					var exists bool
					if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM events WHERE job IS NULL AND kind='failure_detail' AND json_extract(reason,'$.attempt')=? AND json_extract(reason,'$.generation')=? AND json_extract(reason,'$.site')=? AND coalesce(json_extract(reason,'$.rutter_attempt_id'),0)=0)`, c.Attempt, c.Generation, detail.Site).Scan(&exists); err != nil {
						return "", err
					}
					if !exists {
						if err := detail.record(tx, nil); err != nil {
							return "", err
						}
						if err := tx.Commit(); err != nil {
							return "", err
						}
					}
					return "", e
				}
				if err := detail.record(tx, nil); err != nil {
					return "", err
				}
			}
			if remoteID != 0 {
				if _, err := tx.Exec("UPDATE rutter_attempts SET phase='failure',reason=?,nzb=NULL WHERE id=?", e.Error(), remoteID); err != nil {
					return "", err
				}
				return "rejected", tx.Commit()
			}
			return "", e
		}
		if remoteID == 0 {
			var managed bool
			if e = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM jobs j JOIN rutter_attempts a ON j.id=a.job WHERE j.attempt=?)", c.Attempt).Scan(&managed); e != nil {
				return "", e
			}
			if managed {
				return "", errors.New("worker_managed_attempt")
			}
		}
		var max, rev int
		if e = tx.QueryRow("SELECT coalesce(max(generation),0),coalesce(max(revision),0) FROM jobs WHERE attempt=?", c.Attempt).Scan(&max, &rev); e != nil {
			return "", e
		}
		if max >= c.Generation || rev >= c.Revision {
			return "", errors.New("stale")
		}
		if _, e = tx.Exec("UPDATE jobs SET state='cancelled' WHERE attempt=? AND state NOT IN ('complete','cancelled')", c.Attempt); e != nil {
			return "", e
		}
		res, e = tx.Exec(`INSERT INTO jobs(acquisition,attempt,generation,revision,priority,fingerprint,parity,nzb)
 SELECT ?,?,?,?,?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM jobs WHERE acquisition=? AND (state NOT IN ('failed','cancelled') OR (state='failed' AND fingerprint=? AND parity=?)))`, c.Acquisition, c.Attempt, c.Generation, c.Revision, priority, m.digest, m.parity, c.NZB, c.Acquisition, m.digest, m.parity)
		if e != nil {
			return "", e
		}
	} else {
		change := map[string]string{"pause": "state='paused'", "resume": "state='queued'", "retry_stage": "state='queued',reason=''", "cancel": "state='cancelled'", "set_priority": fmt.Sprintf("priority=%d", priority)}[c.Op]
		if change == "" {
			return "", errors.New("unknown op")
		}
		filter := map[string]string{"resume": " AND state='paused'", "retry_stage": " AND state='failed' AND id=(SELECT max(j.id) FROM jobs j WHERE j.acquisition=jobs.acquisition)", "pause": " AND state!='failed'"}[c.Op]
		if c.Op == "retry_stage" {
			filter += " AND NOT EXISTS(SELECT 1 FROM rutter_attempts WHERE job=jobs.id)"
		}
		res, e = tx.Exec("UPDATE jobs SET revision=?,"+change+" WHERE attempt=? AND generation=? AND revision<? AND state NOT IN ('cancelled','complete','committing')"+filter, c.Revision, c.Attempt, c.Generation, c.Revision)
		if e != nil {
			return "", e
		}
	}
	n, e := res.RowsAffected()
	if e != nil {
		return "", e
	}
	result = "rejected"
	if n == 0 && c.Op == "assign" {
		return "", errors.New("conflicting_assignment")
	}
	if n == 1 {
		result = "accepted"
	}
	if _, e = tx.Exec("INSERT INTO commands VALUES(?,?)", c.CommandID, result); e != nil {
		return "", e
	}
	if c.Op == "assign" && n == 1 {
		if e = record(tx, c); e != nil {
			return "", e
		}
		id, _ := res.LastInsertId()
		if remoteID != 0 {
			if _, e = tx.Exec("UPDATE rutter_attempts SET job=?,phase='active',nzb=NULL WHERE id=?", id, remoteID); e != nil {
				return "", e
			}
		}
		if _, e = tx.Exec("INSERT INTO events(job,kind) VALUES(?,'queued')", id); e != nil {
			return "", e
		}
	}
	return result, tx.Commit()
}
func query(w io.Writer, q string) error {
	rows, e := db.Query(q)
	if e != nil {
		return e
	}
	defer rows.Close()
	names, e := rows.Columns()
	if e != nil {
		return e
	}
	for rows.Next() {
		v := make([]any, len(names))
		for i := range v {
			v[i] = new(any)
		}
		if e = rows.Scan(v...); e != nil {
			return e
		}
		obj := map[string]any{}
		for i, k := range names {
			obj[k] = v[i]
		}
		if e = json.NewEncoder(w).Encode(obj); e != nil {
			return e
		}
	}
	return rows.Err()
}
func submit(r io.Reader, handle func(command) (string, error)) (string, error) {
	b, e := io.ReadAll(io.LimitReader(r, 16<<20+1))
	var c command
	if e != nil || len(b) > 16<<20 || json.Unmarshal(b, &c) != nil {
		return "", errors.New("invalid json")
	}
	return handle(c)
}
func serve(token string) {
	server := http.Server{Addr: "127.0.0.1:8765", ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(token), []byte(r.Header.Get("X-Rutter-Agent-Token"))) != 1 {
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/snapshot" {
			query(w, "SELECT * FROM snapshot")
			return
		}
		if r.Method == "POST" && r.URL.Path == "/command" {
			s, e := submit(r.Body, apply)
			if e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			fmt.Fprintln(w, s)
			return
		}
		http.NotFound(w, r)
	})}
	log.Fatal(server.ListenAndServe())
}
func main() {
	syscall.Umask(0077)
	if len(os.Args) != 2 {
		log.Fatal("dispatch | command | snapshot | events | history | stages | report | summary | daemon | once | simulate-worker")
	}
	if os.Args[1] == "simulate-worker" {
		check(simulateWorker())
		return
	}
	if e := open(); e != nil {
		log.Fatal(e)
	}
	switch os.Args[1] {
	case "command", "dispatch":
		handle := apply
		if os.Args[1] == "dispatch" {
			handle = dispatch
		}
		s, e := submit(os.Stdin, handle)
		if e != nil {
			log.Fatal(e)
		}
		fmt.Println(s)
	case "report", "history", "summary", "stages":
		check(query(os.Stdout, "SELECT * FROM "+os.Args[1]))
	case "snapshot":
		check(query(os.Stdout, "SELECT * FROM snapshot"))
	case "events":
		check(query(os.Stdout, "SELECT 1 v,events.*,attempt,generation,acquisition,fingerprint FROM events LEFT JOIN jobs ON jobs.id=job ORDER BY seq"))
	case "daemon", "once":
		lock, e := os.OpenFile("agent.lock", os.O_CREATE|os.O_RDWR, 0600)
		check(e)
		defer lock.Close()
		check(syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
		if t := os.Getenv("CONTROL_TOKEN"); t != "" && os.Args[1] == "daemon" {
			go serve(t)
		}
		if os.Args[1] == "once" {
			err := next()
			if e := cleanup(nil); e != nil {
				log.Print(e)
			}
			check(err)
			return
		}
		daemon()
	default:
		log.Fatal("unknown operation")
	}
}
func check(e error) {
	if e != nil {
		log.Fatal(e)
	}
}
