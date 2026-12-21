package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
)

const (
	retainedJobs        = 5
	retainedBytes int64 = 8_000_000_000
)

type scratchDir struct {
	id              int
	path            string
	utc, seq, bytes int64
}

// Only the scheduler starts jobs. Skip in-flight workers even if a concurrent
// cancellation has already changed their state.
func cleanup(running map[int]bool) error {
	entries, err := os.ReadDir("scratch")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var dirs []scratchDir
	var failures []error
	for _, entry := range entries {
		id := int(number(entry.Name()))
		if id <= 0 || fmt.Sprint(id) != entry.Name() || !entry.IsDir() || running[id] {
			continue
		}
		d := scratchDir{id: id, path: filepath.Join("scratch", entry.Name())}
		err = db.QueryRow(`SELECT coalesce(e.utc,j.created),coalesce(e.seq,0)
    FROM jobs j LEFT JOIN events e ON e.job=j.id AND e.kind=j.state
    WHERE j.id=? AND j.state IN ('cancelled','complete','failed')
    ORDER BY e.seq DESC LIMIT 1`, id).Scan(&d.utc, &d.seq)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		err = filepath.Walk(d.path, func(_ string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				d.bytes += info.Size()
			}
			return err
		})
		if err != nil {
			failures = append(failures, err)
			continue
		}
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool {
		a, b := dirs[i], dirs[j]
		if a.utc != b.utc {
			return a.utc > b.utc
		}
		if a.seq != b.seq {
			return a.seq > b.seq
		}
		return a.id > b.id
	})
	// Keep a contiguous newest prefix, even when one job alone exceeds the cap.
	remaining := retainedBytes
	keep := 0
	for keep < len(dirs) && keep < retainedJobs && dirs[keep].bytes <= remaining {
		remaining -= dirs[keep].bytes
		keep++
	}
	for i := len(dirs) - 1; i >= keep; i-- {
		if err := dirs[i].retire(); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Recheck under the immediate writer lock to fence a concurrent retry.
func (d scratchDir) retire() error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var terminal bool
	if err = tx.QueryRow(`SELECT state IN ('cancelled','complete','failed') FROM jobs WHERE id=?`, d.id).Scan(&terminal); err != nil || !terminal {
		return err
	}
	if err = os.RemoveAll(d.path); err != nil {
		return err
	}
	log.Printf("scratch_pruned job=%d bytes_freed=%d", d.id, d.bytes)
	return tx.Commit()
}
